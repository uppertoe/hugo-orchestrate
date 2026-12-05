package build

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Every hugo run carries the security policy in its environment.
func TestRunPassesSecurityPolicyToHugo(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "env.txt")
	fake := filepath.Join(dir, "hugo.sh")
	script := "#!/bin/sh\nenv > " + envFile + "\ntouch " + filepath.Join(dir, "out", "index.html") + "\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{HomeDir: dir}
	in := Input{Binary: fake, SourceDir: dir, DestDir: filepath.Join(dir, "out"), CacheDir: filepath.Join(dir, "cache"), Environment: "production"}
	if err := r.Run(context.Background(), in); err != nil {
		t.Fatalf("run: %v", err)
	}
	got, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range SecurityPolicy {
		if !strings.Contains(string(got), kv+"\n") {
			t.Errorf("hugo env missing %q:\n%s", kv, got)
		}
	}
}

// The tests below run the real Hugo binary named by ORCH_TEST_HUGO (CI
// installs the pinned version from deploy/hugo-manifest.txt) and skip
// without it. Each site's own hugo.toml tries to loosen the policy as far
// as Hugo allows; the build must still be refused.
func realHugo(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("ORCH_TEST_HUGO")
	if bin == "" {
		t.Skip("ORCH_TEST_HUGO is not set; skipping the real-Hugo policy tests")
	}
	return bin
}

const looseConfig = `baseURL = "https://example.test/"
disableKinds = ["taxonomy", "term", "RSS", "sitemap"]
[security]
  enableInlineShortcodes = true
  [security.exec]
    allow = ['.*']
    osEnv = ['.*']
  [security.funcs]
    getenv = ['.*']
  [security.http]
    urls = ['.*']
    methods = ['.*']
`

func writeSite(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["hugo.toml"] = looseConfig
	for name, body := range files {
		p := filepath.Join(dir, "site", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runSite(t *testing.T, bin, dir string) error {
	t.Helper()
	r := &Runner{HomeDir: filepath.Join(dir, "home")}
	return r.Run(context.Background(), Input{
		Binary:      bin,
		SourceDir:   filepath.Join(dir, "site"),
		DestDir:     filepath.Join(dir, "out"),
		CacheDir:    filepath.Join(dir, "cache"),
		Environment: "production",
	})
}

// A site that allows every program in its own config, and renders an
// AsciiDoc page, must not get Hugo to run the converter. The same site built
// without the policy does run it, which shows the site config alone would
// have been enough.
func TestPolicyRefusesExecAllowedBySiteConfig(t *testing.T) {
	bin := realHugo(t)
	dir := writeSite(t, map[string]string{
		"content/page.adoc":            "= Page\n\nBody.\n",
		"layouts/_default/single.html": "{{ .Content }}",
		"layouts/_default/list.html":   "list",
	})
	marker := filepath.Join(dir, "ran")
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\ntouch " + marker + "\ncat >/dev/null\necho '<p>converted</p>'\n"
	if err := os.WriteFile(filepath.Join(binDir, "asciidoctor"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Control: the site's config on its own lets Hugo run the program.
	saved := SecurityPolicy
	SecurityPolicy = nil
	_ = runSite(t, bin, dir)
	SecurityPolicy = saved
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control build did not run the fake asciidoctor, so the test proves nothing: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}

	err := runSite(t, bin, dir)
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("hugo ran an external program although the policy allows none")
	}
	if err == nil {
		t.Fatal("the build succeeded; it should fail when the AsciiDoc converter is refused")
	}
}

// getenv may read only HUGO_* variables, whatever the site allows.
func TestPolicyRefusesGetenvAllowedBySiteConfig(t *testing.T) {
	bin := realHugo(t)
	dir := writeSite(t, map[string]string{
		"layouts/index.html": `{{ getenv "PATH" }}`,
	})
	err := runSite(t, bin, dir)
	if err == nil || !strings.Contains(err.Error(), "security.funcs.getenv") {
		t.Fatalf("want a getenv policy refusal, got %v", err)
	}
}

// resources.GetRemote may reach only the theme CDNs, never an address on
// the server's own network.
func TestPolicyRefusesRemoteFetchAllowedBySiteConfig(t *testing.T) {
	bin := realHugo(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal"))
	}))
	defer srv.Close()
	dir := writeSite(t, map[string]string{
		"layouts/index.html": `{{ with resources.GetRemote "` + srv.URL + `/secret" }}{{ .Content }}{{ end }}`,
	})
	err := runSite(t, bin, dir)
	if err == nil || !strings.Contains(err.Error(), "security.http.urls") {
		t.Fatalf("want an http policy refusal, got %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the internal server received %d request(s)", n)
	}
}

// A site within the policy still builds.
func TestPolicyAllowsAPlainSite(t *testing.T) {
	bin := realHugo(t)
	dir := writeSite(t, map[string]string{
		"content/page.md":              "# Page\n\nBody.\n",
		"layouts/_default/single.html": "{{ .Content }}{{ getenv \"HUGO_ENVIRONMENT\" }}",
		"layouts/_default/list.html":   "list",
	})
	if err := runSite(t, bin, dir); err != nil {
		t.Fatalf("plain site: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "out", "page", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "production") {
		t.Errorf("getenv HUGO_ENVIRONMENT was not readable: %s", got)
	}
}
