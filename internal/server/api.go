package server

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/nebari-dev/nebari-catalog-pack/internal/config"
	"github.com/nebari-dev/nebari-catalog-pack/internal/gitops"
	"github.com/nebari-dev/nebari-catalog-pack/internal/installer"
	"github.com/nebari-dev/nebari-catalog-pack/internal/registry"
)

// packDTO is the JSON shape the SPA consumes for a catalog card/row.
type packDTO struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Chart       string   `json:"chart"`
	Description string   `json:"description"`
	Category    string   `json:"category"`
	Maturity    string   `json:"maturity"` // experimental|alpha|beta|ga
	Version     string   `json:"version"`
	Versions    []string `json:"versions"`
	Icon        string   `json:"icon,omitempty"`
	Homepage    string   `json:"homepage,omitempty"`
	Deprecated  bool     `json:"deprecated,omitempty"`
	Installed   bool     `json:"installed"`
	Health      string   `json:"health,omitempty"`
	Sync        string   `json:"sync,omitempty"`
}

// gitopsDTO drives the SPA's GitOps context bar.
type gitopsDTO struct {
	InstallEnabled bool   `json:"installEnabled"`
	DryRun         bool   `json:"dryRun"`
	Repo           string `json:"repo"`
	Branch         string `json:"branch"`
	RootApp        string `json:"rootApp"`
	ArgoCDEnabled  bool   `json:"argocdEnabled"`
	ArgoCDHealth   string `json:"argocdHealth,omitempty"`
	RegistryRef    string `json:"registryRef"`
	InstalledCount int    `json:"installedCount"`
}

type installReq struct {
	Pack    string `json:"pack"`
	Version string `json:"version"`
	DryRun  bool   `json:"dryRun"`
	// Values, when non-empty, replaces the generated Helm values block (the
	// user-edited YAML from the values drawer).
	Values string `json:"values"`
	// Namespace / SyncWave override the destination namespace and sync-wave.
	Namespace string `json:"namespace"`
	SyncWave  string `json:"syncWave"`
}

type installResp struct {
	OK         bool   `json:"ok"`
	DryRun     bool   `json:"dryRun"`
	Pack       string `json:"pack"`
	Version    string `json:"version"`
	Message    string `json:"message"`
	File       string `json:"file,omitempty"`
	CommitHash string `json:"commitHash,omitempty"`
	Manifest   string `json:"manifest,omitempty"`
	Health     string `json:"health,omitempty"`
	Sync       string `json:"sync,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// handleAPIPacks returns the enriched pack list merged with installed-state.
func (s *Server) handleAPIPacks(w http.ResponseWriter, r *http.Request) {
	packs, err := s.packs(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "registry unavailable: " + err.Error()})
		return
	}
	installed := s.installedStatus(r.Context())
	out := make([]packDTO, 0, len(packs))
	for _, p := range packs {
		st, ok := installed[p.Name]
		out = append(out, packDTO{
			ID:          p.Name,
			Name:        p.Title(),
			Chart:       p.Name,
			Description: p.Description,
			Category:    p.Category,
			Maturity:    p.Level,
			Version:     p.Latest,
			Versions:    p.Versions,
			Icon:        p.Icon,
			Homepage:    p.Homepage,
			Deprecated:  p.Deprecated,
			Installed:   ok && st.Exists,
			Health:      st.Health,
			Sync:        st.Sync,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"packs": out})
}

// handleAPIInstall renders (dry-run) or commits an Application for a pack.
// Method, Content-Type, origin and caller are checked by s.mutating.
func (s *Server) handleAPIInstall(w http.ResponseWriter, r *http.Request) {
	var req installReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSON(w, http.StatusRequestEntityTooLarge, installResp{Message: "request body too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, installResp{OK: false, Message: "bad request"})
		return
	}
	packs, err := s.packs(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, installResp{OK: false, Pack: req.Pack, Message: "registry unavailable"})
		return
	}
	// Only packs listed in the catalog can be installed.
	var pack *registry.Pack
	for i := range packs {
		if packs[i].Name == req.Pack {
			pack = &packs[i]
			break
		}
	}
	if pack == nil {
		writeJSON(w, http.StatusNotFound, installResp{OK: false, Pack: req.Pack, Message: "unknown pack"})
		return
	}

	opts := installer.Options{
		DryRun:    req.DryRun,
		Values:    req.Values,
		Namespace: req.Namespace,
		SyncWave:  req.SyncWave,
	}
	if s.cfg.Auth.Mode == config.AuthModeUnset && s.inst.WouldCommit(opts) {
		writeJSON(w, http.StatusForbidden, installResp{
			OK:      false,
			Pack:    req.Pack,
			Message: "installs are disabled until authentication is configured (CATALOG_AUTH_MODE); previews still work",
		})
		return
	}

	res, err := s.inst.Install(r.Context(), *pack, req.Version, opts)
	if err != nil {
		if gitops.IsValidationError(err) {
			writeJSON(w, http.StatusBadRequest, installResp{OK: false, Pack: req.Pack, Message: err.Error()})
			return
		}
		s.log.Error("install", "pack", req.Pack, "err", err)
		writeJSON(w, http.StatusInternalServerError, installResp{OK: false, Pack: req.Pack, Message: err.Error()})
		return
	}
	// Bust the installed-state cache so a real install reflects immediately.
	if !res.DryRun {
		user := ""
		if p := principalFrom(r.Context()); p != nil {
			user = p.Username
		}
		s.log.Info("install committed", "pack", res.Pack, "version", res.Version, "file", res.File, "commit", res.CommitHash, "user", user)
		s.instMu.Lock()
		s.instCache = nil
		s.instMu.Unlock()
	}
	writeJSON(w, http.StatusOK, installResp{
		OK:         true,
		DryRun:     res.DryRun,
		Pack:       res.Pack,
		Version:    res.Version,
		Message:    res.Summary,
		File:       res.File,
		CommitHash: res.CommitHash,
		Manifest:   res.Manifest,
		Health:     res.Health,
		Sync:       res.Sync,
	})
}

// handleAPIValues returns the generated default Helm values for a pack+version,
// used to prefill the values-override editor in the drawer.
func (s *Server) handleAPIValues(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("pack")
	packs, err := s.packs(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "registry unavailable"})
		return
	}
	for i := range packs {
		if packs[i].Name != name {
			continue
		}
		version := r.URL.Query().Get("version")
		// The version must be a published one; it is used in a registry path.
		values, err := s.inst.DefaultValues(packs[i], version)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		// Prefer the chart's full, commented values.yaml from the registry; fall
		// back to the catalog's generated contract block when it isn't published
		// as an OCI chart (or in demo mode).
		source := "generated"
		if !s.cfg.Demo {
			if cv, _ := s.reg.ChartValues(r.Context(), packs[i].Name, version); cv != "" {
				values, source = cv, "chart"
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"values":    values,
			"namespace": s.cfg.Install.Namespace,
			"syncWave":  s.cfg.Install.SyncWave,
			"source":    source,
		})
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown pack"})
}

// handleAPIGitops returns the GitOps/ArgoCD context for the SPA's status bar.
func (s *Server) handleAPIGitops(w http.ResponseWriter, r *http.Request) {
	dto := gitopsDTO{
		InstallEnabled: s.inst.Enabled(),
		DryRun:         s.cfg.DryRun,
		Repo:           s.cfg.GitOps.RepoURL,
		Branch:         s.cfg.GitOps.Branch,
		RootApp:        s.cfg.ArgoCD.RootApp,
		ArgoCDEnabled:  s.argo != nil,
		RegistryRef:    s.cfg.Registry.Namespace + "/" + s.cfg.Registry.ChartPrefix,
	}
	if s.argo != nil {
		if st, err := s.argo.Get(r.Context(), s.cfg.ArgoCD.RootApp); err == nil && st.Exists {
			dto.ArgoCDHealth = st.Health
		}
	}
	dto.InstalledCount = len(s.installedStatus(r.Context()))
	if s.cfg.Demo {
		dto.Repo, dto.Branch, dto.ArgoCDEnabled, dto.ArgoCDHealth = "nebari-dev/gitops", "main", true, "Healthy"
	}
	writeJSON(w, http.StatusOK, dto)
}
