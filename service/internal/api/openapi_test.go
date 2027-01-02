package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/go-chi/chi/v5"
)

// internal reports routes that are served but never public API, so never in the
// spec (public-api.md §1). POST /releases is public (the GM
// adding treasure); its encounter-builder SigV4 caller is just undocumented.
func internal(op string) bool {
	return op == "GET /api/party/parties/{gameID}/gm" || // EB's SigV4 GM check
		op == "GET /api/party/games/{gameID}/in-use" || // Let's Roll's server, for its menu
		op == "POST /api/party/access" // our own page's: a script is always told no
}

// specOperations reads "METHOD /path" from openapi.yaml's paths section. A line
// scan, not a YAML parser: paths sit at two spaces, methods at four.
func specOperations(t *testing.T) map[string]bool {
	t.Helper()
	pathRe := regexp.MustCompile(`^  (/\S+):\s*$`)
	opRe := regexp.MustCompile(`^    (get|put|post|delete|patch|head|options):`)
	ops := map[string]bool{}
	path := ""
	for _, line := range strings.Split(string(openAPISpec), "\n") {
		if m := pathRe.FindStringSubmatch(line); m != nil {
			path = m[1]
		} else if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#") {
			path = "" // left the paths section
		} else if m := opRe.FindStringSubmatch(line); m != nil && path != "" {
			ops[strings.ToUpper(m[1])+" "+path] = true
		}
	}
	if len(ops) == 0 {
		t.Fatal("no operations read from openapi.yaml")
	}
	return ops
}

// TestOpenAPICoversEveryRoute is the spec's CI gate: every public route the router
// serves is in openapi.yaml, and the spec documents no route that doesn't exist.
func TestOpenAPICoversEveryRoute(t *testing.T) {
	v, err := auth.NewVerifier(context.Background(), auth.Config{Issuer: "https://issuer.test", JWKSURL: "http://127.0.0.1:1/jwks"})
	if err != nil {
		t.Fatal(err)
	}
	st, lr := testDeps()
	router := NewRouter(Config{Auth: v, Env: "test", Store: st, LetsRoll: lr, Invited: &fakeInviter{}})

	spec := specOperations(t)
	served := map[string]bool{}
	_ = chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		op := method + " " + strings.TrimSuffix(route, "/") // r.Route("/x") + r.Get("/") walks as /x/
		served[op] = true
		if !spec[op] && !internal(op) {
			t.Errorf("%s is served but not in openapi.yaml: document it (or mark it internal if it's server-to-server)", op)
		}
		return nil
	})
	for op := range spec {
		if !served[op] {
			t.Errorf("openapi.yaml documents %s, which the router doesn't serve", op)
		}
		if internal(op) {
			t.Errorf("%s is internal and must not be in the public spec", op)
		}
	}
	// No compat surface in v1 (additive-only would freeze it): the legacy item_ids
	// trade field stays out of the spec.
	// Only LedgerEntry.item_ids (the items a treasure entry added or a sale sold) is real API.
	if n := strings.Count(string(openAPISpec), "item_ids:"); n != 1 {
		t.Errorf("item_ids appears %d times; only LedgerEntry's belongs in the spec (trades use items)", n)
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/party/openapi.yaml", nil))
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "openapi: 3.1") {
		t.Fatalf("GET /api/party/openapi.yaml = %d", rec.Code)
	}
}
