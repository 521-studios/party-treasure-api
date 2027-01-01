package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/store"
)

func testDeps() (*store.Store, *letsroll.Client) {
	return store.New(nil, "test-table"), letsroll.New("http://127.0.0.1:1")
}

// TestRouter_ProtectedRoutesRequireToken: /healthz is public, everything else
// 401s without a bearer token. No token is sent, so the middleware rejects before
// any JWKS use (warm-up is best-effort, so NewVerifier succeeds against an
// unreachable JWKS).
func TestRouter_ProtectedRoutesRequireToken(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	v, err := auth.NewVerifier(ctx, auth.Config{
		Issuer:  "https://issuer.test",
		JWKSURL: "http://127.0.0.1:1/jwks", // unreachable; warm-up is best-effort
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	st, lr := testDeps()
	r := NewRouter(Config{Auth: v, Env: "test", Store: st, LetsRoll: lr, Invited: &fakeInviter{}})

	cases := map[string]struct {
		method, path string
		want         int
	}{
		"health is public":              {http.MethodGet, "/api/party/healthz", http.StatusOK},
		"me requires a token":           {http.MethodGet, "/api/party/me", http.StatusUnauthorized},
		"treasure requires token":       {http.MethodGet, "/api/party/parties/41/treasure", http.StatusUnauthorized},
		"releases requires token":       {http.MethodPost, "/api/party/parties/41/releases", http.StatusUnauthorized},
		"settings read requires token":  {http.MethodGet, "/api/party/parties/41/settings", http.StatusUnauthorized},
		"settings write requires token": {http.MethodPatch, "/api/party/parties/41/settings", http.StatusUnauthorized},
	}
	for name, tc := range cases {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s: %s %s = %d, want %d", name, tc.method, tc.path, rec.Code, tc.want)
		}
	}
}

func TestNewRouter_PanicsWithoutVerifier(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected NewRouter to panic on a nil Auth verifier")
		}
	}()
	NewRouter(Config{Env: "test"})
}

func TestNewRouter_PanicsWithoutStoreOrLetsRoll(t *testing.T) {
	v, err := auth.NewVerifier(context.Background(), auth.Config{
		Issuer:  "https://issuer.test",
		JWKSURL: "http://127.0.0.1:1/jwks",
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	st, lr := testDeps()
	cases := map[string]Config{
		"nil store":    {Auth: v, Env: "test", LetsRoll: lr},
		"nil letsroll": {Auth: v, Env: "test", Store: st},
	}
	for name, cfg := range cases {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected NewRouter to panic", name)
				}
			}()
			NewRouter(cfg)
		}()
	}
}
