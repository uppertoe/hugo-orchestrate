// Package orchestrator runs the per-site pipeline:
// git sync → hugo build → validate → content check → atomic publish →
// state + retention.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uppertoe/hugo-orchestrate/internal/alert"
	"github.com/uppertoe/hugo-orchestrate/internal/build"
	"github.com/uppertoe/hugo-orchestrate/internal/config"
	"github.com/uppertoe/hugo-orchestrate/internal/contentcheck"
	"github.com/uppertoe/hugo-orchestrate/internal/gitsource"
	"github.com/uppertoe/hugo-orchestrate/internal/hugo"
	"github.com/uppertoe/hugo-orchestrate/internal/publish"
	"github.com/uppertoe/hugo-orchestrate/internal/state"
)

// Orchestrator executes builds; it is the queue.BuildFunc target.
type Orchestrator struct {
	env     *config.Env
	layout  config.Layout
	sites   map[string]*config.Site
	catalog *hugo.Catalog
	git     *gitsource.Client
	runner  *build.Runner
	pub     *publish.Publisher
	states  *state.Store
	log     *slog.Logger
	alert   Alerter

	// contentCheck, when set, replaces the content check (tests set it).
	// Left nil, as New leaves it, the build is checked by
	// contentcheck.CheckOrigins with the site's own origin.
	contentCheck func(dir string) ([]contentcheck.Finding, error)

	buildSeq  atomic.Uint64
	firstOnce map[string]*sync.Once
	firstWG   sync.WaitGroup
}

// New wires an Orchestrator and fail-fast validates that every site's
// requested Hugo version is installed. Sites without a usable webhook are
// surfaced as warnings: they will only ever get the startup build.
func New(env *config.Env, sites []*config.Site, catalog *hugo.Catalog, states *state.Store, log *slog.Logger) (*Orchestrator, error) {
	layout := config.NewLayout(env)
	o := &Orchestrator{
		env:       env,
		layout:    layout,
		sites:     make(map[string]*config.Site, len(sites)),
		catalog:   catalog,
		git:       gitsource.New(env.GitTimeout, layout.HomeDir()),
		runner:    &build.Runner{HomeDir: layout.HomeDir(), MemoryLimit: env.HugoMemoryLimit},
		pub:       publish.New(),
		alert:     &alert.Ntfy{URL: env.AlertURL, Token: env.AlertToken},
		states:    states,
		log:       log,
		firstOnce: make(map[string]*sync.Once, len(sites)),
	}
	for _, s := range sites {
		if _, _, err := catalog.Resolve(s.Build.HugoVersion); err != nil {
			return nil, fmt.Errorf("site %q: %w", s.Slug, err)
		}
		if !s.WebhookEnabled() {
			log.Warn("site has no webhook configured; it will only build at startup", "slug", s.Slug)
		}
		o.sites[s.Slug] = s
		o.firstOnce[s.Slug] = &sync.Once{}
		o.firstWG.Add(1)
	}
	return o, nil
}

// WaitFirstPass blocks until every site has completed (or failed) one build,
// or ctx is done. Used to flip /readyz after the initial sync.
func (o *Orchestrator) WaitFirstPass(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		o.firstWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// BuildSite runs one build attempt for slug. Errors are logged and recorded
// in the site's state file; the queue does not see them.
func (o *Orchestrator) BuildSite(ctx context.Context, slug, reason string) {
	defer o.firstOnce[slug].Do(o.firstWG.Done)

	site := o.sites[slug]
	log := o.log.With("slug", slug, "reason", reason)
	start := time.Now()

	commit, warnings, err := o.runPipeline(ctx, site, log)
	duration := time.Since(start)
	st := state.SiteState{
		Slug:       slug,
		Reason:     reason,
		Commit:     commit,
		DurationMS: duration.Milliseconds(),
		Status:     "success",
		FinishedAt: time.Now().UTC(),
	}
	var refused *refusal
	switch {
	case errors.As(err, &refused):
		st.Status = "refused"
		st.Error = refused.Error()
		st.Findings = refused.findings
		log.Error("build refused by the content check", "reason", st.Error, "findings", len(st.Findings), "commit", commit)
		if aerr := o.alert.Send(ctx, slug, commit, append([]string{st.Error}, st.Findings...)); aerr != nil {
			log.Error("could not send the refusal alert", "error", aerr)
		}
	case err != nil:
		st.Status = "failed"
		st.Error = err.Error()
		log.Error("build failed", "error", err, "duration_ms", st.DurationMS, "commit", commit)
	default:
		st.Findings = warnings
		if len(warnings) > 0 {
			log.Warn("published with content check findings (content_check: warn)", "findings", len(warnings), "commit", commit, "first", warnings[0])
		}
		log.Info("build succeeded", "commit", commit, "duration_ms", st.DurationMS, "status", st.Status)
	}
	if werr := o.states.Write(st); werr != nil {
		log.Error("failed to write state", "error", werr)
	}
}

func (o *Orchestrator) runPipeline(ctx context.Context, site *config.Site, log *slog.Logger) (commit string, warnings []string, err error) {
	version, binary, err := o.catalog.Resolve(site.Build.HugoVersion)
	if err != nil {
		return "", nil, err
	}

	err = o.retry(ctx, log, "git sync", func() error {
		var gerr error
		commit, gerr = o.git.Sync(ctx, site, o.layout.RepoDir(site.Slug))
		return gerr
	})
	if err != nil {
		return commit, nil, err
	}

	buildID := fmt.Sprintf("%s-%04d", time.Now().UTC().Format("20060102-150405"), o.buildSeq.Add(1)%10000)
	buildDir := o.layout.BuildDir(site.Slug, buildID)
	// Retention applies to every outcome, so a site that fails on each push
	// cannot fill the disk with builds that were never published.
	defer func() {
		if perr := publish.PruneBuilds(o.layout.BuildsDir(site.Slug), o.env.BuildRetentionCount, buildID); perr != nil {
			log.Warn("build retention pruning failed", "error", perr)
		}
	}()
	timeout := o.env.BuildTimeout
	if site.Build.Timeout > 0 {
		timeout = time.Duration(site.Build.Timeout)
	}
	log.Info("building", "commit", commit, "hugo_version", version, "build_id", buildID)
	if err := o.runner.Run(ctx, build.Input{
		Binary:      binary,
		SourceDir:   o.layout.RepoDir(site.Slug),
		DestDir:     buildDir,
		CacheDir:    o.layout.CacheDir(site.Slug),
		Environment: site.HugoEnv,
		BaseURL:     site.BaseURL,
		Timeout:     timeout,
	}); err != nil {
		return commit, nil, err
	}
	if err := build.ValidateOutput(buildDir); err != nil {
		return commit, nil, err
	}
	// The content check reads the finished build before anything is
	// published. In enforce mode a finding keeps the last good build live.
	findings, cerr := o.runContentCheck(site, buildDir)
	if cerr != nil {
		// A check that could not finish proves nothing: refused in either mode.
		o.discard(buildDir, log)
		return commit, nil, &refusal{reason: "the content check could not finish: " + cerr.Error(), findings: findingStrings(findings)}
	}
	if len(findings) > 0 {
		if site.Build.ContentCheck == config.ContentCheckWarn {
			warnings = findingStrings(findings)
		} else {
			o.discard(buildDir, log)
			return commit, nil, &refusal{reason: "the content check refused the build; the last good build stays live", findings: findingStrings(findings)}
		}
	}

	err = o.retry(ctx, log, "publish", func() error {
		return o.pub.Publish(buildDir, o.layout.LiveDir(site.PublishDir), buildID)
	})
	if err != nil {
		return commit, nil, err
	}

	return commit, warnings, nil
}

// discard removes a refused build at once, so that a site refused on every
// push cannot fill the disk with builds that will never be published.
func (o *Orchestrator) discard(buildDir string, log *slog.Logger) {
	if err := os.RemoveAll(buildDir); err != nil {
		log.Warn("could not remove the refused build", "dir", buildDir, "error", err)
	}
}

// Alerter reports a refused build. *alert.Ntfy is the real one.
type Alerter interface {
	Send(ctx context.Context, slug, commit string, lines []string) error
}

// refusal is a build that the content check kept from being published.
type refusal struct {
	reason   string
	findings []string
}

func (r *refusal) Error() string { return r.reason }

// runContentCheck runs the check on dir, turning a panic into an error.
// The real check gets the site's origin from base_url, so a theme's
// absolute links to its own scripts pass.
func (o *Orchestrator) runContentCheck(site *config.Site, dir string) (findings []contentcheck.Finding, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the check panicked: %v", r)
		}
	}()
	if o.contentCheck != nil {
		return o.contentCheck(dir)
	}
	var origins []string
	if site.BaseURL != "" {
		origins = append(origins, site.BaseURL)
	}
	return contentcheck.CheckOrigins(dir, origins...)
}

// findingStrings keeps the first 20 findings, as text, for the state file.
func findingStrings(fs []contentcheck.Finding) []string {
	var out []string
	for i, f := range fs {
		if i == 20 {
			out = append(out, fmt.Sprintf("and %d more", len(fs)-20))
			break
		}
		out = append(out, f.String())
	}
	return out
}

// retry runs op up to 1+OperationRetries times with exponential backoff.
func (o *Orchestrator) retry(ctx context.Context, log *slog.Logger, name string, op func() error) error {
	var err error
	backoff := o.env.RetryBackoff
	for attempt := 0; attempt <= o.env.OperationRetries; attempt++ {
		if attempt > 0 {
			log.Warn("retrying", "op", name, "attempt", attempt, "backoff", backoff.String(), "error", err)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return ctx.Err()
			}
			backoff *= 2
		}
		if err = op(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
	}
	return err
}
