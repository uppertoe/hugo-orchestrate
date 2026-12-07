// Package contentcheck reads a finished Hugo build before it is published
// and reports anything in it that could run script in a reader's browser.
//
// Static sites take content from editors, through a CMS that commits
// straight to the site's repository, and the orchestrator publishes whatever
// the repository holds. The sites' own checks run in CI beside that publish,
// not before it, so this package is the check that stands between a commit
// and the live site. It is independent of any one site's theme or tooling.
//
// In pages (.html, .htm) it refuses:
//   - an inline <script> (a JSON data block is allowed), a script whose
//     address is not a file of the build, and a <script> with a repeated
//     attribute;
//   - any on...= event attribute, srcdoc=, <base>, a CDATA section, and a
//     <style> inside <svg> or <math>;
//   - a javascript: or vbscript: address, any data: address other than a
//     PNG, JPEG, GIF, WebP or AVIF image, and a meta refresh to either;
//   - an animation of a link's address or of an event attribute.
//
// SVG, XML and XHTML files, whatever their first bytes, and any other file
// that starts with <, are read as namespace-aware XML; they are refused for
// a DOCTYPE or entity, a processing instruction other than <?xml?>, a CDATA
// section, an element that runs script, styles or shows another document
// (by local name, under any prefix), a <use> that loads another file, an
// event attribute, a script or non-raster data: address, or not being
// well-formed. A file that starts with a UTF-16 byte-order mark, or a
// symbolic link, is refused outright. So is a page larger than
// MaxFileBytes, and a tag with more than MaxAttrs attributes, which bound
// the memory the check uses.
//
// Pages are read with the streaming HTML5 tokenizer of golang.org/x/net/html
// (never a tree, whose depth a hostile page controls), and again as plain
// text, tag by tag, so that no difference between the tokenizer and a
// browser can hide anything.
package contentcheck

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	nethtml "golang.org/x/net/html"
)

// Finding is one reason a build may not be published.
type Finding struct {
	Path   string // slash-separated, relative to the checked directory
	Rule   string // a short, stable name for what was refused
	Detail string // what was found, shortened for a log line
}

func (f Finding) String() string {
	if f.Detail == "" {
		return f.Path + ": " + f.Rule
	}
	return f.Path + ": " + f.Rule + " (" + f.Detail + ")"
}

// MaxFileBytes bounds how much of one file is read. A larger file that
// would need reading is refused, so that size cannot hide anything. With
// the bounds below, checking one file at this size stays well inside the
// orchestrator's memory limit, which it shares with Hugo.
const MaxFileBytes = 8 << 20

// MaxAttrs bounds the attributes read from one tag. A tag with more is
// refused: no page needs them, and each one costs memory to hold.
const MaxAttrs = 256

var (
	htmlExts = map[string]bool{".html": true, ".htm": true}
	xmlExts  = map[string]bool{
		".svg": true, ".svgz": true, ".xml": true, ".xhtml": true, ".xht": true, ".xhtm": true,
		".xsd": true, ".rng": true, ".xsl": true, ".xslt": true, ".rss": true, ".atom": true,
	}

	scriptSchemeRe = regexp.MustCompile(`(?i)^(?:javascript|vbscript):`)
	dataRe         = regexp.MustCompile(`(?i)^data:`)
	rasterDataRe   = regexp.MustCompile(`(?i)^data:image/(?:png|jpeg|gif|webp|avif)[;,]`)
	anySchemeRe    = regexp.MustCompile(`(?i)(?:java|vb)script:`)
	refreshURLRe   = regexp.MustCompile(`(?i)url\s*=\s*['"]?\s*([^'"]*)`)
	controlRe      = regexp.MustCompile(`[\x00-\x20]`)
	attrRe         = regexp.MustCompile(`(?is)([^\s"'>/=]+)(?:\s*=\s*("[^"]*"|'[^']*'|[^\s"'>]+))?`)
	cdataRe        = regexp.MustCompile(`(?i)<!\[CDATA\[`)

	urlAttrs = map[string]bool{
		"href": true, "src": true, "action": true, "formaction": true, "xlink:href": true, "data": true,
		"poster": true, "background": true, "ping": true, "cite": true, "lowsrc": true, "dynsrc": true,
		"manifest": true, "codebase": true, "longdesc": true, "usemap": true, "icon": true, "srcset": false,
		"to": true, "from": true, "values": true, "by": true,
	}
	animations      = map[string]bool{"animate": true, "set": true, "animatemotion": true, "animatetransform": true, "animatecolor": true}
	xmlBannedLocals = map[string]bool{
		"script": true, "foreignobject": true, "iframe": true, "embed": true, "object": true, "frame": true,
		"frameset": true, "handler": true, "listener": true, "applet": true, "base": true, "meta": true,
		"style": true,
	}
	jsonScriptTypes = map[string]bool{"application/json": true, "application/ld+json": true}
)

// Check reads every file under dir and returns what it found. A non-nil
// error means the check could not finish, and the caller must refuse the
// build.
func Check(dir string) ([]Finding, error) { return CheckOrigins(dir) }

// CheckOrigins is Check for a site served at origins (such as
// "https://handbook.example.org"): a script address that names one of them,
// as a theme's absolute links do, is read as a path on the site itself.
func CheckOrigins(dir string, origins ...string) ([]Finding, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("content check: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("content check: %s is not a directory", dir)
	}
	c := &checker{root: dir, origins: map[string]bool{}}
	for _, o := range origins {
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			c.origins[strings.ToLower(u.Scheme+"://"+u.Host)] = true
		}
	}
	var out []Finding
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 {
			out = append(out, Finding{Path: rel, Rule: "symlink", Detail: "a link is served as what it points to"})
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			if !d.IsDir() {
				out = append(out, Finding{Path: rel, Rule: "not-a-regular-file"})
			}
			return nil
		}
		fs, ferr := c.file(p, rel)
		if ferr != nil {
			return ferr
		}
		out = append(out, fs...)
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("content check: %w", err)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

type checker struct {
	root    string
	origins map[string]bool
}

func (c *checker) file(abs, rel string) ([]Finding, error) {
	ext := strings.ToLower(path.Ext(rel))
	f, err := os.Open(abs)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	head = head[:n]
	if bytes.HasPrefix(head, []byte{0xff, 0xfe}) || bytes.HasPrefix(head, []byte{0xfe, 0xff}) {
		return []Finding{{Path: rel, Rule: "utf16-file", Detail: "a UTF-16 byte-order mark"}}, nil
	}
	isHTML, isXML, isJSON := htmlExts[ext], xmlExts[ext], ext == ".json"
	sniffed := !isHTML && !isXML && startsWithMarkup(head)
	if !isHTML && !isXML && !isJSON && !sniffed {
		return nil, nil
	}
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > MaxFileBytes {
		return []Finding{{Path: rel, Rule: "file-too-large", Detail: fmt.Sprintf("%d bytes, more than the check reads", info.Size())}}, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	var out []Finding
	switch {
	case isHTML:
		out = c.page(rel, string(data))
	case isXML:
		out = checkXML(rel, data)
	case isJSON:
		// A search index's strings are page text, which a theme may insert
		// into a page as HTML.
		out = c.textPass(rel, html.UnescapeString(string(data)))
	case sniffed:
		// Served as something a browser could read as a document: read it
		// both ways.
		out = append(checkXML(rel, data), c.page(rel, string(data))...)
	}
	return dedupe(out), nil
}

func (c *checker) page(rel, page string) []Finding {
	// The tokenizer holds every attribute of a tag at once, so a tag with
	// millions of them would cost gigabytes; such a page is refused before
	// it is tokenized.
	if tag := crowdedTag(page); tag != "" {
		return []Finding{{Path: rel, Rule: "too-many-attributes", Detail: fmt.Sprintf("more than %d on <%s>", MaxAttrs, tag)}}
	}
	out := c.checkHTML(rel, page)
	out = append(out, c.textPass(rel, withoutComments(page))...)
	if cdataRe.MatchString(page) {
		out = append(out, Finding{Path: rel, Rule: "cdata-section"})
	}
	return out
}

// crowdedTag returns the name of the first tag that holds more than
// MaxAttrs space-separated parts, reading quotes as a browser does, or "".
// It walks the page once and allocates nothing.
func crowdedTag(page string) string {
	for i := 0; i < len(page); i++ {
		if page[i] != '<' || i+1 >= len(page) {
			continue
		}
		n := page[i+1]
		if !(n|0x20 >= 'a' && n|0x20 <= 'z') {
			continue
		}
		parts, inSpace := 0, false
		var q byte
		j := i + 1
		for ; j < len(page); j++ {
			ch := page[j]
			if q != 0 {
				if ch == q {
					q = 0
				}
				continue
			}
			if ch == '>' {
				break
			}
			switch ch {
			case '"', '\'':
				q = ch
			case ' ', '\t', '\n', '\r', '\f', '/':
				inSpace = true
				continue
			}
			if inSpace {
				parts++
				inSpace = false
				if parts > MaxAttrs {
					end := i + 1
					for end < len(page) && end < i+40 && page[end] > ' ' && page[end] != '>' && page[end] != '/' {
						end++
					}
					return strings.ToLower(page[i+1 : end])
				}
			}
		}
		i = j
	}
	return ""
}

// startsWithMarkup reports whether the first non-space bytes, after an
// optional UTF-8 byte-order mark, are <, so that a browser or a server's
// type sniffing could read the file as markup whatever its extension.
func startsWithMarkup(data []byte) bool {
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	return bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n\f\x00"), []byte("<"))
}

// withoutComments returns the page with its comments removed, where the
// HTML5 tokenizer (which ends a comment exactly where a browser does) finds
// them, so that the plain-text pass does not read a comment's prose as
// markup.
func withoutComments(page string) string {
	var b strings.Builder
	z := nethtml.NewTokenizer(strings.NewReader(page))
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			return b.String()
		}
		if tt == nethtml.CommentToken {
			b.WriteString(" ")
			continue
		}
		b.Write(z.Raw())
	}
}

func dedupe(in []Finding) []Finding {
	seen := map[string]bool{}
	var out []Finding
	for _, f := range in {
		k := f.Path + "\x00" + f.Rule + "\x00" + f.Detail
		if !seen[k] {
			seen[k] = true
			out = append(out, f)
		}
	}
	return out
}

func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}

// flatten decodes entities and drops the spaces and control characters
// that a browser ignores in an address's scheme.
func flatten(v string) string {
	if strings.IndexByte(v, '&') >= 0 {
		v = html.UnescapeString(v)
	}
	return strings.Map(func(r rune) rune {
		if r <= 0x20 {
			return -1
		}
		return r
	}, v)
}

// badAddress reports why an address may not appear in a page, or "".
func badAddress(v string) string {
	f := flatten(v)
	switch {
	case scriptSchemeRe.MatchString(f):
		return "script-address"
	case dataRe.MatchString(f) && !rasterDataRe.MatchString(f):
		return "data-address"
	}
	return ""
}

// scriptAllowed reports whether src names a file of this build: a path on
// the site itself (or on one of its origins), with no backslash, that
// stays inside the build and exists.
func (c *checker) scriptAllowed(fromRel, src string) bool {
	src = strings.TrimSpace(html.UnescapeString(src))
	if src == "" || controlRe.MatchString(src) || strings.Contains(src, `\`) {
		return false
	}
	u, err := url.Parse(src)
	if err != nil || u.Opaque != "" || u.User != nil {
		return false
	}
	if u.Scheme != "" || u.Host != "" {
		if u.Scheme == "" || !c.origins[strings.ToLower(u.Scheme+"://"+u.Host)] {
			return false
		}
	}
	p := u.Path
	if p == "" {
		return false
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + path.Dir(fromRel) + "/" + p
	}
	// Resolve . and .. as a browser does, but refuse an address that would
	// climb above the site's root.
	var parts []string
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "", ".":
		case "..":
			if len(parts) == 0 {
				return false
			}
			parts = parts[:len(parts)-1]
		default:
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return false
	}
	target := filepath.Join(append([]string{c.root}, parts...)...)
	info, err := os.Lstat(target)
	return err == nil && info.Mode().IsRegular()
}

// checkHTML streams a page through the HTML5 tokenizer, as a browser reads
// it, and reports scripts, event attributes and unsafe addresses.
func (c *checker) checkHTML(rel, page string) []Finding {
	var out []Finding
	add := func(rule, detail string) { out = append(out, Finding{Path: rel, Rule: rule, Detail: short(detail)}) }
	z := nethtml.NewTokenizer(strings.NewReader(page))
	z.SetMaxBuf(MaxFileBytes + 1024)
	foreign := 0 // depth of open <svg> and <math> elements
	inScript, scriptData, scriptIsData := false, "", false
	for {
		tt := z.Next()
		if tt == nethtml.ErrorToken {
			if !errors.Is(z.Err(), io.EOF) {
				add("unreadable-html", z.Err().Error())
			}
			break
		}
		switch tt {
		case nethtml.StartTagToken, nethtml.SelfClosingTagToken:
			// Read the tag's attributes one at a time (z.Token would copy
			// them all into one slice first), and stop at MaxAttrs.
			nameB, more := z.TagName()
			name := strings.ToLower(string(nameB))
			attrs := map[string]string{}
			for n := 0; more; n++ {
				if n == MaxAttrs {
					add("too-many-attributes", fmt.Sprintf("more than %d on <%s>", MaxAttrs, name))
					break
				}
				var k, v []byte
				k, v, more = z.TagAttr()
				key := strings.ToLower(string(k))
				val := string(v)
				if _, dup := attrs[key]; !dup {
					attrs[key] = val
				}
				c.checkAttr(name, key, val, add)
			}
			switch name {
			case "base":
				add("base-element", "")
			case "style":
				if foreign > 0 {
					add("style-in-foreign-content", "<style> inside <svg> or <math>")
				}
			case "meta":
				if strings.EqualFold(strings.TrimSpace(attrs["http-equiv"]), "refresh") {
					if m := refreshURLRe.FindStringSubmatch(attrs["content"]); m != nil {
						if r := badAddress(m[1]); r != "" {
							add(r, "meta refresh to "+m[1])
						}
					}
				}
			}
			if animations[name] {
				target := strings.ToLower(attrs["attributename"])
				if target == "href" || target == "xlink:href" {
					add("animated-link-address", "<"+name+">")
				}
				if strings.HasPrefix(target, "on") {
					add("animated-event-attribute", "<"+name+">")
				}
			}
			if (name == "svg" || name == "math") && tt == nethtml.StartTagToken {
				foreign++
			}
			if name == "script" {
				src, hasSrc := attrs["src"]
				for _, k := range []string{"href", "xlink:href"} {
					if v, ok := attrs[k]; ok {
						src, hasSrc = v, true
					}
				}
				if hasSrc {
					if !c.scriptAllowed(rel, src) {
						add("script-not-in-build", src)
					}
				} else if tt == nethtml.StartTagToken {
					inScript, scriptData = true, ""
					scriptIsData = jsonScriptTypes[strings.ToLower(strings.TrimSpace(attrs["type"]))]
				} else {
					add("inline-script", "")
				}
			}
		case nethtml.TextToken:
			if inScript && len(scriptData) < 200 {
				t := z.Text()
				if len(t) > 200 {
					t = t[:200]
				}
				scriptData += string(t)
			}
		case nethtml.EndTagToken:
			nameB, _ := z.TagName()
			name := strings.ToLower(string(nameB))
			if name == "script" && inScript {
				inScript = false
				if !scriptIsData {
					add("inline-script", scriptData)
				}
			}
			if (name == "svg" || name == "math") && foreign > 0 {
				foreign--
			}
		}
	}
	if inScript && !scriptIsData {
		add("inline-script", scriptData)
	}
	return out
}

func (c *checker) checkAttr(element, key, val string, add func(rule, detail string)) {
	if strings.HasPrefix(key, "on") {
		add("event-attribute", key+"= on <"+element+">")
		return
	}
	if key == "srcdoc" {
		add("srcdoc", "<"+element+">")
		return
	}
	if urlAttrs[key] {
		if r := badAddress(val); r != "" {
			add(r, key+"= on <"+element+">: "+val)
			return
		}
	}
	if (key == "values" || key == "to" || key == "from" || key == "by") && anySchemeRe.MatchString(flatten(val)) {
		add("script-address", key+"= on <"+element+">: "+val)
	}
}

// textPass repeats the checks on the page as plain text, tag by tag, so
// that no difference between the tokenizer and a browser (foreign content,
// a repeated attribute) can hide anything. It walks the text once: each <
// that starts a tag is read to the next > both with and without regard to
// quotes, so that a quote cannot hide the end of a tag in either reading.
func (c *checker) textPass(rel, text string) []Finding {
	var out []Finding
	add := func(rule, detail string) { out = append(out, Finding{Path: rel, Rule: rule, Detail: short(detail)}) }
	reported := map[string]bool{}
	once := func(rule, detail string) {
		if !reported[rule+"\x00"+detail] {
			reported[rule+"\x00"+detail] = true
			add(rule, detail)
		}
	}
	foreign := 0
	foreignStyle := false
	for i := 0; i < len(text); i++ {
		if text[i] != '<' || i+1 >= len(text) {
			continue
		}
		n := text[i+1]
		if !(n == '!' || n == '/' || (n|0x20 >= 'a' && n|0x20 <= 'z')) {
			continue
		}
		plain := tagEnd(text, i, false)
		quoted := tagEnd(text, i, true)
		for _, tag := range []string{text[i:plain], text[i:quoted]} {
			c.scanTag(rel, tag, once)
		}
		lower := strings.ToLower(text[i:min(plain, i+8)])
		switch {
		case strings.HasPrefix(lower, "<svg") || strings.HasPrefix(lower, "<math"):
			foreign++
		case strings.HasPrefix(lower, "</svg") || strings.HasPrefix(lower, "</math"):
			if foreign > 0 {
				foreign--
			}
		case strings.HasPrefix(lower, "<style") && foreign > 0 && !foreignStyle:
			foreignStyle = true
			add("style-in-foreign-content", "<style> inside <svg> or <math>")
		}
	}
	return out
}

// tagEnd returns the index just past the tag that starts at i: the next >,
// or, reading quotes, the next > outside a quoted value; or the next <, or
// the end of the text.
func tagEnd(text string, i int, quotes bool) int {
	var q byte
	for j := i + 1; j < len(text); j++ {
		ch := text[j]
		if quotes && q != 0 {
			if ch == q {
				q = 0
			}
			continue
		}
		switch {
		case quotes && (ch == '"' || ch == '\''):
			q = ch
		case ch == '>':
			return j + 1
		case ch == '<':
			return j
		}
	}
	return len(text)
}

// scanTag checks one tag read as plain text.
func (c *checker) scanTag(rel, tag string, add func(rule, detail string)) {
	lower := strings.ToLower(tag)
	if strings.HasPrefix(lower, "<base") && (len(lower) == 5 || strings.ContainsAny(lower[5:6], " \t\r\n\f/>")) {
		add("base-element", "")
	}
	if strings.HasPrefix(lower, "<![cdata[") {
		add("cdata-section", "")
	}
	if attrAfterSeparator(lower, "on", true) {
		add("event-attribute", tag)
	}
	if attrAfterSeparator(lower, "srcdoc", false) {
		add("srcdoc", tag)
	}
	// Only a tag that holds "script" or an entity can spell a script scheme.
	if (strings.Contains(lower, "script") || strings.IndexByte(lower, '&') >= 0) && anySchemeRe.MatchString(flatten(tag)) {
		add("script-address", tag)
	}
	if strings.HasPrefix(lower, "<script") && (len(lower) == 7 || strings.ContainsAny(lower[7:8], " \t\r\n\f/>")) {
		c.scanScriptTag(rel, tag, add)
	}
}

// attrAfterSeparator reports whether lower holds an attribute named name
// (or, with prefix, any name starting with it and followed by letters)
// after a space, slash or quote, and followed by optional spaces and =.
func attrAfterSeparator(lower, name string, prefix bool) bool {
	for k := 1; k+len(name) < len(lower); k++ {
		switch lower[k-1] {
		case ' ', '\t', '\r', '\n', '\f', '/', '"', '\'':
		default:
			continue
		}
		if !strings.HasPrefix(lower[k:], name) {
			continue
		}
		j := k + len(name)
		if prefix {
			start := j
			for j < len(lower) && lower[j] >= 'a' && lower[j] <= 'z' {
				j++
			}
			if j == start {
				continue
			}
		}
		for j < len(lower) && (lower[j] == ' ' || lower[j] == '\t' || lower[j] == '\r' || lower[j] == '\n' || lower[j] == '\f') {
			j++
		}
		if j < len(lower) && lower[j] == '=' {
			return true
		}
	}
	return false
}

// scanScriptTag checks a <script> start tag read as plain text.
func (c *checker) scanScriptTag(rel, tag string, add func(rule, detail string)) {
	inner := strings.TrimSuffix(tag[len("<script"):], ">")
	seen := map[string]bool{}
	var srcs []string
	repeated, dataType := false, false
	found := attrRe.FindAllStringSubmatch(inner, MaxAttrs+1)
	if len(found) > MaxAttrs {
		add("too-many-attributes", fmt.Sprintf("more than %d on <script>", MaxAttrs))
		return
	}
	for _, a := range found {
		name := strings.ToLower(a[1])
		val := strings.Trim(a[2], `"'`)
		if seen[name] {
			repeated = true
		}
		seen[name] = true
		if name == "src" || name == "href" || name == "xlink:href" {
			srcs = append(srcs, val)
		}
		if name == "type" && jsonScriptTypes[strings.ToLower(strings.TrimSpace(html.UnescapeString(val)))] {
			dataType = true
		}
	}
	switch {
	case repeated || len(srcs) > 1:
		add("script-repeated-attribute", tag)
	case len(srcs) == 0 && !dataType:
		add("inline-script", tag)
	case len(srcs) == 1 && !c.scriptAllowed(rel, srcs[0]):
		add("script-not-in-build", srcs[0])
	}
}

// checkXML reads a file as namespace-aware XML.
func checkXML(rel string, data []byte) []Finding {
	var out []Finding
	add := func(rule, detail string) { out = append(out, Finding{Path: rel, Rule: rule, Detail: short(detail)}) }
	if strings.HasSuffix(strings.ToLower(rel), ".svgz") {
		add("compressed-svg", "the check cannot read it")
		return out
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if bytes.Contains(data, []byte("<![CDATA[")) {
		add("cdata-section", "")
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = true
	// No entities but the five predefined ones: an undefined entity is an
	// error, never an expansion.
	d.Entity = map[string]string{}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			add("not-well-formed-xml", err.Error())
			break
		}
		switch t := tok.(type) {
		case xml.Directive:
			text := strings.ToUpper(strings.TrimSpace(string(t)))
			switch {
			case strings.HasPrefix(text, "DOCTYPE"):
				add("xml-doctype", string(t))
			case strings.HasPrefix(text, "ENTITY"):
				add("xml-entity", string(t))
			default:
				add("xml-directive", string(t))
			}
		case xml.ProcInst:
			if strings.ToLower(t.Target) != "xml" {
				add("xml-processing-instruction", t.Target)
			}
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if xmlBannedLocals[local] {
				add("xml-banned-element", "<"+local+">")
			}
			values := map[string]string{}
			for _, a := range t.Attr {
				lk := strings.ToLower(a.Name.Local)
				values[lk] = a.Value
				if strings.HasPrefix(lk, "on") {
					add("event-attribute", lk+"= on <"+local+">")
					continue
				}
				f := controlRe.ReplaceAllString(a.Value, "")
				switch {
				case scriptSchemeRe.MatchString(f) || anySchemeRe.MatchString(f):
					add("script-address", lk+"= on <"+local+">: "+a.Value)
				case dataRe.MatchString(f) && !(local == "image" && lk == "href" && rasterDataRe.MatchString(f)):
					add("data-address", lk+"= on <"+local+">")
				}
			}
			if animations[local] {
				target := strings.ToLower(values["attributename"])
				if i := strings.LastIndex(target, ":"); i >= 0 {
					target = target[i+1:]
				}
				if target == "href" {
					add("animated-link-address", "<"+local+">")
				}
				if strings.HasPrefix(target, "on") {
					add("animated-event-attribute", "<"+local+">")
				}
			}
			if local == "use" {
				if href := strings.TrimSpace(values["href"]); href != "" && !strings.HasPrefix(href, "#") {
					add("external-use", href)
				}
			}
		}
	}
	return out
}
