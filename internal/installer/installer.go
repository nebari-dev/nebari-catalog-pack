// Package installer orchestrates installing a pack: resolve the chart source,
// render an ArgoCD Application, commit it to the GitOps repo, then nudge ArgoCD
// and wait for the child Application to become healthy.
package installer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nebari-dev/nebari-catalog-pack/internal/argocd"
	"github.com/nebari-dev/nebari-catalog-pack/internal/config"
	"github.com/nebari-dev/nebari-catalog-pack/internal/gitops"
	"github.com/nebari-dev/nebari-catalog-pack/internal/registry"
)

// Result captures the outcome of an install attempt.
type Result struct {
	Pack       string
	Version    string
	Source     string // oci | git
	DryRun     bool
	Manifest   string
	File       string
	CommitHash string
	Pushed     bool
	NoChange   bool
	Health     string
	Sync       string
	Summary    string
}

// Installer ties together manifest generation, git, and ArgoCD.
type Installer struct {
	cfg     *config.Config
	builder gitops.Builder
	writer  *gitops.Writer // nil when GitOps not configured
	argo    *argocd.Client // nil when ArgoCD disabled/unreachable

	WaitTimeout  time.Duration
	WaitInterval time.Duration
}

// New builds an Installer. writer may be nil (read-only) and argo may be nil
// (no in-cluster nudge).
func New(cfg *config.Config, writer *gitops.Writer, argo *argocd.Client) *Installer {
	return &Installer{
		cfg:    cfg,
		writer: writer,
		argo:   argo,
		builder: gitops.Builder{
			Project:   cfg.Install.Project,
			Namespace: cfg.Install.Namespace,
			SyncWave:  cfg.Install.SyncWave,
			ManagedBy: cfg.Install.ManagedBy,
			PartOf:    cfg.Install.PartOf,
			Domain:    cfg.Install.Domain,
		},
		WaitTimeout:  3 * time.Minute,
		WaitInterval: 5 * time.Second,
	}
}

// Enabled reports whether installs can be committed.
func (i *Installer) Enabled() bool { return i.writer != nil }

// InstalledStatus returns the status of every ArgoCD Application, keyed by name
// (which equals the pack name). Best-effort: returns nil when ArgoCD is not
// configured/reachable or the list fails, so callers degrade gracefully.
func (i *Installer) InstalledStatus(ctx context.Context) map[string]argocd.Status {
	if i.argo == nil {
		return nil
	}
	m, err := i.argo.List(ctx)
	if err != nil {
		return nil
	}
	return m
}

// ResolveVersion returns the version to install: the requested one when it is
// a published version of the pack, the latest when none is requested. Any
// other value is a *gitops.ValidationError.
func ResolveVersion(p registry.Pack, requested string) (string, error) {
	if requested == "" {
		return p.Latest, nil
	}
	if slices.Contains(p.Versions, requested) {
		return requested, nil
	}
	return "", &gitops.ValidationError{Field: "version", Value: requested, Reason: "not a published version of " + p.Name}
}

// buildRequest resolves a pack + version into an InstallRequest.
func (i *Installer) buildRequest(p registry.Pack, requested string) (gitops.InstallRequest, error) {
	version, err := ResolveVersion(p, requested)
	if err != nil {
		return gitops.InstallRequest{}, err
	}
	req := gitops.InstallRequest{
		PackName:    p.Name,
		AppName:     appNameFor(p.Name),
		Version:     version,
		DisplayName: p.DisplayName,
		Description: p.Description,
		Icon:        p.Icon,
		Category:    p.Category,
	}

	useOCI := i.cfg.Install.PreferOCI && version != ""
	if useOCI {
		req.Source = gitops.SourceOCI
		req.OCIRepoURL = strings.TrimPrefix(i.cfg.Registry.OCIPullBase, "oci://")
		req.Chart = p.Name
	} else {
		req.Source = gitops.SourceGit
		req.GitRepoURL = fmt.Sprintf(i.cfg.Install.GitTemplate, p.Name)
		req.GitPath = "."
		req.GitRevision = orDefault(version, "main")
	}
	return req, nil
}

// DefaultValues returns the generated Helm values block for a pack+version,
// used to prefill the values-override editor. An unknown version is a
// *gitops.ValidationError.
func (i *Installer) DefaultValues(p registry.Pack, version string) (string, error) {
	req, err := i.buildRequest(p, version)
	if err != nil {
		return "", err
	}
	return i.builder.DefaultValues(req), nil
}

// Options are per-request install overrides from the values drawer. They are
// validated when the manifest is built: Namespace must be a DNS-1123 label,
// SyncWave an integer and Values a YAML mapping.
type Options struct {
	// DryRun forces a preview (render only, nothing committed) even when a
	// writer is configured; OR-ed with the global config dry-run.
	DryRun bool
	// Values, when non-empty, replaces the generated Helm values block verbatim.
	Values string
	// Namespace / SyncWave override the generated destination namespace and
	// sync-wave annotation when non-empty.
	Namespace string
	SyncWave  string
}

// WouldCommit reports whether an install with opts would write to the GitOps
// repo, as opposed to only rendering a preview.
func (i *Installer) WouldCommit(opts Options) bool {
	return !opts.DryRun && !i.cfg.DryRun && i.writer != nil
}

// Install resolves, renders, and (unless dry-run) commits + nudges. Invalid
// input is returned as a *gitops.ValidationError before anything is written.
func (i *Installer) Install(ctx context.Context, p registry.Pack, version string, opts Options) (*Result, error) {
	req, err := i.buildRequest(p, version)
	if err != nil {
		return nil, err
	}
	req.ValuesOverride = opts.Values
	req.NamespaceOverride = opts.Namespace
	req.SyncWaveOverride = opts.SyncWave
	manifest, err := i.builder.Render(req)
	if err != nil {
		return nil, fmt.Errorf("render manifest: %w", err)
	}

	res := &Result{
		Pack:     p.Name,
		Version:  req.Version,
		Source:   string(req.Source),
		Manifest: manifest,
	}

	if !i.WouldCommit(opts) {
		res.DryRun = true
		if i.writer == nil {
			res.Summary = "GitOps repo not configured — preview only."
		} else {
			res.Summary = "Dry-run: manifest rendered, nothing committed."
		}
		return res, nil
	}

	filename := i.builder.ApplicationFilename(req)
	msg := fmt.Sprintf("Install %s (%s) via nebari-catalog-pack", p.Name, req.Version)
	commit, err := i.writer.Commit(ctx, filename, manifest, msg)
	if err != nil {
		return nil, fmt.Errorf("commit to gitops repo: %w", err)
	}
	res.File = commit.File
	res.CommitHash = commit.CommitHash
	res.Pushed = commit.Pushed
	res.NoChange = commit.NoChange

	if commit.NoChange {
		res.Summary = "Already present in the GitOps repo — no change."
	} else {
		res.Summary = fmt.Sprintf("Committed %s.", commit.File)
	}

	// Nudge ArgoCD and observe status, best-effort.
	if i.argo != nil {
		if err := i.argo.Refresh(ctx); err == nil {
			appName := appNameFor(p.Name)
			if st, werr := i.argo.WaitReady(ctx, appName, i.WaitTimeout, i.WaitInterval); werr == nil {
				res.Health, res.Sync = st.Health, st.Sync
				res.Summary += " Application is Healthy."
			} else {
				st2, _ := i.argo.Get(ctx, appName)
				res.Health, res.Sync = st2.Health, st2.Sync
				res.Summary += " Syncing (check ArgoCD for progress)."
			}
		}
	}
	return res, nil
}

// appNameFor derives the ArgoCD Application name from a chart name. The chart
// name is used verbatim so the apps/<name>.yaml file and Application name match.
func appNameFor(chart string) string { return chart }

func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}
