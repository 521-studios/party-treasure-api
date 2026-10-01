package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-lambda-go/events"
	core "github.com/awslabs/aws-lambda-go-api-proxy/core"
)

const (
	cfgRole   = "arn:aws:iam::123456789012:role/encounter-builder-api-production"
	okCaller  = "arn:aws:sts::123456789012:assumed-role/encounter-builder-api-production/abc-session-1700000000"
	plainRole = "arn:aws:iam::123456789012:role/encounter-builder-api-production"
)

func TestIsServiceReleaseCaller(t *testing.T) {
	cases := []struct {
		name   string
		caller string
		config string
		want   bool
	}{
		{"exact assumed-role match", okCaller, cfgRole, true},
		{"plain role ARN caller (defensive)", plainRole, cfgRole, true},
		{"different role name", "arn:aws:sts::123456789012:assumed-role/some-other-role/sess", cfgRole, false},
		{"different account", "arn:aws:sts::999999999999:assumed-role/encounter-builder-api-production/sess", cfgRole, false},
		{"empty config", okCaller, "", false},
		{"empty caller", "", cfgRole, false},
		{"malformed caller (not an arn)", "encounter-builder-api-production", cfgRole, false},
		{"malformed caller (too few segments)", "arn:aws:sts::123456789012:assumed-role", cfgRole, false},
		{"assumed-role without session", "arn:aws:sts::123456789012:assumed-role/encounter-builder-api-production", cfgRole, false},
		{"role-name superstring", "arn:aws:sts::123456789012:assumed-role/encounter-builder-api-production-evil/sess", cfgRole, false},
		{"role-name substring", "arn:aws:sts::123456789012:assumed-role/encounter-builder-api-prod/sess", cfgRole, false},
		{"user ARN, not assumed-role", "arn:aws:iam::123456789012:user/encounter-builder-api-production", cfgRole, false},
		{"empty role name in caller", "arn:aws:sts::123456789012:assumed-role//sess", cfgRole, false},
		{"empty account in caller", "arn:aws:sts:::assumed-role/encounter-builder-api-production/sess", cfgRole, false},
		{"malformed config (no role/ prefix)", okCaller, "arn:aws:iam::123456789012:user/encounter-builder-api-production", false},
		{"malformed config (not an arn)", okCaller, "encounter-builder-api-production", false},
		{"config with empty role name", okCaller, "arn:aws:iam::123456789012:role/", false},
		// A configured role WITH an IAM path keeps the path in the parsed name, but an
		// STS assumed-role caller ARN never carries a path — so it fails CLOSED (no
		// match) rather than loosely matching on the bare name. (terraform uses a
		// pathless role; this pins the documented asymmetry.)
		{"config role has a path, pathless caller → fail-closed", okCaller, "arn:aws:iam::123456789012:role/some/path/encounter-builder-api-production", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsServiceReleaseCaller(c.caller, c.config); got != c.want {
				t.Fatalf("IsServiceReleaseCaller(%q, %q) = %v, want %v", c.caller, c.config, got, c.want)
			}
		})
	}
}

// doWithIAM routes a request whose context carries an APIGW-v2 IAM authorizer
// identity (userARN), as the Function URL's AWS_IAM auth would deliver it.
func doWithIAM(t *testing.T, router http.Handler, method, rawPath, userARN, body string) *httptest.ResponseRecorder {
	t.Helper()
	evt := events.APIGatewayV2HTTPRequest{
		RawPath: rawPath,
		Body:    body,
		RequestContext: events.APIGatewayV2HTTPRequestContext{
			HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: method, Path: rawPath},
			Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
				IAM: &events.APIGatewayV2HTTPRequestContextAuthorizerIAMDescription{UserARN: userARN},
			},
		},
	}
	req, err := (&core.RequestAccessorV2{}).EventToRequestWithContext(context.Background(), evt)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// With a matching service role, a release is authorized WITHOUT a lets-roll GM
// check — the stub is configured to 403 (amGM=false), so success proves bypass.
func TestRelease_ServiceRole_BypassesGMCheck(t *testing.T) {
	h, _ := newHandler(t, false, 0) // lets-roll would report non-GM → 403 if consulted
	h.cfg.ServiceReleaseRoleARN = cfgRole

	rec := doWithIAM(t, partyRoutes(h), http.MethodPost, relPath, okCaller,
		`{"client_ulid":"S1","coins":{"gp":10},"items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("service release = %d, want 201 (GM check must be bypassed); body=%s", rec.Code, rec.Body)
	}
}

// A non-matching IAM caller falls through to requireGM → 403 via the stub.
func TestRelease_NonMatchingServiceRole_FallsThroughToGM(t *testing.T) {
	h, _ := newHandler(t, false, 0)
	h.cfg.ServiceReleaseRoleARN = cfgRole

	wrong := "arn:aws:sts::123456789012:assumed-role/some-other-service/sess"
	rec := doWithIAM(t, partyRoutes(h), http.MethodPost, relPath, wrong,
		`{"client_ulid":"S2","items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-matching role = %d, want 403 (fall through to GM); body=%s", rec.Code, rec.Body)
	}
}

// A matching service role on the config, but a GM lets-roll stub: still 201 via
// the service path (identity, not bearer).
func TestRelease_ServiceRole_WithGMStub(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	h.cfg.ServiceReleaseRoleARN = cfgRole
	rec := doWithIAM(t, partyRoutes(h), http.MethodPost, relPath, okCaller,
		`{"client_ulid":"S3","items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("service release (GM stub) = %d, want 201; body=%s", rec.Code, rec.Body)
	}
}

// Feature-off safety: with ServiceReleaseRoleARN unset, a matching IAM caller is
// ignored and the route behaves exactly like requireGM (403 for a non-GM).
func TestRelease_ServiceRoleUnset_IgnoresIAMCaller(t *testing.T) {
	h, _ := newHandler(t, false, 0) // non-GM
	// ServiceReleaseRoleARN left "" (disabled)
	rec := doWithIAM(t, partyRoutes(h), http.MethodPost, relPath, okCaller,
		`{"client_ulid":"S4","items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("feature-off with IAM caller = %d, want 403 (must behave like requireGM); body=%s", rec.Code, rec.Body)
	}
}

// TestRouter_ServiceReleaseNeedsNoBearer is the regression for the staging 403:
// the SigV4 service-release path must NOT be blocked by the OIDC bearer
// middleware. This drives the REAL NewRouter (not the token-seeding partyRoutes
// harness the other service tests use), with a no-bearer request carrying the
// trusted IAM caller identity — it must reach createRelease (201), not 401 at the
// bearer gate. The lets-roll stub reports non-GM, so a 201 also proves the GM/
// bearer path was never taken.
func TestRouter_ServiceReleaseNeedsNoBearer(t *testing.T) {
	v, err := auth.NewVerifier(context.Background(), auth.Config{
		Issuer:  "https://issuer.test",
		JWKSURL: "http://127.0.0.1:1/jwks", // unreachable; the service path never uses it
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	srv := gmServer(t, false, 0) // non-GM; must be bypassed by the service identity
	t.Cleanup(srv.Close)
	r := NewRouter(Config{
		Auth:                  v,
		Env:                   "test",
		Store:                 store.New(newMem(), "t"),
		LetsRoll:              letsroll.New(srv.URL),
		ServiceReleaseRoleARN: cfgRole,
	})
	rec := doWithIAM(t, r, http.MethodPost, relPath, okCaller,
		`{"client_ulid":"RS1","coins":{"gp":5},"items":[{"ref":{"game_id":"g"},"name":"x","qty":1}]}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("service release through real router = %d, want 201 (bearer MW must not block it); body=%s", rec.Code, rec.Body)
	}
}

// callerUserARN returns "" for a present-but-partial APIGW-v2 context — a nil
// Authorizer (no IAM auth) or an Authorizer without an IAM block (e.g. a JWT
// authorizer) must not panic and must yield no service identity.
func TestCallerUserARN_PartialContext(t *testing.T) {
	mk := func(auth *events.APIGatewayV2HTTPRequestContextAuthorizerDescription) context.Context {
		evt := events.APIGatewayV2HTTPRequest{
			RawPath: "/x",
			RequestContext: events.APIGatewayV2HTTPRequestContext{
				HTTP:       events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "GET", Path: "/x"},
				Authorizer: auth,
			},
		}
		req, err := (&core.RequestAccessorV2{}).EventToRequestWithContext(context.Background(), evt)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		return req.Context()
	}
	if got := callerUserARN(mk(nil)); got != "" { // nil Authorizer
		t.Fatalf("nil-authorizer ctx = %q, want empty", got)
	}
	if got := callerUserARN(mk(&events.APIGatewayV2HTTPRequestContextAuthorizerDescription{})); got != "" { // Authorizer, no IAM
		t.Fatalf("authorizer-without-iam ctx = %q, want empty", got)
	}
}

// Sanity: callerUserARN returns "" on a plain request (no APIGW-v2 context).
func TestCallerUserARN_AbsentContext(t *testing.T) {
	if got := callerUserARN(context.Background()); got != "" {
		t.Fatalf("callerUserARN(bare ctx) = %q, want empty", got)
	}
	// And a request already carrying only a raw token (GM-bearer path) has no IAM.
	ctx := auth.WithRawToken(context.Background(), "bearer")
	if got := callerUserARN(ctx); got != "" {
		t.Fatalf("callerUserARN(bearer ctx) = %q, want empty", got)
	}
}
