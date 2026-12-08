package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fxinfo24/ARTEX/db"
)

// /api/auth/* is exempt from requireAuth, so the password-change handler is the only
// place that can enforce the cookie same-origin rule. Without it, any page on the
// internet could POST a password change with the operator's cookie.
func TestChangePasswordRefusesCrossOriginCookie(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		db.SkipPGUnavailable(t, err)
	}
	defer m.Close()

	stamp := time.Now().UnixNano()
	s := &Server{
		m:              m,
		jwtKey:         []byte("0123456789abcdef0123456789abcdef"),
		loginLimit:     newLoginLimiter(time.Now),
		pwdLimit:       newLoginLimiter(time.Now),
		authHashKey:    fmt.Sprintf("test.password_hash.%d", stamp),
		authVersionKey: fmt.Sprintf("test.password_version.%d", stamp),
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM settings WHERE key=$1 OR key=$2`, s.authHashKey, s.authVersionKey)
	})

	s.setupToken = "setup-ok"
	w := httptest.NewRecorder()
	s.authInit(w, httptest.NewRequest("POST", "/api/auth/init",
		strings.NewReader(`{"password":"correct-horse-1","setup_token":"setup-ok"}`)))
	if w.Code != 200 {
		t.Fatalf("init status=%d body=%s", w.Code, w.Body.String())
	}
	var issued struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &issued); err != nil || issued.Token == "" {
		t.Fatalf("init token: %v body=%s", err, w.Body.String())
	}

	// A bearer token is not a browser session: an API client is unaffected by the
	// cookie rule and must still be able to rotate the password.
	bearer := httptest.NewRequest("POST", "/api/auth/change-password",
		strings.NewReader(`{"old_password":"correct-horse-1","new_password":"correct-horse-2"}`))
	bearer.Header.Set("Authorization", "Bearer "+issued.Token)
	w = httptest.NewRecorder()
	s.authChangePassword(w, bearer)
	if w.Code != 200 {
		t.Fatalf("bearer change status=%d body=%s", w.Code, w.Body.String())
	}
	var rotated struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rotated); err != nil || rotated.Token == "" {
		t.Fatalf("rotation token: %v body=%s", err, w.Body.String())
	}

	// Cookie session with no Origin and no Sec-Fetch-Site is not same-origin.
	noOrigin := httptest.NewRequest("POST", "/api/auth/change-password",
		strings.NewReader(`{"old_password":"correct-horse-2","new_password":"correct-horse-3"}`))
	noOrigin.AddCookie(&http.Cookie{Name: "artex_token", Value: rotated.Token})
	w = httptest.NewRecorder()
	s.authChangePassword(w, noOrigin)
	if w.Code != 403 {
		t.Fatalf("cookie change without origin: status=%d, want 403 (body=%s)", w.Code, w.Body.String())
	}

	// A foreign origin is refused even though the cookie is valid.
	foreign := httptest.NewRequest("POST", "/api/auth/change-password",
		strings.NewReader(`{"old_password":"correct-horse-2","new_password":"correct-horse-3"}`))
	foreign.AddCookie(&http.Cookie{Name: "artex_token", Value: rotated.Token})
	foreign.Header.Set("Origin", "http://evil.example")
	w = httptest.NewRecorder()
	s.authChangePassword(w, foreign)
	if w.Code != 403 {
		t.Fatalf("cross-origin change: status=%d, want 403 (body=%s)", w.Code, w.Body.String())
	}

	// The console's own page still works: Sec-Fetch-Site is what a browser sends.
	same := httptest.NewRequest("POST", "/api/auth/change-password",
		strings.NewReader(`{"old_password":"correct-horse-2","new_password":"correct-horse-3"}`))
	same.AddCookie(&http.Cookie{Name: "artex_token", Value: rotated.Token})
	same.Header.Set("Sec-Fetch-Site", "same-origin")
	w = httptest.NewRecorder()
	s.authChangePassword(w, same)
	if w.Code != 200 {
		t.Fatalf("same-origin change: status=%d, want 200 (body=%s)", w.Code, w.Body.String())
	}
}
