package auth_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nebari-dev/nebari-catalog-pack/internal/auth"
	"github.com/nebari-dev/nebari-catalog-pack/internal/auth/authtest"
)

const (
	testIssuer   = "https://keycloak.nebari.example.com/realms/nebari"
	testClientID = "nebari-system-nebari-catalog-pack"
)

func TestVerify(t *testing.T) {
	iss := authtest.NewIssuer(t)
	now := time.Now()
	v, err := auth.New(context.Background(), auth.Config{
		Issuer:      testIssuer,
		JWKSURL:     iss.JWKSURL,
		ClientID:    testClientID,
		AdminGroups: []string{"admin"}, // bare name, normalized to /admin
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}

	valid := func(groups ...string) map[string]any {
		return authtest.Claims(testIssuer, testClientID, now, groups...)
	}
	with := func(c map[string]any, k string, val any) map[string]any {
		c[k] = val
		return c
	}
	without := func(c map[string]any, k string) map[string]any {
		delete(c, k)
		return c
	}
	unsigned := func(c map[string]any) string {
		// alg "none": header.payload. with an empty signature.
		parts := strings.Split(iss.Sign(t, c), ".")
		hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
		return hdr + "." + parts[1] + "."
	}

	tests := []struct {
		name    string
		token   string
		wantErr error
	}{
		{name: "missing", token: "", wantErr: auth.ErrMissingToken},
		{name: "garbage", token: "not-a-jwt", wantErr: auth.ErrInvalidToken},
		{name: "signed by another key", token: authtest.SignWith(t, otherKey, valid("/admin")), wantErr: auth.ErrInvalidToken},
		{name: "alg none", token: unsigned(valid("/admin")), wantErr: auth.ErrInvalidToken},
		{name: "wrong issuer", token: iss.Sign(t, with(valid("/admin"), "iss", "https://other.example.com/realms/nebari")), wantErr: auth.ErrInvalidToken},
		{name: "expired", token: iss.Sign(t, with(valid("/admin"), "exp", now.Add(-time.Minute).Unix())), wantErr: auth.ErrTokenExpired},
		{name: "no exp", token: iss.Sign(t, without(valid("/admin"), "exp")), wantErr: auth.ErrTokenExpired},
		{name: "issued for another client", token: iss.Sign(t, with(valid("/admin"), "azp", "nebari-system-other-app")), wantErr: auth.ErrInvalidToken},
		{name: "audience names the client", token: iss.Sign(t, with(with(valid("/admin"), "azp", "other"), "aud", []string{"account", testClientID})), wantErr: nil},
		{name: "non-admin", token: iss.Sign(t, valid("/users", "/analysts")), wantErr: auth.ErrNotAdmin},
		{name: "no groups claim", token: iss.Sign(t, without(valid(), "groups")), wantErr: auth.ErrNotAdmin},
		{name: "subgroup named admin is not /admin", token: iss.Sign(t, valid("/team/admin")), wantErr: auth.ErrNotAdmin},
		{name: "bare group name in token is not a path", token: iss.Sign(t, valid("admin")), wantErr: auth.ErrNotAdmin},
		{name: "admin", token: iss.Sign(t, valid("/users", "/admin")), wantErr: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := v.Verify(context.Background(), tc.token)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Verify: unexpected error %v", err)
				}
				if p == nil || p.Username != "alice" {
					t.Fatalf("Verify: principal = %+v", p)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Verify: error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestBearerToken(t *testing.T) {
	tests := []struct {
		header string
		want   string
	}{
		{"", ""},
		{"Bearer abc", "abc"},
		{"bearer abc", "abc"},
		{"Basic abc", ""},
		{"Bearer", ""},
	}
	for _, tc := range tests {
		r := httptest.NewRequest("POST", "/", nil)
		if tc.header != "" {
			r.Header.Set("Authorization", tc.header)
		}
		if got := auth.BearerToken(r); got != tc.want {
			t.Errorf("BearerToken(%q) = %q, want %q", tc.header, got, tc.want)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	full := auth.Config{Issuer: testIssuer, JWKSURL: "http://jwks", ClientID: testClientID, AdminGroups: []string{"/admin"}}
	tests := []struct {
		name    string
		mutate  func(*auth.Config)
		wantErr bool
	}{
		{"complete", func(*auth.Config) {}, false},
		{"no issuer", func(c *auth.Config) { c.Issuer = "" }, true},
		{"no jwks", func(c *auth.Config) { c.JWKSURL = " " }, true},
		{"no client", func(c *auth.Config) { c.ClientID = "" }, true},
		{"no groups", func(c *auth.Config) { c.AdminGroups = []string{" ", ""} }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := full
			tc.mutate(&c)
			if err := c.Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestNormalizeGroups(t *testing.T) {
	got := auth.NormalizeGroups([]string{"admin", " /admin ", "", "/team/ops"})
	want := []string{"/admin", "/team/ops"}
	if len(got) != len(want) {
		t.Fatalf("NormalizeGroups = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("NormalizeGroups = %v, want %v", got, want)
		}
	}
}
