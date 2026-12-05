// Package build runs the version-selected Hugo binary against a site
// checkout and validates the produced output before it may be published.
package build

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

const outputTailBytes = 4096

// SecurityPolicy is Hugo's security configuration for every build, passed
// through Hugo's HUGO_SECURITY_* environment overrides. Hugo applies those
// overrides after it has read the site's own configuration, so a site's
// hugo.toml (which CMS editors can change) cannot widen any of them.
//
//   - The only external program Hugo may run is git, which reads the page
//     dates for sites that set enableGitInfo. Asciidoctor, Pandoc, PostCSS,
//     Dart Sass, Tailwind and the Go toolchain are all refused, and git sees
//     only PATH and HOME from the environment.
//   - Templates may read only HUGO_* variables with getenv.
//   - resources.GetRemote may fetch only from the two CDNs the Hextra theme
//     uses (jsDelivr and unpkg), and only with GET, so a page cannot make
//     the builder fetch from an address inside the server.
//   - Inline shortcodes stay off, so content files cannot carry template code.
//
// A site that needs more must have the policy widened here, deliberately.
var SecurityPolicy = []string{
	"HUGO_SECURITY_EXEC_ALLOW=^git$",
	"HUGO_SECURITY_EXEC_OSENV=^(PATH|HOME)$",
	"HUGO_SECURITY_FUNCS_GETENV=^HUGO_",
	`HUGO_SECURITY_HTTP_URLS=^https://(cdn\.jsdelivr\.net|unpkg\.com)/`,
	"HUGO_SECURITY_HTTP_METHODS=(?i)^GET$",
	"HUGO_SECURITY_ENABLEINLINESHORTCODES=false",
}

// Runner executes hugo builds.
type Runner struct {
	HomeDir string // writable HOME under the work volume (read-only rootfs)
	// MemoryLimit, when set, is passed to hugo as GOMEMLIMIT. Hugo is a Go
	// program, so this is a soft ceiling: it collects more aggressively as it
	// approaches the limit rather than being killed at it. On a small host
	// that is the difference between a slow build and an exhausted machine.
	MemoryLimit string
}

// Input describes one hugo invocation.
type Input struct {
	Binary      string // resolved hugo binary path
	SourceDir   string // git checkout
	DestDir     string // fresh, empty build output dir
	CacheDir    string // per-site cache (--cacheDir), on the work volume
	Environment string // --environment
	BaseURL     string // optional --baseURL
	Timeout     time.Duration
}

// Run executes hugo with a fixed flag set (custom build commands are
// unsupported by design). On failure the error carries the tail of hugo's
// combined output so broken sites are debuggable from logs.
func (r *Runner) Run(ctx context.Context, in Input) error {
	for _, dir := range []string{in.DestDir, in.CacheDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}

	args := []string{
		"--source", in.SourceDir,
		"--destination", in.DestDir,
		"--cacheDir", in.CacheDir,
		"--environment", in.Environment,
	}
	if in.BaseURL != "" {
		args = append(args, "--baseURL", in.BaseURL)
	}

	buildCtx := ctx
	if in.Timeout > 0 {
		var cancel context.CancelFunc
		buildCtx, cancel = context.WithTimeout(ctx, in.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(buildCtx, in.Binary, args...)
	cmd.Dir = in.SourceDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + r.HomeDir,
		"XDG_CACHE_HOME=" + in.CacheDir,
		"HUGO_ENVIRONMENT=" + in.Environment,
	}
	cmd.Env = append(cmd.Env, SecurityPolicy...)
	if r.MemoryLimit != "" {
		cmd.Env = append(cmd.Env, "GOMEMLIMIT="+r.MemoryLimit)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := string(out)
		if len(tail) > outputTailBytes {
			tail = tail[len(tail)-outputTailBytes:]
		}
		if buildCtx.Err() != nil {
			err = fmt.Errorf("%w (%v)", buildCtx.Err(), err)
		}
		return fmt.Errorf("hugo build failed: %w: %s", err, tail)
	}
	return nil
}

// ValidateOutput refuses an empty build so a broken build can never wipe a
// live site. The directory must contain at least one regular file.
func ValidateOutput(dir string) error {
	found := false
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("validate build output %s: %w", dir, err)
	}
	if !found {
		return fmt.Errorf("build output %s contains no files; refusing to publish an empty build", dir)
	}
	return nil
}
