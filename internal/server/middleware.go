package server

import (
	"context"
	"errors"
	"mime"
	"net/http"

	"github.com/nebari-dev/nebari-catalog-pack/internal/auth"
	"github.com/nebari-dev/nebari-catalog-pack/internal/config"
)

// maxRequestBody caps the JSON body of mutating routes. A values override is
// a few KiB; 1 MiB leaves plenty of room.
const maxRequestBody = 1 << 20

// Authenticator verifies the caller of a mutating route. *auth.Verifier
// implements it.
type Authenticator interface {
	VerifyRequest(r *http.Request) (*auth.Principal, error)
}

type principalKey struct{}

// principalFrom returns the verified caller stored by requireAdmin, or nil.
func principalFrom(ctx context.Context) *auth.Principal {
	p, _ := ctx.Value(principalKey{}).(*auth.Principal)
	return p
}

// mutating wraps a handler that changes cluster state. In order, it requires
// POST, rejects cross-origin browser requests, requires a JSON body, caps the
// body size and, in oidc mode, requires an admin caller.
func (s *Server) mutating(next http.HandlerFunc) http.Handler {
	var h http.Handler = next
	h = s.requireAdmin(h)
	h = limitBody(h)
	h = requireJSON(h)
	h = s.crossOrigin.Handler(h)
	return requirePost(h)
}

func requirePost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeJSON(w, http.StatusMethodNotAllowed, installResp{Message: "method not allowed"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireJSON rejects bodies not declared as application/json. Besides making
// the contract explicit, a non-simple Content-Type forces browsers to send a
// CORS preflight for cross-origin requests, which the catalog never approves.
func requireJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, installResp{Message: "Content-Type must be application/json"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		next.ServeHTTP(w, r)
	})
}

// requireAdmin verifies the bearer token in oidc mode. In the other modes it
// passes the request through; the install handler refuses commits itself when
// no identity provider is configured.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Auth.Mode != config.AuthModeOIDC {
			next.ServeHTTP(w, r)
			return
		}
		if s.authn == nil {
			// Misconfiguration: fail closed.
			writeJSON(w, http.StatusServiceUnavailable, installResp{Message: "authentication is not available"})
			return
		}
		p, err := s.authn.VerifyRequest(r)
		switch {
		case err == nil:
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)))
		case errors.Is(err, auth.ErrNotAdmin):
			var user, sub string
			if p != nil {
				user, sub = p.Username, p.Subject
			}
			s.log.Warn("install refused: caller is not an admin", "user", user, "sub", sub)
			writeJSON(w, http.StatusForbidden, installResp{Message: "admin group membership required"})
		default:
			s.log.Info("install refused: unauthenticated", "err", err)
			w.Header().Set("WWW-Authenticate", `Bearer`)
			msg := "authentication required"
			if !errors.Is(err, auth.ErrMissingToken) {
				msg = "invalid or expired token"
			}
			writeJSON(w, http.StatusUnauthorized, installResp{Message: msg})
		}
	})
}

// newCrossOriginProtection rejects cross-origin browser requests on unsafe
// methods, using Sec-Fetch-Site and, failing that, Origin compared with Host.
// Requests with neither header (non-browser clients) pass and are left to the
// token check. extra lists additional trusted origins.
func newCrossOriginProtection(extra []string) (*http.CrossOriginProtection, error) {
	c := http.NewCrossOriginProtection()
	for _, o := range extra {
		if err := c.AddTrustedOrigin(o); err != nil {
			return nil, err
		}
	}
	c.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusForbidden, installResp{Message: "cross-origin request refused"})
	}))
	return c, nil
}
