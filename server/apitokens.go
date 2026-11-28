package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// Scoped machine credentials on the server side.
//
// Two kinds of caller reach the API:
//
//   - principalHuman — the operator session, subject "ARTEX";
//   - principalMachine — a scoped api_tokens credential, name from the row.
//
// The distinction exists for attribution and for authority. Attribution: a
// dispatch created by a machine records "machine:<name>", so the audit trail
// no longer reads as if the operator did everything. Authority: a machine token
// is routed through a separate mux that lists exactly the routes its scopes
// cover; anything not listed is refused, so a new route does not silently
// become reachable by every credential. A machine token is never a session: it
// cannot approve a human gate (approver reads sessions only) and it survives a
// password change, because 0018_api_tokens records no password version.

type principalKind uint8

const (
	principalHuman principalKind = iota
	principalMachine
)

type principal struct {
	Kind   principalKind
	Name   string   // session subject ("ARTEX") or the token name
	Scopes []string // machine tokens only
}

// Actor is how the principal appears in the audit trail and in tasks.created_by.
func (p principal) Actor() string {
	if p.Kind == principalMachine {
		return "machine:" + p.Name
	}
	return p.Name
}

// HasScope reports whether a machine principal holds scope. A human session is
// not scope-limited — its authority is the console, not a scope list.
func (p principal) HasScope(scope string) bool {
	if p.Kind != principalMachine {
		return true
	}
	for _, s := range p.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

type principalCtxKey struct{}

// withPrincipal records the authenticated caller on the request.
func withPrincipal(ctx context.Context, p principal) context.Context {
	return context.WithValue(ctx, principalCtxKey{}, p)
}

// principalFrom returns the caller requireAuth authenticated, if any.
func principalFrom(ctx context.Context) (principal, bool) {
	p, ok := ctx.Value(principalCtxKey{}).(principal)
	return p, ok
}

// actorFrom is the caller as recorded in the audit trail; "" when the request
// carries no principal (only possible outside the API middleware).
func actorFrom(r *http.Request) string {
	if p, ok := principalFrom(r.Context()); ok {
		return p.Actor()
	}
	return ""
}

// bearerToken returns the Authorization: Bearer token and nothing else. A
// machine credential is accepted from this header only: the cookie and query
// forms exist for the browser session (SSE cannot set a header), and a
// long-lived machine secret has no business riding along on requests the
// browser attaches on its own.
func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	return tok, tok != ""
}

// authenticate identifies the request as either a session or a machine token.
// A non-zero status means the caller is not authenticated; the message is
// deliberately uniform so a caller cannot tell a wrong secret from an unknown
// id from a revoked credential.
func (s *Server) authenticate(r *http.Request) (principal, int, string) {
	tok := extractToken(r)
	if tok == "" {
		return principal{}, http.StatusUnauthorized, "Unauthorized"
	}
	if s.sessionOK(tok) {
		return principal{Kind: principalHuman, Name: jwtSubject(tok, s.jwtKey)}, 0, ""
	}
	if p, ok := s.machinePrincipal(r); ok {
		return p, 0, ""
	}
	return principal{}, http.StatusUnauthorized, "token is invalid or expired"
}

// machinePrincipal resolves a scoped credential. A store failure is logged and
// treated as a failure to authenticate: an outage must not widen authority.
func (s *Server) machinePrincipal(r *http.Request) (principal, bool) {
	tok, ok := bearerToken(r)
	if !ok || !strings.HasPrefix(tok, db.APITokenPrefix) {
		return principal{}, false
	}
	if s.m == nil || s.m.pg == nil {
		return principal{}, false
	}
	t, err := s.m.pg.AuthenticateAPIToken(tok)
	if err != nil {
		if !errors.Is(err, db.ErrAPITokenInvalid) {
			log.Printf("[auth] machine credential lookup failed: %v", err)
		}
		return principal{}, false
	}
	return principal{Kind: principalMachine, Name: t.Name, Scopes: t.Scopes}, true
}

// apiRouter sends a machine caller through the scope-limited mux and everyone
// else through the console mux. Deny by default: a machine request with no
// matching route in machineMux is refused, never forwarded to the full API.
func (s *Server) apiRouter(console http.Handler, machine *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := principalFrom(r.Context())
		if !ok || p.Kind != principalMachine {
			console.ServeHTTP(w, r)
			return
		}
		// Ask the machine mux whether it knows this route, then serve through it:
		// ServeMux.Handler reports the pattern without recording the path
		// wildcards ({id}), and only ServeHTTP sets them for r.PathValue.
		if _, pattern := machine.Handler(r); pattern != "" {
			machine.ServeHTTP(w, r)
			return
		}
		writeErr(w, http.StatusForbidden, "this credential has no scope for "+r.Method+" "+r.URL.Path)
	})
}

// machineScoped refuses a route whose scope the credential does not hold.
// Routes reach here only through machineMux, so the caller is always a machine.
func (s *Server) machineScoped(scope string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := principalFrom(r.Context())
		if !p.HasScope(scope) {
			writeErr(w, http.StatusForbidden, "this credential is missing the "+scope+" scope")
			return
		}
		h(w, r)
	}
}

// machineMux is the complete surface a scoped credential may reach. Every entry
// is a call the Aegis dispatcher documents making; adding a route here is
// granting it to every token holding that scope, so keep the list literal.
func (s *Server) machineMux() *http.ServeMux {
	mux := http.NewServeMux()
	for _, route := range []struct {
		pattern string
		scope   string
		h       http.HandlerFunc
	}{
		{"POST /api/tasks", db.ScopeTasksCreate, s.createTask},
		{"GET /api/tasks/{id}", db.ScopeTasksRead, s.getTask},
		{"GET /api/tasks/{id}/goals", db.ScopeTasksRead, s.listGoals},
		{"GET /api/tasks/{id}/outcome", db.ScopeTasksRead, s.taskOutcome},
		{"POST /api/tasks/{id}/scope", db.ScopeTasksScope, s.taskScopeAdd},
		{"POST /api/tasks/{id}/control", db.ScopeTasksControl, s.control},
		// Read-only evidence: the recorded exchanges a verifier hashes. The delete,
		// replay and stream routes in the same store stay closed.
		{"GET /api/traffic", db.ScopeTrafficRead, s.getTraffic},
		{"GET /api/traffic/exchange", db.ScopeTrafficRead, s.getTrafficExchange},
	} {
		mux.HandleFunc(route.pattern, s.machineScoped(route.scope, route.h))
	}
	return mux
}

// --- credential administration (operator session only) ---
//
// These three handlers are registered on the console mux and deliberately not
// on machineMux: a credential must never be able to mint or revoke another.

// GET /api/api-tokens — every credential, active first. Never includes a secret.
func (s *Server) listAPITokens(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	tokens, err := pg.ListAPITokens()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "list api tokens: "+err.Error())
		return
	}
	if tokens == nil {
		tokens = []db.APIToken{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens, "scopes": db.APITokenScopes()})
}

// POST /api/api-tokens {name, scopes} — issues a credential. The plaintext
// token is in this response only; it is not stored and cannot be read again.
func (s *Server) createAPIToken(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
	}
	if err := decode(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "Invalid request format")
		return
	}
	token, secret, err := pg.CreateAPIToken(req.Name, req.Scopes, actorFrom(r))
	switch {
	case errors.Is(err, db.ErrAPITokenName), errors.Is(err, db.ErrAPITokenScopes):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, db.ErrAPITokenDuplicate):
		writeErr(w, http.StatusConflict, err.Error())
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "create api token: "+err.Error())
	default:
		log.Printf("[auth] api token %q created by %s, scopes %s", token.Name, actorFrom(r), strings.Join(token.Scopes, ","))
		writeJSON(w, http.StatusCreated, map[string]any{"token": token, "secret": secret})
	}
}

// DELETE /api/api-tokens/{id} — revokes a credential. A repeated call answers
// 404 because the id is no longer an *active* credential; the revocation itself
// already holds, and the revoked row stays in the list as history.
func (s *Server) revokeAPIToken(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := pathInt(r, "id")
	if !ok || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid api token id")
		return
	}
	revoked, err := pg.RevokeAPIToken(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "revoke api token: "+err.Error())
		return
	}
	if !revoked {
		writeErr(w, http.StatusNotFound, "active api token not found")
		return
	}
	log.Printf("[auth] api token %d revoked by %s", id, actorFrom(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
