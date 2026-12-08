package contentcheck

import "testing"

// The site's own origin, from sites.yaml, lets a theme's absolute links to
// its own scripts pass; any other host is still refused.
func TestOriginsAcceptOnlyTheSiteItself(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"own.html": page(`<script src="https://handbook.example.org/js/main.js"></script>`),
	})
	f, err := CheckOrigins(dir, "https://handbook.example.org/")
	if err != nil || len(f) > 0 {
		t.Fatalf("the site's own absolute script address was refused: %v %+v", err, f)
	}
	f, err = Check(dir)
	if err == nil && len(f) == 0 {
		t.Fatal("an absolute script address was accepted without the site's origin")
	}
	dir = writeTree(t, map[string]string{
		"other.html": page(`<script src="https://other.example.org/js/main.js"></script>`),
		"http.html":  page(`<script src="http://handbook.example.org/js/main.js"></script>`),
	})
	f, _ = CheckOrigins(dir, "https://handbook.example.org/")
	if len(f) < 2 {
		t.Fatalf("another host or scheme was accepted as the site's own: %+v", f)
	}
}

func TestRefusesNonRasterDataAndUTF16AndDoctype(t *testing.T) {
	for name, r := range map[string]refusal{
		"plain-text data link":  one("p.html", page(`<a href="data:text/plain,hi">x</a>`)),
		"javascript data":       one("p.html", page(`<a href="data:application/javascript,alert(1)">x</a>`)),
		"svg data image":        one("p.html", page(`<img src="data:image/svg+xml,&lt;svg/&gt;">`)),
		"utf-16 page":           one("p.html", utf16le("\ufeff"+page("x"))),
		"utf-16 big-endian xml": one("d.xml", "\xfe\xff\x00<\x00a\x00/\x00>"),
		"svg doctype only":      one("images/d.svg", `<!DOCTYPE svg><svg `+svgNS+`/>`),
		"svg non-raster data":   one("images/d.svg", `<svg `+svgNS+`><image href="data:image/svg+xml;base64,PHN2Zy8+"/></svg>`),
	} {
		t.Run(name, func(t *testing.T) { checkRefused(t, r) })
	}
}

func TestRasterImagesInSVGPass(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"images/r.svg": `<svg ` + svgNS + `><image href="data:image/png;base64,iVBORw0KGgo="/><image href="data:image/jpeg;base64,AAAA"/></svg>`,
	})
	if f, err := Check(dir); err != nil || len(f) > 0 {
		t.Fatalf("raster data images in an SVG were refused: %v %+v", err, f)
	}
}
