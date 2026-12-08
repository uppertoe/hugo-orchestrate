package alert

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type recorder struct {
	mu    sync.Mutex
	calls []*http.Request
	body  []string
	code  int
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	b, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.calls = append(r.calls, req)
	r.body = append(r.body, string(b))
	code := r.code
	r.mu.Unlock()
	if code == 0 {
		code = 200
	}
	w.WriteHeader(code)
}

func TestSendPostsOnceWithTitleTokenAndFindings(t *testing.T) {
	rec := &recorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	n := &Ntfy{URL: srv.URL + "/topic", Token: "tok", Client: srv.Client()}
	lines := []string{"reason", "a.html: inline-script", "b.svg: xml-doctype"}
	for i := 0; i < 3; i++ {
		if err := n.Send(context.Background(), "docs", "0123456789abcdef", lines); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.calls) != 1 {
		t.Fatalf("sent %d times for one commit, want 1", len(rec.calls))
	}
	req := rec.calls[0]
	if req.Method != http.MethodPost || req.URL.Path != "/topic" {
		t.Errorf("request %s %s", req.Method, req.URL.Path)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer tok" {
		t.Errorf("Authorization = %q", got)
	}
	if got := req.Header.Get("Title"); !strings.Contains(got, "docs") {
		t.Errorf("Title = %q", got)
	}
	if !strings.Contains(rec.body[0], "0123456") || !strings.Contains(rec.body[0], "a.html: inline-script") {
		t.Errorf("body = %q", rec.body[0])
	}
	// A new commit is a new alert.
	if err := n.Send(context.Background(), "docs", "fedcba", lines); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 2 {
		t.Fatalf("a second commit was not reported")
	}
}

func TestFailedSendIsRetriedNextTime(t *testing.T) {
	rec := &recorder{code: 500}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	n := &Ntfy{URL: srv.URL, Client: srv.Client()}
	if err := n.Send(context.Background(), "docs", "c1", []string{"x"}); err == nil {
		t.Fatal("a 500 from ntfy was not reported")
	}
	rec.code = 200
	if err := n.Send(context.Background(), "docs", "c1", []string{"x"}); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 2 {
		t.Fatalf("a failed alert was not retried: %d calls", len(rec.calls))
	}
}

func TestNoURLSendsNothing(t *testing.T) {
	var n *Ntfy
	if err := n.Send(context.Background(), "docs", "c", nil); err != nil {
		t.Fatal(err)
	}
	if err := (&Ntfy{}).Send(context.Background(), "docs", "c", nil); err != nil {
		t.Fatal(err)
	}
}
