package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// useLoginShellPATH gives this process the login shell's PATH, once: a
// GUI-launched app gets only the system dirs, where gh is not.
var useLoginShellPATH = sync.OnceFunc(func() {
	// The sentinel skips anything a chatty rc file prints first.
	const sentinel = "__TIKTIMER_PATH__"
	out, err := exec.Command(os.Getenv("SHELL"), "-lc", `printf '`+sentinel+`%s' "$PATH"`).Output()
	if i := strings.LastIndex(string(out), sentinel); err == nil && i >= 0 {
		if path := string(out[i+len(sentinel):]); path != "" {
			os.Setenv("PATH", path)
		}
	}
})

// kickSync asks syncLoop for a cycle without waiting for it.
func (a *App) kickSync() {
	select {
	case a.syncKick <- struct{}{}:
	default:
	}
}

// syncLoop runs a git sync cycle on each kick and hourly, so the other Mac's
// rows arrive even when this one logs nothing. It is the only goroutine that
// runs git in the repo, so cycles never overlap.
func (a *App) syncLoop() {
	hourly := time.NewTicker(time.Hour)
	for {
		select {
		case <-a.syncKick:
		case <-hourly.C:
		}
		for try := 0; ; try++ {
			repo := a.logDest().repo
			if repo == "" {
				break
			}
			err := syncRepo(repo, machineName())
			if err == nil || try == 2 {
				a.mu.Lock()
				// A repo changed mid-cycle must not inherit this one's result.
				if a.logRepo == repo {
					a.syncErr = ""
					if err != nil {
						a.syncErr = err.Error()
					}
				}
				a.mu.Unlock()
				break
			}
			time.Sleep(time.Minute)
		}
	}
}

// runGit runs git in dir and returns its trimmed stdout; stderr only feeds
// the error.
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	// Clear any configured helper so only gh's is used: no SSH agent or
	// keychain prompt is reachable from a menu-bar app.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential"}, args...)...)
	// SIGTERM on timeout lets git remove its index.lock; SIGKILL would not.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
	out, err := cmd.Output()
	if err != nil {
		// The last line is git's summary ("fatal: …"), short enough for a menu row.
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if msg := lastLine(string(ee.Stderr)); msg != "" {
				return "", fmt.Errorf("git %s: %v: %s", args[0], err, msg)
			}
		}
		return "", fmt.Errorf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

// lastLine returns the last non-empty line of s.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// syncRepo commits this machine's CSV, rebases onto the remote, and pushes.
// Each machine writes only its own file, so the rebase cannot conflict.
func syncRepo(repo, machine string) error {
	useLoginShellPATH()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	git := func(args ...string) error {
		_, err := runGit(ctx, repo, args...)
		return err
	}
	file := machine + ".csv"
	if _, err := os.Stat(filepath.Join(repo, file)); err == nil {
		if err := git("add", "--", file); err != nil {
			return err
		}
		if git("diff", "--cached", "--quiet", "--", file) != nil {
			if err := git("commit", "-m", "Log from "+machine); err != nil {
				return err
			}
		}
	}
	if err := git("pull", "--rebase", "--autostash"); err != nil {
		// A fresh context: after a timeout ctx is already done, and a
		// rebase left in progress would wedge every later cycle.
		abortCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		runGit(abortCtx, repo, "rebase", "--abort")
		return err
	}
	// Checked every cycle: the repo may have been made public since setup.
	remote, err := requirePrivate(repo)
	if err != nil {
		return err
	}
	// Push to the remote whose visibility was just checked.
	return git("push", remote)
}

// underCloudFolder reports whether dir is inside iCloud Drive or a
// File Provider folder (Dropbox, Google Drive…), whose syncing corrupts .git.
func underCloudFolder(dir, home string) bool {
	for _, cloud := range []string{"Mobile Documents", "CloudStorage"} {
		root := filepath.Join(home, "Library", cloud)
		if dir == root || strings.HasPrefix(dir, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// checkSyncRepo vets a folder chosen as the sync repo and returns its
// resolved path. It must be a git clone outside cloud folders whose GitHub
// repo is private, since the CSVs name clients.
func checkSyncRepo(dir string) (string, error) {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	home, _ := os.UserHomeDir()
	if underCloudFolder(dir, home) {
		return "", fmt.Errorf("%s is in a cloud-synced folder, which can corrupt a git clone", dir)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return "", fmt.Errorf("%s is not a git clone", dir)
	}
	useLoginShellPATH()
	if _, err := requirePrivate(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// requirePrivate fails unless every GitHub repo that dir's upstream remote
// pushes to is private, since the CSVs name clients. It returns that remote,
// so the push goes where the check looked.
func requirePrivate(dir string) (string, error) {
	// Its own bounded context: checkSyncRepo runs this on the menu click
	// path, and a slow pull must not use up its time.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	remote, err := upstreamRemote(ctx, dir)
	if err != nil {
		return "", err
	}
	// git push uses every pushurl (or every url when none is set), with
	// pushInsteadOf applied; --push --all lists exactly those.
	out, err := runGit(ctx, dir, "remote", "get-url", "--push", "--all", remote)
	if err != nil {
		return "", err
	}
	if out == "" {
		return "", fmt.Errorf("remote %s has no push URL", remote)
	}
	for _, url := range strings.Split(out, "\n") {
		v, err := repoVisibility(ctx, url)
		if err != nil {
			return "", fmt.Errorf("remote %s: %w", remote, err)
		}
		if v != "PRIVATE" {
			return "", fmt.Errorf("remote %s: the GitHub repo is %s, not private; logs name clients", remote, v)
		}
	}
	return remote, nil
}

// upstreamRemote names the current branch's upstream remote, or "origin" when
// it has none. In syncRepo an upstream always exists (pull --rebase needs
// it); the origin fallback serves checkSyncRepo.
func upstreamRemote(ctx context.Context, dir string) (string, error) {
	branch, err := runGit(ctx, dir, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	// git config exits 1 when the key is unset: no upstream.
	if r, err := runGit(ctx, dir, "config", "--get", "branch."+branch+".remote"); branch != "" && err == nil && r != "" {
		return r, nil
	}
	return "origin", nil
}

// githubRepo returns the owner/name of a GitHub remote URL in its https,
// git@ or ssh:// form, or "" if url is not one.
func githubRepo(url string) string {
	for _, prefix := range []string{"https://github.com/", "git@github.com:", "ssh://git@github.com/"} {
		if rest, ok := strings.CutPrefix(url, prefix); ok {
			rest = strings.TrimSuffix(strings.TrimSuffix(rest, "/"), ".git")
			if owner, name, ok := strings.Cut(rest, "/"); ok && owner != "" && name != "" && !strings.Contains(name, "/") {
				return rest
			}
		}
	}
	return ""
}

// repoVisibility asks gh for the visibility of the GitHub repo at remote
// URL url, e.g. "PRIVATE". A var so tests against local bare remotes can
// stand in for GitHub.
var repoVisibility = func(ctx context.Context, url string) (string, error) {
	repo := githubRepo(url)
	if repo == "" {
		// This message leaves out the URL, which may hold a token; git's own
		// errors from runGit pass through as is.
		return "", errors.New("not a GitHub repo")
	}
	// The host prefix pins github.com, whatever GH_HOST says.
	out, err := exec.CommandContext(ctx, "gh", "repo", "view", "github.com/"+repo, "--json", "visibility", "-q", ".visibility").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && strings.TrimSpace(string(ee.Stderr)) != "" {
			err = errors.New(lastLine(string(ee.Stderr)))
		}
		return "", fmt.Errorf("gh visibility check: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
