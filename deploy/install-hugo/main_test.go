package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodSum = "fafdf1a78bb49fcf477407e11cb5a4e746cb819aeb870e80253b9e3a6be3537f"

func TestFindChecksum(t *testing.T) {
	sums := "# comment\n" + goodSum + "  hugo_0.171.1_linux-amd64.tar.gz\n"
	got, err := findChecksum(sums, "hugo_0.171.1_linux-amd64.tar.gz")
	if err != nil || got != goodSum {
		t.Fatalf("findChecksum = %q, %v; want the pinned sum", got, err)
	}
	for name, sums := range map[string]string{
		"missing":    goodSum + "  hugo_0.171.1_linux-arm64.tar.gz\n",
		"not sha256": "abc123  hugo_0.171.1_linux-amd64.tar.gz\n",
		"uppercase":  strings.ToUpper(goodSum) + "  hugo_0.171.1_linux-amd64.tar.gz\n",
		"twice":      goodSum + "  hugo_0.171.1_linux-amd64.tar.gz\n" + goodSum + "  hugo_0.171.1_linux-amd64.tar.gz\n",
	} {
		if _, err := findChecksum(sums, "hugo_0.171.1_linux-amd64.tar.gz"); err == nil {
			t.Errorf("%s: findChecksum accepted it", name)
		}
	}
}

// Every version the manifest lists has a pinned checksum for both
// architectures the image is built for, so a manifest bump without its
// checksums fails here rather than at image build.
func TestManifestVersionsArePinned(t *testing.T) {
	versions, err := readManifest(filepath.Join("..", "hugo-manifest.txt"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "hugo-checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		for _, arch := range []string{"amd64", "arm64"} {
			if _, err := findChecksum(string(raw), archiveName(v, arch)); err != nil {
				t.Error(err)
			}
		}
	}
}
