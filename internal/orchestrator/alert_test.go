package orchestrator

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
)

type fakeAlerter struct {
	mu    sync.Mutex
	calls [][]string
}

func (f *fakeAlerter) Send(_ context.Context, slug, commit string, lines []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]string{slug, commit}, lines...))
	return nil
}

// A refused build is reported once, with the site, the commit and the file.
func TestRefusalSendsAnAlert(t *testing.T) {
	h := newHarness(t, "enforce")
	fa := &fakeAlerter{}
	h.orch.alert = fa
	h.commit("evil.html", evil)
	h.build()
	if len(fa.calls) != 1 {
		t.Fatalf("alerts sent: %d, want 1", len(fa.calls))
	}
	got := strings.Join(fa.calls[0], "\n")
	if fa.calls[0][0] != "docs" || fa.calls[0][1] == "" || !strings.Contains(got, "evil.html") {
		t.Errorf("alert = %q", got)
	}
}

// A clean build, and a build published in warn mode, send nothing.
func TestNoAlertWithoutARefusal(t *testing.T) {
	for _, mode := range []string{"enforce", "warn"} {
		h := newHarness(t, mode)
		fa := &fakeAlerter{}
		h.orch.alert = fa
		if mode == "warn" {
			h.commit("evil.html", evil)
		} else {
			h.commit("fine.html", "<p>fine</p>")
		}
		h.build()
		if len(fa.calls) != 0 {
			t.Errorf("%s: an alert was sent without a refusal: %v", mode, fa.calls)
		}
	}
}

// A refused build is removed at once, so a site refused on every push does
// not fill the disk; the published builds are kept as before.
func TestRefusedBuildsAreRemoved(t *testing.T) {
	h := newHarness(t, "enforce")
	count := func() int {
		entries, err := os.ReadDir(h.layout.BuildsDir("docs"))
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	before := count()
	for i := 0; i < 4; i++ {
		h.commit("evil.html", evil+strings.Repeat(" ", i))
		h.build()
		if st := h.state(); st.Status != "refused" {
			t.Fatalf("push %d: status %q", i, st.Status)
		}
	}
	if after := count(); after != before {
		t.Errorf("builds after four refusals: %d, before: %d", after, before)
	}
}
