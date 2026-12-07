package contentcheck

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The reviewer's case: one tag holding millions of attributes drove the
// tokenizer's attribute slice to gigabytes. A 32 MiB page is over the size
// limit, so it is refused unread; a page just under the limit is read with
// the attributes capped. Either way the heap stays small.
func TestManyAttributesAreBounded(t *testing.T) {
	cases := map[string]struct {
		name, open string
		size       int
	}{
		"32 MiB, one tag":           {"huge-attrs.html", "<p", 32 << 20},
		"under the limit, one tag":  {"attrs.html", "<p", MaxFileBytes - 1024},
		"under the limit, a script": {"script-attrs.html", "<script", MaxFileBytes - 1024},
	}
	for label, c := range cases {
		t.Run(label, func(t *testing.T) {
			dir := bigTree(t, c.name, func(f *os.File) {
				f.WriteString("<!doctype html><html><body>" + c.open)
				chunk := strings.Repeat(" a", 1<<19) // 1 MiB of one-letter attributes
				written := 0
				for written+len(chunk) < c.size {
					f.WriteString(chunk)
					written += len(chunk)
				}
				f.WriteString("></body></html>")
			})
			bounded(t, dir, 30*time.Second, 256<<20)
			f, err := run(t, dir, 30*time.Second)
			if err == nil && len(f) == 0 {
				t.Fatal("a tag with millions of attributes was accepted")
			}
		})
	}
}
