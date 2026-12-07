package orchestrator

// Tests written ahead of the content check's wiring. They assume:
//   - Orchestrator has a field contentCheck func(dir string) ([]contentcheck.Finding, error),
//     set by New to contentcheck.Check and replaceable in tests;
//   - a refused build is recorded with Status "refused", and the state file
//     names the offending files;
//   - config.BuildSpec.ContentCheck is "enforce" or "warn", and the empty
//     value (a Site built in code rather than parsed) is enforced.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uppertoe/hugo-orchestrate/internal/config"
	"github.com/uppertoe/hugo-orchestrate/internal/contentcheck"
	"github.com/uppertoe/hugo-orchestrate/internal/hugo"
	"github.com/uppertoe/hugo-orchestrate/internal/state"
)

type harness struct {
	t      *testing.T
	repo   string
	orch   *Orchestrator
	states *state.Store
	layout config.Layout
	stateF string
}

// newHarness builds a site whose first commit is clean, publishes it, and
// returns the harness for the next commit.
func newHarness(t *testing.T, mode string) *harness {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	repo := filepath.Join(root, "src-repo")
	os.MkdirAll(filepath.Join(repo, "content"), 0o755)
	os.WriteFile(filepath.Join(repo, "content", "page.html"), []byte("<p>rev1</p>"), 0o644)
	gitRun(t, repo, "init", "-q", "-b", "main")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "rev1")

	binRoot := filepath.Join(root, "hugo-bin")
	os.MkdirAll(filepath.Join(binRoot, "0.155.3"), 0o755)
	os.WriteFile(filepath.Join(binRoot, "0.155.3", "hugo"), []byte(fakeHugo), 0o755)
	manifest := filepath.Join(root, "hugo-manifest.txt")
	os.WriteFile(manifest, []byte("0.155.3\n"), 0o644)

	env, err := config.LoadEnv(func(k string) string {
		return map[string]string{
			"ORCH_STATIC_ROOT":        filepath.Join(root, "static"),
			"ORCH_HUGO_MANIFEST_PATH": manifest,
			"ORCH_HUGO_BIN_ROOT":      binRoot,
			"ORCH_GIT_TIMEOUT":        "30s",
			"ORCH_BUILD_TIMEOUT":      "30s",
			"ORCH_OPERATION_RETRIES":  "0",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := hugo.LoadCatalog(manifest, binRoot)
	if err != nil {
		t.Fatal(err)
	}
	layout := config.NewLayout(env)
	states, err := state.NewStore(layout.StateDir())
	if err != nil {
		t.Fatal(err)
	}
	site := &config.Site{Slug: "docs", Repo: "file://" + repo, Branch: "main", PublishDir: "docs", HugoEnv: "production"}
	site.Build.ContentCheck = mode
	orch, err := New(env, []*config.Site{site}, catalog, states, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, repo: repo, orch: orch, states: states, layout: layout,
		stateF: filepath.Join(layout.StateDir(), "docs.json")}

	orch.BuildSite(context.Background(), "docs", "startup")
	if st := h.state(); st.Status != "success" {
		t.Fatalf("the clean first build did not publish: %+v", st)
	}
	return h
}

func (h *harness) commit(name, content string) {
	h.t.Helper()
	os.WriteFile(filepath.Join(h.repo, "content", name), []byte(content), 0o644)
	os.WriteFile(filepath.Join(h.repo, "content", "page.html"), []byte("<p>rev2</p>"), 0o644)
	gitRun(h.t, h.repo, "add", ".")
	gitRun(h.t, h.repo, "commit", "-q", "-m", "rev2")
}

func (h *harness) build() {
	h.t.Helper()
	h.orch.BuildSite(context.Background(), "docs", "webhook")
}

func (h *harness) state() *state.SiteState {
	h.t.Helper()
	st, err := h.states.Read("docs")
	if err != nil || st == nil {
		h.t.Fatalf("state read: %v %v", st, err)
	}
	return st
}

func (h *harness) rawState() string {
	data, _ := os.ReadFile(h.stateF)
	return string(data)
}

func (h *harness) live(name string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(h.layout.LiveDir("docs"), name))
	return string(data), err == nil
}

// assertStillRev1 checks that the previous build is still the one served.
func (h *harness) assertStillRev1() {
	h.t.Helper()
	if got, _ := h.live("page.html"); got != "<p>rev1</p>" {
		h.t.Errorf("the live site changed after a refusal: page.html = %q", got)
	}
	if _, ok := h.live("evil.html"); ok {
		h.t.Error("the refused file was published")
	}
}

const evil = `<!doctype html><html><body><script>alert(1)</script></body></html>`

func TestRefusedBuildKeepsTheLiveSite(t *testing.T) {
	h := newHarness(t, "enforce")
	h.commit("evil.html", evil)
	h.build()
	st := h.state()
	if st.Status != "refused" {
		t.Errorf("status = %q, want refused", st.Status)
	}
	if st.Commit == "" {
		t.Error("the refused commit is not recorded")
	}
	if !strings.Contains(h.rawState(), "evil.html") {
		t.Errorf("the state does not name the refused file: %s", h.rawState())
	}
	h.assertStillRev1()
}

func TestMissingSettingIsEnforced(t *testing.T) {
	h := newHarness(t, "")
	h.commit("evil.html", evil)
	h.build()
	if st := h.state(); st.Status != "refused" {
		t.Errorf("status = %q, want refused when content_check is unset", st.Status)
	}
	h.assertStillRev1()
}

func TestWarnPublishesAndRecordsFindings(t *testing.T) {
	h := newHarness(t, "warn")
	h.commit("evil.html", evil)
	h.build()
	st := h.state()
	if st.Status != "success" {
		t.Errorf("status = %q, want success in warn mode", st.Status)
	}
	if !strings.Contains(h.rawState(), "evil.html") {
		t.Errorf("warn mode did not record the finding: %s", h.rawState())
	}
	if got, _ := h.live("page.html"); got != "<p>rev2</p>" {
		t.Errorf("warn mode did not publish: page.html = %q", got)
	}
}

// A check that cannot finish proves nothing, so the build is refused, in
// either mode, and the previous build stays live.
func TestCheckFailureNeverPublishes(t *testing.T) {
	failures := map[string]func(string) ([]contentcheck.Finding, error){
		"error": func(string) ([]contentcheck.Finding, error) { return nil, errors.New("disk on fire") },
		"panic": func(string) ([]contentcheck.Finding, error) { panic("checker bug") },
		"error with findings": func(string) ([]contentcheck.Finding, error) {
			return []contentcheck.Finding{{Path: "x.html", Rule: "r"}}, errors.New("partial")
		},
	}
	for _, mode := range []string{"enforce", "warn", ""} {
		for name, fn := range failures {
			t.Run(mode+"/"+name, func(t *testing.T) {
				h := newHarness(t, mode)
				h.orch.contentCheck = fn
				h.commit("other.html", "<p>fine</p>")
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Fatalf("a checker panic escaped BuildSite: %v", r)
						}
					}()
					h.build()
				}()
				st := h.state()
				if st.Status == "success" {
					t.Errorf("a build whose check failed was recorded as success: %+v", st)
				}
				if got, _ := h.live("page.html"); got != "<p>rev1</p>" {
					t.Errorf("a build whose check failed was published: page.html = %q", got)
				}
			})
		}
	}
}

// The check reads the very directory that is published: a file that appears
// in the build after the check must not reach the live site unchecked. This
// stands in for any later step that writes into the build.
func TestCheckRunsOnWhatIsPublished(t *testing.T) {
	h := newHarness(t, "enforce")
	var checked string
	h.orch.contentCheck = func(dir string) ([]contentcheck.Finding, error) {
		checked = dir
		return contentcheck.Check(dir)
	}
	h.commit("fine.html", "<p>fine</p>")
	h.build()
	if checked == "" {
		t.Fatal("the content check did not run")
	}
	if st := h.state(); st.Status != "success" {
		t.Fatalf("status = %q", st.Status)
	}
	if _, ok := h.live("fine.html"); !ok {
		t.Fatal("the checked build was not published")
	}
}

// After a refusal, the next clean commit publishes and clears the refusal.
func TestCleanCommitAfterRefusalPublishes(t *testing.T) {
	h := newHarness(t, "enforce")
	h.commit("evil.html", evil)
	h.build()
	os.Remove(filepath.Join(h.repo, "content", "evil.html"))
	gitRun(t, h.repo, "add", "-A")
	gitRun(t, h.repo, "commit", "-q", "-m", "rev3")
	h.build()
	if st := h.state(); st.Status != "success" {
		t.Errorf("status = %q after a clean commit", st.Status)
	}
	if strings.Contains(h.rawState(), "evil.html") {
		t.Errorf("the state still names the old refusal: %s", h.rawState())
	}
}
