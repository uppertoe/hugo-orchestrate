package gitsource

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/uppertoe/hugo-orchestrate/internal/config"
)

// git runs a git command for the test fixtures, with no user or system config.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// A site's submodules are checked out shallow: at the commit the site
// records, even when it is not the submodule's tip, and at the tip with
// build.submodules_remote. Neither keeps the content repository's history.
func TestSyncChecksOutSubmodulesShallow(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()

	content := filepath.Join(root, "content")
	if err := os.MkdirAll(content, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, content, "init", "-q", "-b", "main")
	// GitHub serves any reachable commit by its hash; a local repository
	// does so only with this setting.
	git(t, content, "config", "uploadpack.allowReachableSHA1InWant", "true")
	var commits []string
	for i := 1; i <= 3; i++ {
		if err := os.WriteFile(filepath.Join(content, "page.md"), []byte(strings.Repeat("x", i)), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, content, "add", ".")
		git(t, content, "commit", "-q", "-m", "rev")
		commits = append(commits, git(t, content, "rev-parse", "HEAD"))
	}

	site := filepath.Join(root, "site")
	if err := os.MkdirAll(site, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, site, "init", "-q", "-b", "main")
	git(t, site, "submodule", "add", "-q", "-b", "main", "file://"+content, "content")
	git(t, filepath.Join(site, "content"), "checkout", "-q", commits[1])
	git(t, site, "add", ".")
	git(t, site, "commit", "-q", "-m", "site")

	// A git wrapper that allows the file protocol for submodules, which
	// GitHub's https URLs do not need.
	wrapper := filepath.Join(root, "git-wrapper")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec git -c protocol.file.allow=always \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	c := &Client{GitBin: wrapper, Timeout: time.Minute, HomeDir: home}

	for _, tc := range []struct {
		name   string
		remote bool
		want   string
	}{
		{"recorded commit", false, commits[1]},
		{"tracking branch tip", true, commits[2]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := filepath.Join(root, "work-"+strings.ReplaceAll(tc.name, " ", "-"))
			s := &config.Site{Slug: "docs", Repo: "file://" + site, Branch: "main"}
			s.Build.SubmodulesRemote = tc.remote
			if _, err := c.Sync(context.Background(), s, repoDir); err != nil {
				t.Fatalf("sync: %v", err)
			}
			sub := filepath.Join(repoDir, "content")
			if got := git(t, sub, "rev-parse", "HEAD"); got != tc.want {
				t.Errorf("submodule at %s, want %s", got, tc.want)
			}
			if got := git(t, sub, "rev-parse", "--is-shallow-repository"); got != "true" {
				t.Errorf("submodule is not shallow")
			}
			if got := git(t, sub, "rev-list", "--count", "HEAD"); got != "1" {
				t.Errorf("submodule holds %s commits of history, want 1", got)
			}
		})
	}
}
