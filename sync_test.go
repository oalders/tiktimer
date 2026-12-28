package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLogRepoWinsOverLogPath(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "iMac.csv"), "")
	writeFile(t, filepath.Join(repo, "MacBook.csv"), "")
	d := logDest{path: filepath.Join(t.TempDir(), "custom.csv"), repo: repo}

	if got, want := resolveLogPath(d), filepath.Join(repo, machineName()+".csv"); got != want {
		t.Errorf("write path = %q, want %q", got, want)
	}
	want := []string{filepath.Join(repo, "MacBook.csv"), filepath.Join(repo, "iMac.csv")}
	if got := logFilesToRead(d); !slices.Equal(got, want) {
		t.Errorf("files read = %q, want %q", got, want)
	}
	if err := logDirReady(d); err != nil {
		t.Errorf("existing repo not ready: %v", err)
	}
	d.repo = filepath.Join(repo, "gone")
	if logDirReady(d) == nil {
		t.Error("missing repo reported ready; appendLogRow would create a stray folder")
	}
}

func TestUnderCloudFolder(t *testing.T) {
	home := "/Users/me"
	cases := map[string]bool{
		"/Users/me/Library/Mobile Documents/com~apple~CloudDocs/logs": true,
		"/Users/me/Library/CloudStorage/Dropbox/logs":                 true,
		"/Users/me/Library/CloudStorage":                              true,
		"/Users/me/src/logs":                                          false,
		"/Users/me/Library/CloudStorageX/logs":                        false,
	}
	for dir, want := range cases {
		if got := underCloudFolder(dir, home); got != want {
			t.Errorf("underCloudFolder(%q) = %v, want %v", dir, got, want)
		}
	}
}

func TestCheckSyncRepoRefusesLocally(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if _, err := checkSyncRepo(t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a git clone") {
		t.Errorf("folder without .git: err = %v, want not a git clone", err)
	}
	cloud := filepath.Join(home, "Library", "CloudStorage", "Dropbox", "logs")
	if err := os.MkdirAll(filepath.Join(cloud, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "logs")
	if err := os.Symlink(cloud, link); err != nil {
		t.Fatal(err)
	}
	if _, err := checkSyncRepo(link); err == nil || !strings.Contains(err.Error(), "cloud-synced") {
		t.Errorf("symlink into a cloud folder: err = %v, want cloud-synced refusal", err)
	}
}

// syncFixture makes a bare remote seeded with one commit and two clones of
// it, a and b, as two Macs would have. GitHub is reported private.
func syncFixture(t *testing.T) (remote, a, b string) {
	t.Helper()
	// A git hook (the pre-commit test run) exports GIT_DIR, GIT_INDEX_FILE
	// and friends, which would point every git call here at this checkout.
	out, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range strings.Fields(string(out)) {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	// Keep the user's git config (signing, hooks) out of the test repos.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "test@example.com")
	}
	setVisibility(t, "PRIVATE", nil)
	root := t.TempDir()
	remote, a, b = filepath.Join(root, "remote.git"), filepath.Join(root, "a"), filepath.Join(root, "b")
	gitIn(t, root, "init", "--bare", "remote.git")
	gitIn(t, root, "clone", "remote.git", "a")
	writeFile(t, filepath.Join(a, "README"), "logs\n")
	gitIn(t, a, "add", "README")
	gitIn(t, a, "commit", "-m", "seed")
	gitIn(t, a, "push", "-u", "origin", "HEAD")
	gitIn(t, root, "clone", "remote.git", "b")
	return remote, a, b
}

// gitIn runs git in dir and returns its trimmed output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// setVisibility makes gh report v and err for every repo. The returned
// slice holds the remote URLs checked, in order.
func setVisibility(t *testing.T, v string, err error) *[]string {
	t.Helper()
	return setVisibilityFunc(t, func(string) (string, error) { return v, err })
}

// setVisibilityFunc makes gh report f(url) for each repo, recording the URLs
// checked.
func setVisibilityFunc(t *testing.T, f func(url string) (string, error)) *[]string {
	t.Helper()
	orig := repoVisibility
	var checked []string
	repoVisibility = func(_ context.Context, url string) (string, error) {
		checked = append(checked, url)
		return f(url)
	}
	t.Cleanup(func() { repoVisibility = orig })
	return &checked
}

// publicAt reports the repo at url PUBLIC and every other PRIVATE.
func publicAt(url string) func(string) (string, error) {
	return func(u string) (string, error) {
		if u == url {
			return "PUBLIC", nil
		}
		return "PRIVATE", nil
	}
}

// bareCopy makes a bare clone of remote beside it, as a second GitHub repo.
func bareCopy(t *testing.T, remote, name string) string {
	t.Helper()
	gitIn(t, filepath.Dir(remote), "clone", "-q", "--bare", remote, name)
	return filepath.Join(filepath.Dir(remote), name)
}

func TestGithubRepo(t *testing.T) {
	cases := []struct{ url, want string }{
		{"https://github.com/me/logs.git", "me/logs"},
		{"https://github.com/me/logs", "me/logs"},
		{"https://github.com/me/logs/", "me/logs"},
		{"git@github.com:me/logs.git", "me/logs"},
		{"ssh://git@github.com/me/logs.git", "me/logs"},
		{"https://gitlab.com/me/logs.git", ""},
		{"https://github.com/me", ""},
		{"https://github.com/me/logs/extra", ""},
		{"/Users/me/remote.git", ""},
		{"https://github.com/me/.git", ""},
		{"git@github.com:me/logs", "me/logs"},
		{"https://github.com/me/logs.git/", "me/logs"},
		{"https://github.com//logs", ""},
		{"http://github.com/me/logs", ""},
		// Strict on purpose: credentials in the URL are not recognised.
		{"https://user@github.com/me/logs", ""},
		// Safe as gh args: repoVisibility prefixes "github.com/".
		{"https://github.com/-me/logs", "-me/logs"},
		{"git@github.com:me/-logs.git", "me/-logs"},
	}
	for _, c := range cases {
		if got := githubRepo(c.url); got != c.want {
			t.Errorf("githubRepo(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

func TestCheckSyncRepoVisibility(t *testing.T) {
	_, a, _ := syncFixture(t)
	want, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := checkSyncRepo(a); err != nil || got != want {
		t.Errorf("private repo: got %q, %v; want %q, nil", got, err, want)
	}
	gitIn(t, a, "remote", "rename", "origin", "logs")
	setVisibility(t, "PUBLIC", nil)
	if _, err := checkSyncRepo(a); !strings.Contains(errText(err), "remote logs: the GitHub repo is PUBLIC") {
		t.Errorf("public repo: err = %v, want a PUBLIC refusal naming remote logs", err)
	}
}

// errText is err's message, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestRunGit: stdout alone is the result; stderr's last line feeds the error.
func TestRunGit(t *testing.T) {
	_, a, _ := syncFixture(t)
	gitIn(t, a, "config", "alias.noisy", "!echo warning >&2; echo ok")
	gitIn(t, a, "config", "alias.fails", "!echo out; echo boom >&2; exit 3")
	cases := []struct {
		args          []string
		want, wantErr string
	}{
		{[]string{"noisy"}, "ok", ""},
		{[]string{"fails"}, "", "git fails: exit status 3: boom"},
		{[]string{"config", "--get", "no.such.key"}, "", "git config: exit status 1"},
	}
	for _, c := range cases {
		got, err := runGit(context.Background(), a, c.args...)
		if got != c.want || errText(err) != c.wantErr {
			t.Errorf("runGit(%q) = %q, %v; want %q, %q", c.args, got, err, c.want, c.wantErr)
		}
	}
}

// TestRepoVisibilityPinsHost: gh's repo argument always carries the github.com/
// host, so GH_HOST can't redirect it and a leading "-" owner can't read as a flag.
func TestRepoVisibilityPinsHost(t *testing.T) {
	t.Setenv("GH_HOST", "example.invalid")
	wantArgv := []string{"repo", "view", "github.com/-me/logs", "--json", "visibility", "-q", ".visibility"}
	cases := []struct{ name, script, want, wantErr string }{
		{"ok", "echo PRIVATE", "PRIVATE", ""},
		{"gh fails", "echo boom >&2; exit 1", "", "gh visibility check: boom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin := t.TempDir()
			gh, args := filepath.Join(bin, "gh"), filepath.Join(bin, "args")
			writeFile(t, gh, "#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+args+"'\n"+c.script+"\n")
			if err := os.Chmod(gh, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			got, err := repoVisibility(context.Background(), "https://github.com/-me/logs")
			if got != c.want || errText(err) != c.wantErr {
				t.Errorf("got %q, %v; want %q, %q", got, err, c.want, c.wantErr)
			}
			argv, err := os.ReadFile(args)
			if err != nil {
				t.Fatal(err)
			}
			if f := strings.Split(strings.TrimSuffix(string(argv), "\n"), "\n"); !slices.Equal(f, wantArgv) {
				t.Errorf("gh args %q, want %q", f, wantArgv)
			}
		})
	}
}

// TestCheckSyncRepoHidesToken: a non-GitHub URL's credentials stay out of the
// error, which reaches the menu.
func TestCheckSyncRepoHidesToken(t *testing.T) {
	realVisibility := repoVisibility
	_, a, _ := syncFixture(t)
	gitIn(t, a, "remote", "set-url", "origin", "https://user:SECRETTOKEN@gitlab.com/me/logs.git")
	// githubRepo rejects the URL before gh would run.
	repoVisibility = realVisibility
	_, err := checkSyncRepo(a)
	if err == nil || !strings.Contains(err.Error(), "not a GitHub repo") || strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Errorf("err = %v, want a token-free not-a-GitHub-repo refusal", err)
	}
}

func TestUpstreamRemoteFallsBackToOrigin(t *testing.T) {
	_, a, _ := syncFixture(t)
	gitIn(t, a, "checkout", "-q", "-b", "nobranch")
	if got, err := upstreamRemote(context.Background(), a); err != nil || got != "origin" {
		t.Errorf("upstreamRemote = %q, %v; want origin", got, err)
	}
}

// TestRequirePrivateChecksRewrittenURLs: insteadOf and pushInsteadOf change
// where git pushes, so the rewritten URLs are the ones checked.
func TestRequirePrivateChecksRewrittenURLs(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, a, remote, other string) []string
	}{
		{"insteadOf", func(t *testing.T, a, remote, other string) []string {
			gitIn(t, a, "config", "url."+other+".insteadOf", remote)
			return []string{other}
		}},
		{"pushInsteadOf", func(t *testing.T, a, remote, other string) []string {
			gitIn(t, a, "config", "url."+other+".pushInsteadOf", remote)
			return []string{other}
		}},
		// The rewrite becomes the remote's only pushurl, so git skips third.
		{"pushInsteadOf on one of two urls", func(t *testing.T, a, remote, other string) []string {
			gitIn(t, a, "remote", "set-url", "--add", "origin", bareCopy(t, remote, "third.git"))
			gitIn(t, a, "config", "url."+other+".pushInsteadOf", remote)
			return []string{other}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			remote, a, _ := syncFixture(t)
			other := bareCopy(t, remote, "other.git")
			want := c.setup(t, a, remote, other)
			checked := setVisibility(t, "PRIVATE", nil)
			if _, err := requirePrivate(a); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(*checked, want) {
				t.Errorf("visibility checked for %q, want %q", *checked, want)
			}
		})
	}
}

// TestSyncRepo runs cycles from two clones of one remote, each adding its own
// machine's CSV, as two Macs would.
func TestSyncRepo(t *testing.T) {
	_, a, b := syncFixture(t)
	if err := syncRepo(a, "A"); err != nil {
		t.Fatalf("cycle without this machine's CSV failed: %v", err)
	}
	writeFile(t, filepath.Join(a, "A.csv"), "a\n")
	writeFile(t, filepath.Join(b, "B.csv"), "b\n")
	for _, step := range []struct{ dir, machine string }{{a, "A"}, {b, "B"}, {a, "A"}} {
		if err := syncRepo(step.dir, step.machine); err != nil {
			t.Fatalf("sync %s: %v", step.machine, err)
		}
	}
	for _, p := range []string{filepath.Join(a, "B.csv"), filepath.Join(b, "A.csv")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("other machine's CSV did not arrive: %v", err)
		}
	}
}

// TestSyncRepoAbortsFailedRebase has both clones commit the same CSV, so the
// pull conflicts; the cycle must fail without leaving the rebase in progress.
func TestSyncRepoAbortsFailedRebase(t *testing.T) {
	_, a, b := syncFixture(t)
	writeFile(t, filepath.Join(a, "A.csv"), "from a\n")
	writeFile(t, filepath.Join(b, "A.csv"), "from b\n")
	if err := syncRepo(a, "A"); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if err := syncRepo(b, "A"); err == nil || !strings.Contains(err.Error(), "git pull") {
		t.Fatalf("conflicting sync: err = %v, want a git pull failure", err)
	}
	for _, d := range []string{"rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(b, ".git", d)); err == nil {
			t.Errorf(".git/%s left behind; later cycles would be stuck", d)
		}
	}
	// Once the conflict is gone upstream, the next cycle must go through.
	gitIn(t, a, "rm", "-q", "A.csv")
	gitIn(t, a, "commit", "-m", "drop A.csv")
	gitIn(t, a, "push")
	if err := syncRepo(b, "A"); err != nil {
		t.Errorf("cycle after the conflict cleared: %v", err)
	}
}

// TestSyncRepoPushesToCheckedRemote renames the upstream remote away from
// "origin" and adds a decoy "origin": the check and the push must both
// follow the upstream.
func TestSyncRepoPushesToCheckedRemote(t *testing.T) {
	remote, a, _ := syncFixture(t)
	checked := setVisibility(t, "PRIVATE", nil)
	gitIn(t, a, "remote", "rename", "origin", "logs")
	decoy := bareCopy(t, remote, "decoy.git")
	gitIn(t, a, "remote", "add", "origin", decoy)
	before := gitIn(t, decoy, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(a, "A.csv"), "a\n")
	if err := syncRepo(a, "A"); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if want := []string{remote}; !slices.Equal(*checked, want) {
		t.Errorf("visibility checked for %q, want %q", *checked, want)
	}
	if got, want := gitIn(t, remote, "rev-parse", "HEAD"), gitIn(t, a, "rev-parse", "HEAD"); got != want {
		t.Errorf("remote HEAD = %s, want the pushed %s", got, want)
	}
	if after := gitIn(t, decoy, "rev-parse", "HEAD"); after != before {
		t.Error("the decoy origin received the push")
	}
}

// TestSyncRepoChecksPushURL: a pushurl, not the fetch url, is where git
// pushes, so it is the repo whose visibility counts.
func TestSyncRepoChecksPushURL(t *testing.T) {
	remote, a, _ := syncFixture(t)
	other := bareCopy(t, remote, "other.git")
	checked := setVisibilityFunc(t, publicAt(other))
	gitIn(t, a, "config", "remote.origin.pushurl", other)
	before := gitIn(t, other, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(a, "A.csv"), "a\n")
	if err := syncRepo(a, "A"); err == nil || !strings.Contains(err.Error(), "PUBLIC") {
		t.Errorf("err = %v, want a PUBLIC refusal", err)
	}
	if want := []string{other}; !slices.Equal(*checked, want) {
		t.Errorf("visibility checked for %q, want %q", *checked, want)
	}
	if after := gitIn(t, other, "rev-parse", "HEAD"); after != before {
		t.Error("the public pushurl received the log commit")
	}
}

// TestSyncRepoChecksEveryURL: with two urls git pushes to both, so one
// public repo among them refuses the push to all.
func TestSyncRepoChecksEveryURL(t *testing.T) {
	remote, a, _ := syncFixture(t)
	other := bareCopy(t, remote, "other.git")
	setVisibilityFunc(t, publicAt(other))
	gitIn(t, a, "remote", "set-url", "--add", "origin", other)
	before := gitIn(t, remote, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(a, "A.csv"), "a\n")
	if err := syncRepo(a, "A"); err == nil || !strings.Contains(err.Error(), "PUBLIC") {
		t.Errorf("err = %v, want a PUBLIC refusal", err)
	}
	for _, r := range []string{remote, other} {
		if after := gitIn(t, r, "rev-parse", "HEAD"); after != before {
			t.Errorf("%s received the log commit", r)
		}
	}
}

func TestSyncRepoRefusesPublicRepo(t *testing.T) {
	remote, a, _ := syncFixture(t)
	setVisibility(t, "PUBLIC", nil)
	before := gitIn(t, remote, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(a, "A.csv"), "a\n")
	if err := syncRepo(a, "A"); err == nil || !strings.Contains(err.Error(), "PUBLIC") {
		t.Errorf("err = %v, want a PUBLIC refusal", err)
	}
	if after := gitIn(t, remote, "rev-parse", "HEAD"); after != before {
		t.Error("a public repo received the log commit")
	}
}

// TestSyncRepoFailsClosedOnGhError: when gh cannot say, nothing is pushed.
func TestSyncRepoFailsClosedOnGhError(t *testing.T) {
	remote, a, _ := syncFixture(t)
	setVisibility(t, "", errors.New("gh: not logged in"))
	before := gitIn(t, remote, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(a, "A.csv"), "a\n")
	if err := syncRepo(a, "A"); err == nil || !strings.Contains(err.Error(), "remote origin: gh: not logged in") {
		t.Errorf("err = %v, want the gh error", err)
	}
	if after := gitIn(t, remote, "rev-parse", "HEAD"); after != before {
		t.Error("the log commit was pushed though visibility was unknown")
	}
}
