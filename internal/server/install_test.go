package server

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nebari-dev/nebari-catalog-pack/internal/auth"
	"github.com/nebari-dev/nebari-catalog-pack/internal/auth/authtest"
	"github.com/nebari-dev/nebari-catalog-pack/internal/config"
	"github.com/nebari-dev/nebari-catalog-pack/internal/gitops"
	"github.com/nebari-dev/nebari-catalog-pack/internal/installer"
)

const (
	testIssuer   = "https://keycloak.nebari.example.com/realms/nebari"
	testClientID = "nebari-system-nebari-catalog-pack"
	testHost     = "catalog.nebari.example.com"
)

// testConfig is a demo-mode config (offline fixture packs) with the given auth
// mode.
func testConfig(mode config.AuthMode) *config.Config {
	return &config.Config{
		Demo: true,
		ArgoCD: config.ArgoCDConfig{
			Namespace: "argocd",
			RootApp:   "nebari-root",
		},
		Install: config.InstallConfig{
			Project:   "nebari-apps",
			Namespace: "nebari-system",
			SyncWave:  "7",
			ManagedBy: "nebari-catalog-pack",
			PartOf:    "nebari-packs",
			Domain:    "nebari.example.com",
			PreferOCI: true,
		},
		Registry: config.RegistryConfig{OCIPullBase: "oci://quay.io/nebari/charts"},
		Auth: config.AuthConfig{
			Mode:        mode,
			Issuer:      testIssuer,
			ClientID:    testClientID,
			AdminGroups: []string{"admin"},
		},
	}
}

// newTestServer builds a server. withWriter attaches a GitOps writer so
// non-dry-run installs would commit; the tests that use it never get that far.
func newTestServer(t *testing.T, cfg *config.Config, authn Authenticator, withWriter bool) http.Handler {
	t.Helper()
	var w *gitops.Writer
	if withWriter {
		w = gitops.NewWriter(gitops.RepoConfig{URL: "file:///nonexistent-catalog-test-repo"})
	}
	inst := installer.New(cfg, w, nil)
	srv, err := New(cfg, nil, nil, inst, nil, authn, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler()
}

type reqOpts struct {
	method      string
	contentType string
	token       string
	origin      string
	fetchSite   string
	body        string
}

func doInstall(h http.Handler, o reqOpts) (*httptest.ResponseRecorder, installResp) {
	method := o.method
	if method == "" {
		method = http.MethodPost
	}
	r := httptest.NewRequest(method, "http://"+testHost+"/api/install", strings.NewReader(o.body))
	r.Host = testHost
	if o.contentType != "" {
		r.Header.Set("Content-Type", o.contentType)
	}
	if o.token != "" {
		r.Header.Set("Authorization", "Bearer "+o.token)
	}
	if o.origin != "" {
		r.Header.Set("Origin", o.origin)
	}
	if o.fetchSite != "" {
		r.Header.Set("Sec-Fetch-Site", o.fetchSite)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var resp installResp
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return w, resp
}

const previewBody = `{"pack":"nebari-lgtm-pack","version":"0.1.3","dryRun":true}`

func TestInstallAuth(t *testing.T) {
	iss := authtest.NewIssuer(t)
	cfg := testConfig(config.AuthModeOIDC)
	cfg.Auth.JWKSURL = iss.JWKSURL
	v, err := auth.New(t.Context(), auth.Config{
		Issuer: testIssuer, JWKSURL: iss.JWKSURL, ClientID: testClientID, AdminGroups: cfg.Auth.AdminGroups,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newTestServer(t, cfg, v, false)

	now := time.Now()
	admin := authtest.Claims(testIssuer, testClientID, now, "/admin")
	expired := authtest.Claims(testIssuer, testClientID, now.Add(-2*time.Hour), "/admin")
	user := authtest.Claims(testIssuer, testClientID, now, "/users")
	otherClient := authtest.Claims(testIssuer, "nebari-system-other", now, "/admin")

	tests := []struct {
		name       string
		token      string
		wantStatus int
	}{
		{"missing token", "", http.StatusUnauthorized},
		{"malformed token", "abc.def.ghi", http.StatusUnauthorized},
		{"expired token", iss.Sign(t, expired), http.StatusUnauthorized},
		{"token for another client", iss.Sign(t, otherClient), http.StatusUnauthorized},
		{"non-admin", iss.Sign(t, user), http.StatusForbidden},
		{"admin", iss.Sign(t, admin), http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, resp := doInstall(h, reqOpts{contentType: "application/json", token: tc.token, body: previewBody})
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantStatus == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
				t.Error("401 without WWW-Authenticate")
			}
			if tc.wantStatus != http.StatusOK && resp.Manifest != "" {
				t.Errorf("manifest returned to a refused caller")
			}
			if tc.wantStatus == http.StatusOK && (!resp.OK || resp.Manifest == "") {
				t.Errorf("admin preview did not render: %+v", resp)
			}
		})
	}
}

func TestInstallRequestChecks(t *testing.T) {
	cfg := testConfig(config.AuthModeNone)
	cfg.Auth.AllowedOrigins = []string{"https://trusted.example.com"}
	h := newTestServer(t, cfg, nil, false)

	tests := []struct {
		name       string
		opts       reqOpts
		wantStatus int
	}{
		{"GET not allowed", reqOpts{method: http.MethodGet, contentType: "application/json", body: previewBody}, http.StatusMethodNotAllowed},
		{"no content type", reqOpts{body: previewBody}, http.StatusUnsupportedMediaType},
		{"text/plain", reqOpts{contentType: "text/plain", body: previewBody}, http.StatusUnsupportedMediaType},
		{"form", reqOpts{contentType: "application/x-www-form-urlencoded", body: previewBody}, http.StatusUnsupportedMediaType},
		{"json with charset", reqOpts{contentType: "application/json; charset=utf-8", body: previewBody}, http.StatusOK},
		{"cross-site fetch", reqOpts{contentType: "application/json", fetchSite: "cross-site", body: previewBody}, http.StatusForbidden},
		{"same-site sibling host", reqOpts{contentType: "application/json", fetchSite: "same-site", origin: "https://jupyter.nebari.example.com", body: previewBody}, http.StatusForbidden},
		{"foreign Origin without fetch metadata", reqOpts{contentType: "application/json", origin: "https://other.example.com", body: previewBody}, http.StatusForbidden},
		{"same-origin fetch", reqOpts{contentType: "application/json", fetchSite: "same-origin", origin: "https://" + testHost, body: previewBody}, http.StatusOK},
		{"matching Origin without fetch metadata", reqOpts{contentType: "application/json", origin: "https://" + testHost, body: previewBody}, http.StatusOK},
		{"trusted origin", reqOpts{contentType: "application/json", fetchSite: "cross-site", origin: "https://trusted.example.com", body: previewBody}, http.StatusOK},
		{"non-browser client", reqOpts{contentType: "application/json", body: previewBody}, http.StatusOK},
		{"body too large", reqOpts{contentType: "application/json", body: `{"pack":"` + strings.Repeat("a", maxRequestBody) + `"}`}, http.StatusRequestEntityTooLarge},
		{"not JSON", reqOpts{contentType: "application/json", body: "pack=x"}, http.StatusBadRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := doInstall(h, tc.opts)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantStatus, w.Body.String())
			}
		})
	}
}

func TestInstallValidation(t *testing.T) {
	h := newTestServer(t, testConfig(config.AuthModeNone), nil, false)
	body := func(fields map[string]any) string {
		m := map[string]any{"pack": "nebari-lgtm-pack", "version": "0.1.3", "dryRun": true}
		for k, v := range fields {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		return string(b)
	}

	tests := []struct {
		name       string
		body       string
		wantStatus int
		wantInMsg  string
	}{
		{"valid", body(nil), http.StatusOK, ""},
		{"valid overrides", body(map[string]any{"namespace": "monitoring", "syncWave": "-1", "values": "replicas: 2\n"}), http.StatusOK, ""},
		{"latest when version empty", body(map[string]any{"version": ""}), http.StatusOK, ""},
		{"unknown pack", body(map[string]any{"pack": "not-in-catalog"}), http.StatusNotFound, "unknown pack"},
		{"unknown version", body(map[string]any{"version": "9.9.9"}), http.StatusBadRequest, "version"},
		{"version with a second document", body(map[string]any{"version": "0.1.3\n---\nkind: Secret"}), http.StatusBadRequest, "version"},
		{"namespace with a second document", body(map[string]any{"namespace": "nebari-system\n---\napiVersion: v1\nkind: Secret"}), http.StatusBadRequest, "namespace"},
		{"namespace not DNS-1123", body(map[string]any{"namespace": "Kube_System"}), http.StatusBadRequest, "namespace"},
		{"syncWave not an integer", body(map[string]any{"syncWave": "7\"\n  project: foundational"}), http.StatusBadRequest, "syncWave"},
		{"values not a mapping", body(map[string]any{"values": "- 1\n- 2\n"}), http.StatusBadRequest, "values"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, resp := doInstall(h, reqOpts{contentType: "application/json", body: tc.body})
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantStatus, w.Body.String())
			}
			if tc.wantStatus != http.StatusOK {
				if resp.OK || resp.Manifest != "" {
					t.Fatalf("invalid request produced a manifest: %+v", resp)
				}
				if !strings.Contains(resp.Message, tc.wantInMsg) {
					t.Fatalf("message %q does not mention %q", resp.Message, tc.wantInMsg)
				}
			}
		})
	}
}

func TestInstallWithoutAuthConfigured(t *testing.T) {
	h := newTestServer(t, testConfig(config.AuthModeUnset), nil, true)
	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{"preview allowed", previewBody, http.StatusOK},
		{"commit refused", `{"pack":"nebari-lgtm-pack","version":"0.1.3","dryRun":false}`, http.StatusForbidden},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := doInstall(h, reqOpts{contentType: "application/json", body: tc.body})
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tc.wantStatus, w.Body.String())
			}
		})
	}
}

func TestNewRequiresAuthenticatorInOIDCMode(t *testing.T) {
	cfg := testConfig(config.AuthModeOIDC)
	_, err := New(cfg, nil, nil, installer.New(cfg, nil, nil), nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil {
		t.Fatal("expected an error without an authenticator")
	}
}

func TestValuesRejectsUnknownVersion(t *testing.T) {
	h := newTestServer(t, testConfig(config.AuthModeNone), nil, false)
	tests := []struct {
		version    string
		wantStatus int
	}{
		{"", http.StatusOK},
		{"0.1.2", http.StatusOK},
		{"../../../v2/_catalog", http.StatusBadRequest},
		{"9.9.9", http.StatusBadRequest},
	}
	for _, tc := range tests {
		r := httptest.NewRequest(http.MethodGet, "/api/values?pack=nebari-lgtm-pack&version="+tc.version, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.wantStatus {
			t.Errorf("version %q: status = %d, want %d (%s)", tc.version, w.Code, tc.wantStatus, w.Body.String())
		}
	}
}
