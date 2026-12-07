// Package alert sends a short message to an ntfy topic when the content
// check refuses a build, so that a refused publish is seen without anyone
// reading the orchestrator's log.
package alert

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Ntfy posts to one ntfy topic. A zero URL makes Send a no-op. Each site and
// commit is reported once, so a rebuild of the same refused commit (a retry,
// a restart) does not repeat the alert.
type Ntfy struct {
	URL    string
	Token  string
	Client *http.Client

	mu   sync.Mutex
	sent map[string]bool
}

// Send reports that slug's build of commit was not published; lines are the
// reason and the findings.
func (n *Ntfy) Send(ctx context.Context, slug, commit string, findings []string) error {
	if n == nil || n.URL == "" {
		return nil
	}
	key := slug + "@" + commit
	n.mu.Lock()
	if n.sent == nil {
		n.sent = map[string]bool{}
	}
	if n.sent[key] {
		n.mu.Unlock()
		return nil
	}
	n.sent[key] = true
	n.mu.Unlock()

	short := commit
	if len(short) > 7 {
		short = short[:7]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The static site %q was not published from commit %s, because the build could run script in a reader's browser. The last good build stays live.\n", slug, short)
	for i, f := range findings {
		if i == 5 {
			fmt.Fprintf(&b, "and %d more; see /status.\n", len(findings)-5)
			break
		}
		b.WriteString("- " + f + "\n")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.URL, strings.NewReader(b.String()))
	if err != nil {
		return err
	}
	req.Header.Set("Title", "Static site not published: "+slug)
	req.Header.Set("Priority", "high")
	req.Header.Set("Tags", "warning")
	if n.Token != "" {
		req.Header.Set("Authorization", "Bearer "+n.Token)
	}
	client := n.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		n.forget(key)
		return fmt.Errorf("ntfy alert: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		n.forget(key)
		return fmt.Errorf("ntfy alert: %s", resp.Status)
	}
	return nil
}

func (n *Ntfy) forget(key string) {
	n.mu.Lock()
	delete(n.sent, key)
	n.mu.Unlock()
}
