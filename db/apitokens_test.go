package db

import (
	"errors"
	"strings"
	"testing"
)

// openAPITokenDB opens the test database and removes every credential the test
// creates, so a shared dev database stays as it was.
func openAPITokenDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		SkipPGUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// createTestAPIToken drops any row left under name by an earlier run, then
// issues the credential and revokes it when the test ends.
func createTestAPIToken(t *testing.T, d *DB, name string, scopes []string) (APIToken, string) {
	t.Helper()
	if _, err := d.Exec(`DELETE FROM api_tokens WHERE name=$1`, name); err != nil {
		t.Fatal(err)
	}
	token, secret, err := d.CreateAPIToken(name, scopes, "ARTEX")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.RevokeAPIToken(token.ID) })
	return token, secret
}

func TestCreateAPITokenStoresOnlyTheHash(t *testing.T) {
	d := openAPITokenDB(t)
	token, secret := createTestAPIToken(t, d, "aegis-dispatcher", []string{ScopeTasksCreate, ScopeTasksRead, ScopeTasksCreate})

	if !strings.HasPrefix(secret, APITokenPrefix) {
		t.Fatalf("token %q does not start with %q", secret, APITokenPrefix)
	}
	// The duplicate scope is folded into one and the order of first mention kept.
	if len(token.Scopes) != 2 || token.Scopes[0] != ScopeTasksCreate || token.Scopes[1] != ScopeTasksRead {
		t.Fatalf("scopes=%v, want [tasks:create tasks:read]", token.Scopes)
	}
	if token.CreatedBy != "ARTEX" {
		t.Fatalf("created_by=%q, want ARTEX", token.CreatedBy)
	}

	var stored string
	if err := d.QueryRow(`SELECT secret_hash FROM api_tokens WHERE id=$1`, token.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == secret || strings.Contains(secret, stored) {
		t.Fatal("the plaintext secret is stored in api_tokens.secret_hash")
	}
	if len(stored) != 64 {
		t.Fatalf("secret_hash=%q, want 64 hex characters of SHA-256", stored)
	}
}

func TestAuthenticateAPIToken(t *testing.T) {
	d := openAPITokenDB(t)
	token, secret := createTestAPIToken(t, d, "aegis-dispatcher-auth", []string{ScopeTasksCreate})

	got, err := d.AuthenticateAPIToken(secret)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if got.ID != token.ID || got.Name != token.Name || !got.HasScope(ScopeTasksCreate) {
		t.Fatalf("authenticated as %+v, want id=%d name=%q with %s", got, token.ID, token.Name, ScopeTasksCreate)
	}
	if got.HasScope(ScopeTasksControl) {
		t.Fatal("a token reports a scope it was not granted")
	}
	// The struct returned by Authenticate is the row as read before the touch, so
	// the liveness write is checked where it lands.
	var lastUsed *string
	if err := d.QueryRow(`SELECT last_used_at::text FROM api_tokens WHERE id=$1`, token.ID).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	if lastUsed == nil {
		t.Fatal("last_used_at was not touched by a successful authentication")
	}

	// Every rejection below is the same error: a caller must not be able to tell
	// an unknown id from a wrong secret from something that was never a token.
	idPart, secretPart, _ := strings.Cut(strings.TrimPrefix(secret, APITokenPrefix), "_")
	bad := map[string]string{
		"wrong secret":  APITokenPrefix + idPart + "_" + secretPart[:len(secretPart)-1],
		"unknown id":    APITokenPrefix + "999999999_abcdef",
		"not a token":   "opaque-garbage",
		"empty":         "",
		"missing parts": APITokenPrefix + "abc",
		"zero id":       APITokenPrefix + "0_abcdef",
	}
	for name, presented := range bad {
		if _, err := d.AuthenticateAPIToken(presented); !errors.Is(err, ErrAPITokenInvalid) {
			t.Errorf("%s: err=%v, want ErrAPITokenInvalid", name, err)
		}
	}
}

func TestRevokeAPIToken(t *testing.T) {
	d := openAPITokenDB(t)
	token, secret := createTestAPIToken(t, d, "aegis-dispatcher-revoke", []string{ScopeTasksRead})

	revoked, err := d.RevokeAPIToken(token.ID)
	if err != nil || !revoked {
		t.Fatalf("revoke: revoked=%v err=%v, want true", revoked, err)
	}
	if _, err := d.AuthenticateAPIToken(secret); !errors.Is(err, ErrAPITokenInvalid) {
		t.Fatalf("a revoked credential still authenticates: %v", err)
	}
	// Revoking again is a no-op, not an error: the state the caller asked for holds.
	if again, err := d.RevokeAPIToken(token.ID); err != nil || again {
		t.Fatalf("second revoke: revoked=%v err=%v, want false and no error", again, err)
	}
	// Unknown ids report "nothing to do" rather than failing.
	if known, err := d.RevokeAPIToken(9_000_000_000_001); err != nil || known {
		t.Fatalf("unknown id revoke: revoked=%v err=%v, want false and no error", known, err)
	}
}

// A rotation keeps the principal label: revoking frees the name, so the old row
// stays as history and the new credential reuses "aegis-dispatcher".
func TestAPITokenNameIsUniqueOnlyWhileActive(t *testing.T) {
	d := openAPITokenDB(t)
	if _, err := d.Exec(`DELETE FROM api_tokens WHERE name=$1`, "aegis-dispatcher-rotate"); err != nil {
		t.Fatal(err)
	}
	first, _, err := d.CreateAPIToken("aegis-dispatcher-rotate", []string{ScopeTasksRead}, "ARTEX")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.CreateAPIToken("aegis-dispatcher-rotate", []string{ScopeTasksRead}, "ARTEX"); !errors.Is(err, ErrAPITokenDuplicate) {
		t.Fatalf("duplicate active name: err=%v, want ErrAPITokenDuplicate", err)
	}
	if _, err := d.RevokeAPIToken(first.ID); err != nil {
		t.Fatal(err)
	}
	second, _, err := d.CreateAPIToken("aegis-dispatcher-rotate", []string{ScopeTasksRead}, "ARTEX")
	if err != nil {
		t.Fatalf("recreating a revoked name: %v", err)
	}
	t.Cleanup(func() { _, _ = d.RevokeAPIToken(second.ID) })

	tokens, err := d.ListAPITokens()
	if err != nil {
		t.Fatal(err)
	}
	var seen int
	for _, tok := range tokens {
		if tok.Name == "aegis-dispatcher-rotate" {
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("list shows %d rows for the rotated name, want both the revoked and the active one", seen)
	}
}

func TestCreateAPITokenValidation(t *testing.T) {
	d := openAPITokenDB(t)
	cases := []struct {
		name   string
		scopes []string
		want   error
	}{
		{"", []string{ScopeTasksRead}, ErrAPITokenName},
		{"   ", []string{ScopeTasksRead}, ErrAPITokenName},
		{strings.Repeat("a", 65), []string{ScopeTasksRead}, ErrAPITokenName},
		{"Aegis", []string{ScopeTasksRead}, ErrAPITokenName}, // upper case is not in the label alphabet
		{"aegis dispatcher", []string{ScopeTasksRead}, ErrAPITokenName},
		{"aegis:dispatcher", []string{ScopeTasksRead}, ErrAPITokenName},
		{"aegis-ok.name_1", nil, ErrAPITokenScopes},
		{"aegis-ok.name_1", []string{}, ErrAPITokenScopes},
		{"aegis-ok.name_1", []string{"tasks:*"}, ErrAPITokenScopes},
		{"aegis-ok.name_1", []string{"admin"}, ErrAPITokenScopes},
	}
	for _, c := range cases {
		if _, _, err := d.CreateAPIToken(c.name, c.scopes, "ARTEX"); !errors.Is(err, c.want) {
			t.Errorf("name=%q scopes=%v: err=%v, want %v", c.name, c.scopes, err, c.want)
		}
	}
}

// Scopes are a closed set: APITokenScopes is the only source of truth, so a
// scope that names no route cannot be granted.
func TestAPITokenScopesAreClosed(t *testing.T) {
	for _, s := range APITokenScopes() {
		normalized, err := NormalizeAPITokenScopes([]string{s})
		if err != nil || len(normalized) != 1 || normalized[0] != s {
			t.Fatalf("scope %q is not granted by its own name: %v err=%v", s, normalized, err)
		}
	}
	if _, err := NormalizeAPITokenScopes([]string{" tasks:read "}); err != nil {
		t.Fatalf("surrounding space should be trimmed: %v", err)
	}
}
