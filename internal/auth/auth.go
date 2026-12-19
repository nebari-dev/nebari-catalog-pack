// Package auth verifies the caller of the catalog's mutating API routes.
//
// On a Nebari platform the catalog sits behind the Envoy gateway, and the
// nebari-operator's SecurityPolicy runs the Keycloak OIDC flow. With
// NebariApp spec.auth.forwardAccessToken set, the gateway forwards the user's
// Keycloak access token to the catalog as "Authorization: Bearer <jwt>". This
// package verifies that token itself (signature against the realm JWKS,
// issuer, authorized party / audience, expiry) and requires membership in a
// configured admin group, so the decision does not rest on the request having
// come through the gateway.
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// GroupsClaim is the access-token claim holding the user's Keycloak groups.
// The nebari-operator configures a group-membership mapper with full paths
// (for example "/admin"), which is the same claim the gateway checks.
const GroupsClaim = "groups"

// Errors returned by Verify. ErrMissingToken, ErrInvalidToken and
// ErrTokenExpired mean "not authenticated"; ErrNotAdmin means "authenticated
// but not allowed".
var (
	ErrMissingToken = errors.New("missing bearer token")
	ErrInvalidToken = errors.New("invalid token")
	ErrTokenExpired = errors.New("token expired")
	ErrNotAdmin     = errors.New("not a member of an admin group")
)

// Config describes how to verify tokens.
type Config struct {
	// Issuer must equal the token's iss claim, e.g.
	// https://keycloak.nebari.example.com/realms/nebari.
	Issuer string
	// JWKSURL is where the realm's signing keys are fetched from, usually the
	// in-cluster Keycloak service, e.g.
	// http://keycloak-keycloakx-http.keycloak.svc.cluster.local:8080/realms/nebari/protocol/openid-connect/certs
	JWKSURL string
	// ClientID is the catalog's OIDC client. A token is accepted when its azp
	// claim equals ClientID, or when ClientID is in its aud claim.
	ClientID string
	// AdminGroups lists the groups allowed to use mutating routes. Entries are
	// matched against the groups claim as full Keycloak group paths; a bare
	// name such as "admin" means the top-level group "/admin".
	AdminGroups []string
}

// Validate reports a missing or unusable setting.
func (c Config) Validate() error {
	var missing []string
	if strings.TrimSpace(c.Issuer) == "" {
		missing = append(missing, "issuer")
	}
	if strings.TrimSpace(c.JWKSURL) == "" {
		missing = append(missing, "JWKS URL")
	}
	if strings.TrimSpace(c.ClientID) == "" {
		missing = append(missing, "client ID")
	}
	if len(NormalizeGroups(c.AdminGroups)) == 0 {
		missing = append(missing, "admin groups")
	}
	if len(missing) > 0 {
		return fmt.Errorf("auth: missing %s", strings.Join(missing, ", "))
	}
	return nil
}

// Principal is the verified caller.
type Principal struct {
	Subject  string
	Username string
	Groups   []string
}

// Verifier checks bearer tokens.
type Verifier struct {
	verifier    *oidc.IDTokenVerifier
	clientID    string
	adminGroups []string
}

// New builds a Verifier that fetches signing keys from cfg.JWKSURL. ctx bounds
// the lifetime of the key set's background fetches, so pass a long-lived
// context. httpClient may be nil to use http.DefaultClient.
func New(ctx context.Context, cfg Config, httpClient *http.Client) (*Verifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if httpClient != nil {
		ctx = oidc.ClientContext(ctx, httpClient)
	}
	return NewWithKeySet(cfg, oidc.NewRemoteKeySet(ctx, cfg.JWKSURL), nil)
}

// NewWithKeySet builds a Verifier from an explicit key set. now may be nil to
// use time.Now; tests use it to pin the clock.
func NewWithKeySet(cfg Config, keySet oidc.KeySet, now func() time.Time) (*Verifier, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	v := oidc.NewVerifier(cfg.Issuer, keySet, &oidc.Config{
		// Keycloak access tokens carry the requesting client in azp and often
		// have aud "account", so the audience is checked below instead.
		SkipClientIDCheck: true,
		// Keycloak signs with RS256 unless the realm is reconfigured.
		SupportedSigningAlgs: []string{oidc.RS256},
		Now:                  now,
	})
	return &Verifier{
		verifier:    v,
		clientID:    cfg.ClientID,
		adminGroups: NormalizeGroups(cfg.AdminGroups),
	}, nil
}

// tokenClaims are the claims read after the signature, issuer and expiry are
// checked.
type tokenClaims struct {
	AuthorizedParty   string   `json:"azp"`
	PreferredUsername string   `json:"preferred_username"`
	Groups            []string `json:"groups"`
}

// Verify checks a raw JWT and returns the caller when it is valid and the
// caller is in an admin group.
func (v *Verifier) Verify(ctx context.Context, raw string) (*Principal, error) {
	if raw == "" {
		return nil, ErrMissingToken
	}
	tok, err := v.verifier.Verify(ctx, raw)
	if err != nil {
		var expired *oidc.TokenExpiredError
		if errors.As(err, &expired) {
			return nil, ErrTokenExpired
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	var c tokenClaims
	if err := tok.Claims(&c); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if c.AuthorizedParty != v.clientID && !slices.Contains(tok.Audience, v.clientID) {
		return nil, fmt.Errorf("%w: token was not issued for client %q", ErrInvalidToken, v.clientID)
	}
	p := &Principal{Subject: tok.Subject, Username: c.PreferredUsername, Groups: c.Groups}
	for _, g := range c.Groups {
		if slices.Contains(v.adminGroups, g) {
			return p, nil
		}
	}
	return p, ErrNotAdmin
}

// VerifyRequest reads the bearer token from r and verifies it.
func (v *Verifier) VerifyRequest(r *http.Request) (*Principal, error) {
	return v.Verify(r.Context(), BearerToken(r))
}

// BearerToken returns the token from an "Authorization: Bearer" header, or ""
// when there is none.
func BearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(h, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(tok)
}

// NormalizeGroups trims entries, drops empty ones and turns a bare name into a
// top-level group path ("admin" -> "/admin"), matching how the nebari-operator
// reads spec.auth.groups.
func NormalizeGroups(groups []string) []string {
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		if !strings.HasPrefix(g, "/") {
			g = "/" + g
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out
}
