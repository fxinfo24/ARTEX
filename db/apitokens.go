package db

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Scoped machine credentials.
//
// The operator session (an HS256 JWT for the single subject "ARTEX", bound to
// the password version) cannot tell a machine apart from the human: every
// request records the same principal, and rotating the password revokes every
// in-flight machine token at once. An api_tokens row fixes both problems.
//
// A token is a named principal with an explicit scope list. Only the SHA-256 of
// the secret half is stored — unlike a password, the secret is 32 bytes of
// randomness, so a fast hash is appropriate and the plaintext never has to
// exist server-side. Revocation is a timestamp, so the row survives as history
// while the credential stops working. Tokens are independent of the password
// version: changing the operator password must not drop a dispatcher mid-run.
const (
	// APITokenPrefix starts every issued token, so a credential is recognizable
	// (and greppable in logs) without a database lookup.
	APITokenPrefix = "artex_"

	apiTokenSecretBytes = 32
	maxAPITokenNameLen  = 64
)

// APIToken scopes. Each one names an API family, not a single route: a scope
// exists because the dispatcher has a documented call that needs it.
const (
	ScopeTasksCreate  = "tasks:create"  // POST /api/tasks
	ScopeTasksRead    = "tasks:read"    // GET /api/tasks/{id}, /goals, /outcome
	ScopeTasksScope   = "tasks:scope"   // POST /api/tasks/{id}/scope
	ScopeTasksControl = "tasks:control" // POST /api/tasks/{id}/control
	// ScopeTrafficRead is read-only access to recorded exchanges. A verifier has
	// to read back the bytes that prove its task met the goal, and must not be
	// able to delete or replay them — hence a separate, narrow scope rather than
	// folding these routes into tasks:read.
	ScopeTrafficRead = "traffic:read" // GET /api/traffic, /api/traffic/exchange
)

// APITokenScopes lists every scope that can be granted. A credential may hold
// only these; routing refuses anything else before a handler runs.
func APITokenScopes() []string {
	return []string{
		ScopeTasksCreate, ScopeTasksRead, ScopeTasksScope, ScopeTasksControl, ScopeTrafficRead,
	}
}

var (
	// ErrAPITokenInvalid covers every rejection on the authentication path —
	// unknown id, wrong secret, revoked — so a caller cannot probe for which.
	ErrAPITokenInvalid = errors.New("api token is invalid, revoked, or unknown")
	// ErrAPITokenName covers an empty, over-long, or non-portable name.
	ErrAPITokenName = fmt.Errorf("api token name must be 1-%d characters of a-z, 0-9, '.', '_' or '-'", maxAPITokenNameLen)
	// ErrAPITokenScopes covers an empty list or a scope that does not exist.
	ErrAPITokenScopes = errors.New("api token scopes must be a non-empty subset of " + strings.Join(APITokenScopes(), ", "))
	// ErrAPITokenDuplicate is a name held by another active token. Revoking the
	// old row frees the name, so a rotation keeps its audit-trail label.
	ErrAPITokenDuplicate = errors.New("an active api token with that name already exists")
)

// APIToken is one credential as stored. The secret is never part of it.
type APIToken struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// Revoked reports whether the credential has been withdrawn.
func (t APIToken) Revoked() bool { return t.RevokedAt != nil }

// HasScope reports whether the credential may call a route needing scope.
func (t APIToken) HasScope(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// apiTokenCols reads scopes as JSON rather than as a PostgreSQL array: the
// database/sql driver hands a text[] back as its literal string, so an explicit
// JSON decode keeps the wire type and the struct field the same list.
const apiTokenCols = `id, name, array_to_json(scopes)::text, created_by, created_at, last_used_at, revoked_at`

func scanAPIToken(sc interface{ Scan(...any) error }) (APIToken, error) {
	var t APIToken
	var scopesJSON string
	if err := sc.Scan(&t.ID, &t.Name, &scopesJSON, &t.CreatedBy, &t.CreatedAt, &t.LastUsedAt, &t.RevokedAt); err != nil {
		return APIToken{}, err
	}
	if err := json.Unmarshal([]byte(scopesJSON), &t.Scopes); err != nil {
		return APIToken{}, fmt.Errorf("decode scopes of api token %d: %w", t.ID, err)
	}
	return t, nil
}

// NormalizeAPITokenScopes trims, de-duplicates and validates a requested scope
// list. Order is preserved (first mention wins) so listings stay predictable.
func NormalizeAPITokenScopes(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, ErrAPITokenScopes
	}
	known := make(map[string]bool, len(APITokenScopes()))
	for _, s := range APITokenScopes() {
		known[s] = true
	}
	seen := make(map[string]bool, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, raw := range scopes {
		s := strings.TrimSpace(raw)
		if !known[s] {
			return nil, ErrAPITokenScopes
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out, nil
}

// validAPITokenName keeps names to characters that are unambiguous in a log
// line, a JSON field and the "machine:<name>" audit label.
func validAPITokenName(name string) bool {
	if name == "" || len(name) > maxAPITokenNameLen {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// hashAPITokenSecret is the stored form of the secret half. The secret is
// generated randomness, so SHA-256 is enough: there is no dictionary to run.
func hashAPITokenSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// CreateAPIToken issues a credential and returns the plaintext token exactly
// once. createdBy is the operator session that requested it.
func (d *DB) CreateAPIToken(name string, scopes []string, createdBy string) (APIToken, string, error) {
	name = strings.TrimSpace(name)
	if !validAPITokenName(name) {
		return APIToken{}, "", ErrAPITokenName
	}
	normalized, err := NormalizeAPITokenScopes(scopes)
	if err != nil {
		return APIToken{}, "", err
	}
	raw := make([]byte, apiTokenSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return APIToken{}, "", fmt.Errorf("generate api token: %w", err)
	}
	secret := base64.RawURLEncoding.EncodeToString(raw)
	t, err := scanAPIToken(d.QueryRow(`
INSERT INTO api_tokens(name, scopes, secret_hash, created_by)
VALUES ($1, $2, $3, $4)
RETURNING `+apiTokenCols, name, normalized, hashAPITokenSecret(secret), createdBy))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return APIToken{}, "", ErrAPITokenDuplicate
		}
		return APIToken{}, "", err
	}
	// <prefix><id>_<secret>: the id makes lookup one indexed read, and the two
	// halves cannot be confused because the prefix is fixed and the secret is
	// base64url (no underscore).
	return t, fmt.Sprintf("%s%d_%s", APITokenPrefix, t.ID, secret), nil
}

// AuthenticateAPIToken resolves a presented token to its credential, or
// ErrAPITokenInvalid for every failure mode.
func (d *DB) AuthenticateAPIToken(presented string) (APIToken, error) {
	id, secret, ok := splitAPIToken(presented)
	if !ok {
		return APIToken{}, ErrAPITokenInvalid
	}
	var t APIToken
	var storedHash, scopesJSON string
	err := d.QueryRow(`SELECT `+apiTokenCols+`, secret_hash FROM api_tokens
WHERE id=$1 AND revoked_at IS NULL`, id).Scan(
		&t.ID, &t.Name, &scopesJSON, &t.CreatedBy, &t.CreatedAt, &t.LastUsedAt, &t.RevokedAt, &storedHash)
	if err == nil {
		err = json.Unmarshal([]byte(scopesJSON), &t.Scopes)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return APIToken{}, ErrAPITokenInvalid
	}
	if err != nil {
		return APIToken{}, err
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(hashAPITokenSecret(secret))) != 1 {
		return APIToken{}, ErrAPITokenInvalid
	}
	// last_used_at is liveness information for the console, not part of
	// authentication: a failed write must not refuse a valid credential. The
	// one-minute floor keeps a polling dispatcher from writing every request.
	_, _ = d.Exec(`UPDATE api_tokens SET last_used_at=now()
WHERE id=$1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, id)
	return t, nil
}

// splitAPIToken parses "<prefix><id>_<secret>".
func splitAPIToken(presented string) (int64, string, bool) {
	rest, ok := strings.CutPrefix(presented, APITokenPrefix)
	if !ok {
		return 0, "", false
	}
	idPart, secret, ok := strings.Cut(rest, "_")
	if !ok || secret == "" {
		return 0, "", false
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil || id <= 0 {
		return 0, "", false
	}
	return id, secret, true
}

// ListAPITokens returns every credential, active first then newest, including
// revoked rows so the console can show what was withdrawn and when.
func (d *DB) ListAPITokens() ([]APIToken, error) {
	rows, err := d.Query(`SELECT ` + apiTokenCols + ` FROM api_tokens
ORDER BY (revoked_at IS NULL) DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RevokeAPIToken ends a credential. It returns false when the id is unknown or
// already revoked, so a repeated call is not an error.
func (d *DB) RevokeAPIToken(id int64) (bool, error) {
	res, err := d.Exec(`UPDATE api_tokens SET revoked_at=now()
WHERE id=$1 AND revoked_at IS NULL`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
