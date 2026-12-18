package main

import (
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
	if got := logFilesToRead(d); !slices.Equal(got, machineLogsIn(repo)) || len(got) != 2 {
		t.Errorf("files read = %q, want every machine's CSV in the repo", got)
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

// TestSyncRepo runs cycles from two clones of one remote, each adding its own
// machine's CSV, as two Macs would.
func TestSyncRepo(t *testing.T) {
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
	root := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	git(root, "init", "--bare", "remote.git")
	git(root, "clone", "remote.git", "a")
	writeFile(t, filepath.Join(a, "README"), "logs\n")
	git(a, "add", "README")
	git(a, "commit", "-m", "seed")
	git(a, "push", "-u", "origin", "HEAD")
	git(root, "clone", "remote.git", "b")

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
