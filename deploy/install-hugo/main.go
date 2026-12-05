// Command install-hugo downloads the Hugo release named in deploy/hugo-version
// (standard edition), checks it against the release's published SHA-256
// sums and installs the binary. It runs at image build time and in CI only;
// the runtime image is read-only and never downloads Hugo.
package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

func main() {
	versionFile := flag.String("version-file", "deploy/hugo-version", "file naming the Hugo version (X.Y.Z; '#' comments allowed)")
	out := flag.String("out", "/out/hugo", "where to install the hugo binary")
	arch := flag.String("arch", "", "target architecture: amd64 or arm64")
	flag.Parse()

	if *arch != "amd64" && *arch != "arm64" {
		fatal("--arch must be amd64 or arm64, got %q", *arch)
	}
	version, err := readVersion(*versionFile)
	if err != nil {
		fatal("%v", err)
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	if err := install(client, version, *arch, *out); err != nil {
		fatal("hugo %s: %v", version, err)
	}
	fmt.Printf("installed hugo %s (%s) at %s\n", version, *arch, *out)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "install-hugo: "+format+"\n", args...)
	os.Exit(1)
}

// readVersion returns the one version the file names.
func readVersion(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var versions []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !versionRe.MatchString(line) {
			return "", fmt.Errorf("%s: invalid version %q (want X.Y.Z)", path, line)
		}
		versions = append(versions, line)
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if len(versions) != 1 {
		return "", fmt.Errorf("%s must name exactly one version, found %d", path, len(versions))
	}
	return versions[0], nil
}

func install(client *http.Client, version, arch, destPath string) error {
	base := fmt.Sprintf("https://github.com/gohugoio/hugo/releases/download/v%s", version)
	tarball := fmt.Sprintf("hugo_%s_linux-%s.tar.gz", version, arch)

	sums, err := fetch(client, fmt.Sprintf("%s/hugo_%s_checksums.txt", base, version))
	if err != nil {
		return fmt.Errorf("fetch checksums: %w", err)
	}
	wantSum, err := findChecksum(string(sums), tarball)
	if err != nil {
		return err
	}

	archive, err := fetch(client, base+"/"+tarball)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", tarball, err)
	}
	gotSum := sha256.Sum256(archive)
	if hex.EncodeToString(gotSum[:]) != wantSum {
		return fmt.Errorf("checksum mismatch for %s: got %x, want %s", tarball, gotSum, wantSum)
	}

	return extractHugo(archive, destPath)
}

func fetch(client *http.Client, url string) ([]byte, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func findChecksum(sums, filename string) (string, error) {
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == filename {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("no checksum entry for %s", filename)
}

func extractHugo(archive []byte, destPath string) error {
	gz, err := gzip.NewReader(strings.NewReader(string(archive)))
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("archive contains no hugo binary")
		}
		if err != nil {
			return err
		}
		if filepath.Base(hdr.Name) != "hugo" || hdr.Typeflag != tar.TypeReg {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}
}
