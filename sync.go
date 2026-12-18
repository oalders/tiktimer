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
	"time"
)

// useLoginShellPATH gives this process the login shell's PATH, once: a
// GUI-launched app gets only the system dirs, where gh is not.
var useLoginShellPATH = sync.OnceFunc(func() {
	if out, err := exec.Command(os.Getenv("SHELL"), "-lc", `printf %s "$PATH"`).Output(); err == nil && len(out) > 0 {
		os.Setenv("PATH", string(out))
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
				a.syncErr = ""
				if err != nil {
					a.syncErr = err.Error()
				}
				a.mu.Unlock()
				break
			}
			time.Sleep(time.Minute)
		}
	}
}

// syncRepo commits this machine's CSV, rebases onto the remote, and pushes.
// Each machine writes only its own file, so the rebase cannot conflict.
func syncRepo(repo, machine string) error {
	useLoginShellPATH()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	git := func(args ...string) error {
		// Clear any configured helper so only gh's is used: no SSH agent or
		// keychain prompt is reachable from a menu-bar app.
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential"}, args...)...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true")
		if out, err := cmd.CombinedOutput(); err != nil {
			// The last line is git's summary ("fatal: …"), short enough for a menu row.
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			return fmt.Errorf("git %s: %v: %s", args[0], err, lines[len(lines)-1])
		}
		return nil
	}
	file := machine + ".csv"
	if _, err := os.Stat(filepath.Join(repo, file)); err == nil {
		if err := git("add", "--", file); err != nil {
			return err
		}
		if git("diff", "--cached", "--quiet") != nil {
			if err := git("commit", "-m", "Log from "+machine); err != nil {
				return err
			}
		}
	}
	if err := git("pull", "--rebase", "--autostash"); err != nil {
		git("rebase", "--abort")
		return err
	}
	return git("push")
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
	cmd := exec.Command("gh", "repo", "view", "--json", "visibility", "-q", ".visibility")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%v: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("could not check the repo's visibility with gh: %w", err)
	}
	if v := strings.TrimSpace(string(out)); v != "PRIVATE" {
		return "", fmt.Errorf("the GitHub repo is %s, not private; logs name clients", v)
	}
	return dir, nil
}
