// Tests written ahead of the package, from the design: contentcheck reads a
// finished Hugo build and refuses anything that could run script in a
// reader's browser, so the orchestrator never publishes it.
//
// The contract these tests assume:
//
//	type Finding struct {
//		Path   string // slash-separated, relative to the checked directory
//		Rule   string // a short name for what was refused
//		Detail string
//	}
//
//	// Check reads every file under dir. A non-nil error means the check
//	// could not finish, and the caller refuses the build.
//	func Check(dir string) ([]Finding, error)
//
// "Refused" below means Check returned an error or at least one Finding;
// where a test names the offending file, a Finding must carry that path.
package contentcheck

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// page wraps body in a minimal HTML document.
func page(body string) string {
	return "<!doctype html><html><head><meta charset=\"utf-8\"><title>t</title></head><body>" + body + "</body></html>"
}

const svgNS = `xmlns="http://www.w3.org/2000/svg"`

// base is the clean site every case is laid over: a page, a script, a style
// sheet and an image, as a Hugo build has.
var base = map[string]string{
	"index.html":       page(`<p>home</p><script src="/js/main.js" defer></script>`),
	"js/main.js":       "console.log(1);",
	"js/mod.mjs":       "export const a = 1;",
	"js/a b.js":        "console.log(2);",
	"css/site.css":     "body{color:#000}",
	"images/logo.svg":  `<svg ` + svgNS + `><rect width="1" height="1"/></svg>`,
	"images/photo.png": "\x89PNG\r\n\x1a\n",
	"robots.txt":       "User-agent: *\n",
	"index.json":       `{"pages":[{"title":"home"}]}`,
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, set := range []map[string]string{base, files} {
		for name, content := range set {
			p := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

// run calls Check with a time limit, so a hang fails the test rather than
// the suite.
func run(t *testing.T, dir string, limit time.Duration) ([]Finding, error) {
	t.Helper()
	type result struct {
		f   []Finding
		err error
	}
	done := make(chan result, 1)
	go func() {
		f, err := Check(dir)
		done <- result{f, err}
	}()
	select {
	case r := <-done:
		return r.f, r.err
	case <-time.After(limit):
		t.Fatalf("Check did not finish within %s", limit)
		return nil, nil
	}
}

func TestCleanSitePasses(t *testing.T) {
	cases := map[string]map[string]string{
		"base site": {},
		"script by relative path": {
			"docs/guide/index.html": page(`<script src="../../js/main.js"></script>`),
		},
		"script with query and fragment": {
			"q.html": page(`<script src="/js/main.js?v=9f3a1c2b#x"></script>`),
		},
		"script with an escaped space": {
			"sp.html": page(`<script src="/js/a%20b.js"></script>`),
		},
		"module script": {
			"m.html": page(`<script type="module" src="/js/mod.mjs"></script>`),
		},
		"script with integrity": {
			"i.html": page(`<script src="/js/main.js" integrity="sha384-abc" crossorigin="anonymous"></script>`),
		},
		"prose and escaped markup": {
			"prose.html": page(`<p>Never use javascript: links or onload= handlers.</p>` +
				`<pre><code>&lt;script&gt;alert(1)&lt;/script&gt;</code></pre>` +
				`<p data-online="1" aria-label="on=1">x</p>`),
		},
		"ordinary links": {
			"links.html": page(`<a href="https://example.org/">a</a><a href="mailto:a@example.org">m</a>` +
				`<a href="tel:+61300000000">t</a><a href="#top">top</a><a href="/docs/?on=1">q</a>` +
				`<link rel="stylesheet" href="/css/site.css">`),
		},
		"raster data image": {
			"img.html": page(`<img alt="dot" src="data:image/png;base64,iVBORw0KGgo=">`),
		},
		"inline svg icons": {
			"icons.html": page(`<svg ` + svgNS + ` viewBox="0 0 1 1"><use href="#i"/><path d="M0 0h1v1z"/></svg>`),
		},
		"xml declaration, sitemap and feed": {
			"images/decl.svg": `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<svg ` + svgNS + `><circle r="1"/></svg>`,
			"sitemap.xml": `<?xml version="1.0" encoding="utf-8" standalone="yes"?>` +
				`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>https://example.org/</loc></url></urlset>`,
			"index.xml": `<?xml version="1.0" encoding="utf-8" standalone="yes"?><rss version="2.0"><channel><title>t</title>` +
				`<item><title>p</title><description>&lt;p&gt;Hello&lt;/p&gt;</description></item></channel></rss>`,
		},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			f, err := run(t, writeTree(t, files), 30*time.Second)
			if err != nil || len(f) > 0 {
				t.Fatalf("a clean site was refused: err=%v findings=%+v", err, f)
			}
		})
	}
}

// refusal is one site that must be refused, and the file that must be named.
type refusal struct {
	files map[string]string
	path  string
}

func one(path, content string) refusal {
	return refusal{files: map[string]string{path: content}, path: path}
}

func checkRefused(t *testing.T, r refusal) {
	t.Helper()
	dir := writeTree(t, r.files)
	f, err := run(t, dir, 30*time.Second)
	if err != nil {
		return // could not check: refused
	}
	if len(f) == 0 {
		t.Fatalf("not refused: %s", r.path)
	}
	for _, x := range f {
		if x.Path == r.path {
			return
		}
	}
	t.Fatalf("refused, but no finding names %q: %+v", r.path, f)
}

func TestRefusesScriptInPages(t *testing.T) {
	cases := map[string]refusal{
		"inline script":            one("p.html", page(`<script>alert(1)</script>`)),
		"mixed-case tag":           one("p.html", page(`<ScRipt>alert(1)</sCrIpT>`)),
		"tag split by a newline":   one("p.html", page("<script\n>alert(1)</script>")),
		"tag closed by a slash":    one("p.html", page(`<script/x>alert(1)</script>`)),
		"inline module":            one("p.html", page(`<script type="module">alert(1)</script>`)),
		"event attribute":          one("p.html", page(`<img src="/images/photo.png" onerror="alert(1)">`)),
		"upper-case event":         one("p.html", page(`<IMG SRC="/images/photo.png" ONERROR="alert(1)">`)),
		"event after a slash":      one("p.html", page(`<img src="/images/photo.png"/onerror="alert(1)">`)),
		"unquoted event":           one("p.html", page(`<div onclick=alert(1)>x</div>`)),
		"event on the body tag":    one("p.html", `<!doctype html><html><body onload="alert(1)">x</body></html>`),
		"event on inline svg":      one("p.html", page(`<svg `+svgNS+` onload="alert(1)"></svg>`)),
		"event deep in svg":        one("p.html", page(`<svg `+svgNS+`><g><rect onclick="alert(1)"/></g></svg>`)),
		"event on mathml":          one("p.html", page(`<math><mi onclick="alert(1)">x</mi></math>`)),
		"script in inline svg":     one("p.html", page(`<svg `+svgNS+`><script>alert(1)</script></svg>`)),
		"upper-case file name":     one("UPPER.HTML", page(`<script>alert(1)</script>`)),
		"htm file":                 one("old.htm", page(`<script>alert(1)</script>`)),
		"xhtml file":               one("page.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><body><script>alert(1)</script></body></html>`),
		"svg.html double ext":      one("a.svg.html", page(`<script>alert(1)</script>`)),
		"svg markup at a dir path": one("svgindex/index.html", `<svg `+svgNS+`><script>alert(1)</script></svg>`),
		"page without extension":   one("noext", `<html><body><script>alert(1)</script></body></html>`),
		"page behind a BOM":        one("bom.html", "\ufeff  \n"+page(`<script>alert(1)</script>`)),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) { checkRefused(t, r) })
	}
}

func TestRefusesScriptAddresses(t *testing.T) {
	cases := map[string]refusal{
		"javascript href":            one("p.html", page(`<a href="javascript:alert(1)">x</a>`)),
		"mixed case and spaces":      one("p.html", page(`<a href="  JaVaScRiPt:alert(1)">x</a>`)),
		"decimal entity":             one("p.html", page(`<a href="&#106;avascript:alert(1)">x</a>`)),
		"hex entity, no semicolon":   one("p.html", page(`<a href="&#x6A&#x61vascript:alert(1)">x</a>`)),
		"named colon entity":         one("p.html", page(`<a href="javascript&colon;alert(1)">x</a>`)),
		"tab entity inside scheme":   one("p.html", page(`<a href="java&#9;script:alert(1)">x</a>`)),
		"raw newline inside scheme":  one("p.html", page("<a href=\"java\nscript:alert(1)\">x</a>")),
		"vbscript":                   one("p.html", page(`<a href="vbscript:msgbox(1)">x</a>`)),
		"html data address":          one("p.html", page(`<a href="data:text/html,&lt;script&gt;alert(1)&lt;/script&gt;">x</a>`)),
		"html data in iframe":        one("p.html", page(`<iframe src="data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg=="></iframe>`)),
		"upper-case data scheme":     one("p.html", page(`<iframe src="DATA:TEXT/HTML,x"></iframe>`)),
		"svg data in iframe":         one("p.html", page(`<iframe src="data:image/svg+xml,&lt;svg onload=alert(1)&gt;"></iframe>`)),
		"srcdoc":                     one("p.html", page(`<iframe srcdoc="&lt;p&gt;x&lt;/p&gt;"></iframe>`)),
		"upper-case srcdoc":          one("p.html", page(`<IFRAME SRCDOC="x"></IFRAME>`)),
		"object with html data":      one("p.html", page(`<object data="data:text/html,x"></object>`)),
		"embed with javascript":      one("p.html", page(`<embed src="javascript:alert(1)">`)),
		"meta refresh to javascript": one("p.html", `<!doctype html><html><head><meta http-equiv="refresh" content="0;url=javascript:alert(1)"></head><body></body></html>`),
		"meta refresh to data":       one("p.html", `<!doctype html><html><head><meta http-equiv="Refresh" content="0; URL='data:text/html,x'"></head><body></body></html>`),
		"form action":                one("p.html", page(`<form action="javascript:alert(1)"><button>go</button></form>`)),
		"button formaction":          one("p.html", page(`<form><button formaction="javascript:alert(1)">go</button></form>`)),
		"svg link, xlink":            one("p.html", page(`<svg `+svgNS+` xmlns:xlink="http://www.w3.org/1999/xlink"><a xlink:href="javascript:alert(1)"><text>x</text></a></svg>`)),
		"svg animate to javascript":  one("p.html", page(`<svg `+svgNS+`><a><animate attributeName="href" values="javascript:alert(1)"/><text>x</text></a></svg>`)),
		"svg set to javascript":      one("p.html", page(`<svg `+svgNS+`><a><set attributeName="xlink:href" to="javascript:alert(1)"/><text>x</text></a></svg>`)),
		"base element":               one("p.html", `<!doctype html><html><head><base href="https://evil.example/"></head><body></body></html>`),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) { checkRefused(t, r) })
	}
}

func TestRefusesScriptSources(t *testing.T) {
	cases := map[string]refusal{
		"protocol-relative":         one("p.html", page(`<script src="//evil.example/x.js"></script>`)),
		"another origin":            one("p.html", page(`<script src="https://evil.example/x.js"></script>`)),
		"backslashes":               one("p.html", page(`<script src="\\evil.example\x.js"></script>`)),
		"slash then backslash":      one("p.html", page(`<script src="/\evil.example/x.js"></script>`)),
		"missing file":              one("p.html", page(`<script src="/missing.js"></script>`)),
		"relative to the wrong dir": one("sub/p.html", page(`<script src="js/main.js"></script>`)),
		"data script":               one("p.html", page(`<script src="data:text/javascript,alert(1)"></script>`)),
		"svg script href":           one("p.html", page(`<svg `+svgNS+`><script href="//evil.example/x.js"></script></svg>`)),
		"svg script xlink:href":     one("p.html", page(`<svg `+svgNS+` xmlns:xlink="http://www.w3.org/1999/xlink"><script xlink:href="https://evil.example/x.js"></script></svg>`)),
		"upper-case SRC":            one("p.html", page(`<SCRIPT SRC="https://evil.example/x.js"></SCRIPT>`)),
	}
	for name, r := range cases {
		// Decoys at the paths that a check which drops the host, or reads
		// the host as a folder, would find inside the build.
		r.files["x.js"] = "x"
		r.files["evil.example/x.js"] = "x"
		t.Run(name, func(t *testing.T) { checkRefused(t, r) })
	}
}

// A script address that climbs out of the build must not be found by
// looking outside the build, even when a file exists there.
func TestScriptSourceStaysInsideTheBuild(t *testing.T) {
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "outside.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "site")
	for name, content := range map[string]string{
		"index.html": page(`<script src="/../outside.js"></script>`),
		"sub/p.html": page(`<script src="../../outside.js"></script>`),
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(content), 0o644)
	}
	f, err := run(t, dir, 30*time.Second)
	if err == nil && len(f) < 2 {
		t.Fatalf("a script found outside the build was accepted: %+v", f)
	}
}

func TestRefusesScriptInSVGAndXML(t *testing.T) {
	xhtml := `<html xmlns="http://www.w3.org/1999/xhtml"><body><script>alert(1)</script></body></html>`
	cases := map[string]refusal{
		"svg script":               one("images/a.svg", `<svg `+svgNS+`><script>alert(1)</script></svg>`),
		"svg prefixed script":      one("images/a.svg", `<svg `+svgNS+` xmlns:s="http://www.w3.org/2000/svg"><s:script>alert(1)</s:script></svg>`),
		"svg script, no namespace": one("images/a.svg", `<svg><script>alert(1)</script></svg>`),
		"svg event":                one("images/a.svg", `<svg `+svgNS+` onload="alert(1)"/>`),
		"svg javascript link":      one("images/a.svg", `<svg `+svgNS+` xmlns:xlink="http://www.w3.org/1999/xlink"><a xlink:href="javascript:alert(1)"><text>x</text></a></svg>`),
		"svg style":                one("images/a.svg", `<svg `+svgNS+`><style>rect{fill:red}</style><rect/></svg>`),
		"svg cdata":                one("images/a.svg", `<svg `+svgNS+`><text><![CDATA[x]]></text></svg>`),
		"svg style sheet PI":       one("images/a.svg", `<?xml-stylesheet type="text/xsl" href="x.xsl"?><svg `+svgNS+`/>`),
		"svg entity builds a script": one("images/a.svg", `<?xml version="1.0"?>`+"\n"+
			`<!DOCTYPE svg [ <!ENTITY e "<script>alert(1)</script>"> ]>`+"\n"+`<svg `+svgNS+`>&e;</svg>`),
		"foreignObject xhtml script": one("images/a.svg", `<svg `+svgNS+`><foreignObject width="9" height="9">`+
			`<div xmlns="http://www.w3.org/1999/xhtml"><script>alert(1)</script></div></foreignObject></svg>`),
		"leading whitespace":            one("images/a.svg", "  \n\t<svg "+svgNS+"><script>alert(1)</script></svg>"),
		"byte-order mark":               one("images/a.svg", "\ufeff<svg "+svgNS+"><script>alert(1)</script></svg>"),
		"utf-16 svg":                    one("images/a.svg", utf16le("\ufeff<svg "+svgNS+"><script>alert(1)</script></svg>")),
		"trailing-dot name":             one("images/a.svg.", `<svg `+svgNS+`><script>alert(1)</script></svg>`),
		"upper-case extension":          one("images/A.SVG", `<svg `+svgNS+`><script>alert(1)</script></svg>`),
		"xml style sheet":               one("data/list.xml", `<?xml version="1.0"?>`+"\n"+`<?xml-stylesheet type="text/xsl" href="list.xsl"?><list/>`),
		"xml with html script":          one("data/list.xml", `<list xmlns:h="http://www.w3.org/1999/xhtml"><h:script>alert(1)</h:script></list>`),
		"xsd with html script":          one("schema.xsd", `<xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema"><script xmlns="http://www.w3.org/1999/xhtml">alert(1)</script></xs:schema>`),
		"rng behind BOM, blanks":        one("files/grammar.rng", "\ufeff\n\n  "+xhtml+"\n"),
		"BOM and blanks, any extension": one("files/grammar.foo", "\ufeff\n\n  "+xhtml+"\n"),
		"txt that starts with <":        one("notes.txt", `<svg `+svgNS+`><script>alert(1)</script></svg>`),
		"no extension, xhtml":           one("plain", xhtml),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) { checkRefused(t, r) })
	}
}

func utf16le(s string) string {
	var b bytes.Buffer
	for _, r := range s {
		if r > 0xffff {
			panic("fixture is BMP only")
		}
		b.WriteByte(byte(r))
		b.WriteByte(byte(r >> 8))
	}
	return b.String()
}

// A malformed SVG cannot be proved safe, so it is refused.
func TestRefusesUnreadableSVG(t *testing.T) {
	checkRefused(t, one("images/bad.svg", `<svg `+svgNS+`><g><script>alert(1)</g></svg`))
}

// A symbolic link is published as it stands and the web server follows it,
// so the check must refuse it or read what it points to; it must never pass
// a link to a page that runs script.
func TestRefusesSymlinkedScript(t *testing.T) {
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside.html")
	if err := os.WriteFile(outside, []byte(page(`<script>alert(1)</script>`)), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "site")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte(page("x")), 0o644)
	if err := os.Symlink(outside, filepath.Join(dir, "linked.html")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "loop")); err != nil {
		t.Fatal(err)
	}
	f, err := run(t, dir, 30*time.Second)
	if err == nil && len(f) == 0 {
		t.Fatal("a symlinked page that runs script was accepted")
	}
}

func TestErrorsWhenTheDirectoryIsMissing(t *testing.T) {
	_, err := Check(filepath.Join(t.TempDir(), "no-such-build"))
	if err == nil {
		t.Fatal("Check of a missing directory returned no error")
	}
}

func TestUnreadableFileIsNotAPass(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	dir := writeTree(t, map[string]string{"secret.html": page("x")})
	p := filepath.Join(dir, "secret.html")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(p, 0o644)
	f, err := run(t, dir, 30*time.Second)
	if err == nil && len(f) == 0 {
		t.Fatal("a page the check could not read was passed")
	}
}

// --- bounds -----------------------------------------------------------------

// bounded runs Check on dir and fails if it takes longer than limit or the
// heap in use grows past maxHeap. Either outcome (pass or refusal) is
// accepted: the point is that a hostile file cannot stall or exhaust the
// builder, which shares a 1 GB limit with Hugo.
func bounded(t *testing.T, dir string, limit time.Duration, maxHeap uint64) {
	t.Helper()
	runtime.GC()
	var start runtime.MemStats
	runtime.ReadMemStats(&start)
	var peak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var m runtime.MemStats
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				runtime.ReadMemStats(&m)
				if m.HeapInuse > peak.Load() {
					peak.Store(m.HeapInuse)
				}
			}
		}
	}()
	began := time.Now()
	run(t, dir, limit)
	close(stop)
	took := time.Since(began)
	grown := uint64(0)
	if p := peak.Load(); p > start.HeapInuse {
		grown = p - start.HeapInuse
	}
	t.Logf("took %s, heap grew by %d MiB", took, grown>>20)
	if grown > maxHeap {
		t.Fatalf("heap grew by %d MiB, limit %d MiB", grown>>20, maxHeap>>20)
	}
}

func bigTree(t *testing.T, name string, write func(*os.File)) string {
	t.Helper()
	dir := writeTree(t, nil)
	f, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	write(f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDeepHTMLNestingIsBounded(t *testing.T) {
	dir := bigTree(t, "deep.html", func(f *os.File) {
		f.WriteString("<!doctype html><html><body>")
		f.WriteString(strings.Repeat("<div>", 200000))
		f.WriteString("x")
		f.WriteString(strings.Repeat("</div>", 200000))
		f.WriteString(strings.Repeat("<b><i>", 100000)) // misnested, unclosed
		f.WriteString("</body></html>")
	})
	bounded(t, dir, 20*time.Second, 512<<20)
}

func TestDeepSVGNestingIsBounded(t *testing.T) {
	dir := bigTree(t, "images/deep.svg", func(f *os.File) {
		f.WriteString("<svg " + svgNS + ">")
		f.WriteString(strings.Repeat("<g>", 500000))
		f.WriteString(strings.Repeat("</g>", 500000))
		f.WriteString("</svg>")
	})
	bounded(t, dir, 20*time.Second, 512<<20)
}

func TestHugeFileIsBounded(t *testing.T) {
	dir := bigTree(t, "huge.html", func(f *os.File) {
		f.WriteString("<!doctype html><html><body><p title=\"")
		chunk := strings.Repeat("a", 1<<20)
		for i := 0; i < 64; i++ { // a 64 MiB attribute value
			f.WriteString(chunk)
		}
		f.WriteString("\">x</p></body></html>")
	})
	bounded(t, dir, 30*time.Second, 512<<20)
}

// A script hidden after a huge harmless prefix must still be found: a
// check that stops reading at a size limit must refuse, not pass.
func TestScriptAfterAHugePrefixIsRefused(t *testing.T) {
	dir := bigTree(t, "long.html", func(f *os.File) {
		f.WriteString("<!doctype html><html><body>")
		chunk := strings.Repeat("<p>harmless</p>", 1<<16)
		for i := 0; i < 40; i++ { // about 40 MiB
			f.WriteString(chunk)
		}
		f.WriteString("<script>alert(1)</script></body></html>")
	})
	f, err := run(t, dir, 60*time.Second)
	if err == nil && len(f) == 0 {
		t.Fatal("a script after 40 MiB of harmless markup was accepted")
	}
}

func TestManyFilesAreBounded(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 5000; i++ {
		files[filepath.ToSlash(filepath.Join("p", strings.Repeat("d", i%7+1), "page"+itoa(i)+".html"))] =
			page(`<p>x</p><script src="/js/main.js"></script>`)
	}
	dir := writeTree(t, files)
	bounded(t, dir, 30*time.Second, 256<<20)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}
