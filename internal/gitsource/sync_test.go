package gitsource

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/uppertoe/hugo-orchestrate/internal/config"
)

// gitIn runs git in dir for test set-up, failing the test on error.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// TestSyncSurvivesBranchRenamedIntoDirectory reproduces a submodule whose
// upstream branch "feature" is replaced by "feature/one". Without pruning,
// the cached submodule clone keeps refs/remotes/origin/feature and every
// later fetch fails with "cannot lock ref".
func TestSyncSurvivesBranchRenamedIntoDirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	super := filepath.Join(root, "super")
	for _, d := range []string{sub, super} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, d, "init", "-q", "-b", "main")
		gitIn(t, d, "commit", "-q", "--allow-empty", "-m", "first")
	}
	gitIn(t, sub, "branch", "feature")
	gitIn(t, super, "submodule", "add", "-q", "-b", "main", sub, "projects/sub")
	gitIn(t, super, "commit", "-q", "-m", "add submodule")

	// Local paths need protocol.file.allow, which gitEnv deliberately does
	// not set; a wrapper adds it for this test only. "-c" reaches
	// submodule commands through GIT_CONFIG_PARAMETERS.
	wrapper := filepath.Join(root, "git-wrapper")
	script := "#!/bin/sh\nexec git -c protocol.file.allow=always \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	c := New(time.Minute, home)
	c.GitBin = wrapper
	site := &config.Site{Slug: "docs", Repo: super, Branch: "main",
		Build: config.BuildSpec{SubmodulesRemote: true}}
	repoDir := filepath.Join(root, "cache")

	if _, err := c.Sync(context.Background(), site, repoDir); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	modDir := filepath.Join(repoDir, ".git", "modules", "projects", "sub")
	hasRef := func(ref string) bool {
		return exec.Command("git", "--git-dir="+modDir, "show-ref", "--verify", "--quiet", ref).Run() == nil
	}
	if !hasRef("refs/remotes/origin/feature") {
		t.Fatal("precondition: first sync should cache origin/feature")
	}

	gitIn(t, sub, "branch", "-D", "feature")
	gitIn(t, sub, "branch", "feature/one")
	gitIn(t, sub, "commit", "-q", "--allow-empty", "-m", "second")

	if _, err := c.Sync(context.Background(), site, repoDir); err != nil {
		t.Fatalf("second sync after upstream rename: %v", err)
	}
	if hasRef("refs/remotes/origin/feature") || !hasRef("refs/remotes/origin/feature/one") {
		t.Error("origin/feature should be pruned and origin/feature/one fetched")
	}
}
