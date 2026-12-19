package config

import (
	"slices"
	"testing"
)

func TestLoadAuth(t *testing.T) {
	oidcEnv := map[string]string{
		"CATALOG_AUTH_MODE":      "oidc",
		"CATALOG_AUTH_ISSUER":    "https://keycloak.example.com/realms/nebari",
		"CATALOG_AUTH_JWKS_URL":  "http://keycloak/realms/nebari/protocol/openid-connect/certs",
		"CATALOG_AUTH_CLIENT_ID": "nebari-system-nebari-catalog-pack",
	}
	tests := []struct {
		name     string
		env      map[string]string
		wantErr  bool
		wantMode AuthMode
	}{
		{name: "default is unset", env: nil, wantMode: AuthModeUnset},
		{name: "none", env: map[string]string{"CATALOG_AUTH_MODE": "none"}, wantMode: AuthModeNone},
		{name: "oidc complete", env: oidcEnv, wantMode: AuthModeOIDC},
		{name: "oidc case-insensitive", env: merge(oidcEnv, map[string]string{"CATALOG_AUTH_MODE": " OIDC "}), wantMode: AuthModeOIDC},
		{name: "oidc without issuer", env: merge(oidcEnv, map[string]string{"CATALOG_AUTH_ISSUER": ""}), wantErr: true},
		{name: "oidc without jwks", env: merge(oidcEnv, map[string]string{"CATALOG_AUTH_JWKS_URL": ""}), wantErr: true},
		{name: "oidc without client", env: merge(oidcEnv, map[string]string{"CATALOG_AUTH_CLIENT_ID": ""}), wantErr: true},
		{name: "oidc with empty groups", env: merge(oidcEnv, map[string]string{"CATALOG_AUTH_ADMIN_GROUPS": " , "}), wantErr: true},
		{name: "unknown mode", env: map[string]string{"CATALOG_AUTH_MODE": "basic"}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"CATALOG_AUTH_MODE", "CATALOG_AUTH_ISSUER", "CATALOG_AUTH_JWKS_URL", "CATALOG_AUTH_CLIENT_ID", "CATALOG_AUTH_ADMIN_GROUPS"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			// An empty CATALOG_AUTH_ADMIN_GROUPS set above would override the
			// default; only keep it when the case sets it.
			if _, ok := tc.env["CATALOG_AUTH_ADMIN_GROUPS"]; !ok {
				t.Setenv("CATALOG_AUTH_ADMIN_GROUPS", "admin")
			}
			c, err := Load()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Load() error = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil && c.Auth.Mode != tc.wantMode {
				t.Fatalf("Auth.Mode = %q, want %q", c.Auth.Mode, tc.wantMode)
			}
		})
	}
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Install.Project != "nebari-apps" {
		t.Errorf("Install.Project = %q, want nebari-apps", c.Install.Project)
	}
	if !slices.Equal(c.Auth.AdminGroups, []string{"admin"}) {
		t.Errorf("Auth.AdminGroups = %v, want [admin]", c.Auth.AdminGroups)
	}
}

func TestListEnv(t *testing.T) {
	t.Setenv("CATALOG_TEST_LIST", " a, ,b ,")
	if got := listEnv("CATALOG_TEST_LIST", ""); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("listEnv = %v", got)
	}
}

func merge(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
