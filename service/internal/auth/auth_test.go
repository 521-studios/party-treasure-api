package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// testProvider stands up a fake OIDC provider: a discovery endpoint and a JWKS
// endpoint serving the public half of a freshly generated RSA key, plus a
// signer for minting tokens against it.
type testProvider struct {
	server   *httptest.Server
	issuer   string
	signKey  jwk.Key // private, kid set
	audience string

	down        atomic.Bool   // discovery 503s while set
	stall       chan struct{} // if non-nil, discovery blocks until closed
	discoveries atomic.Int32  // discovery requests served
	refuseKeys  atomic.Int32  // this many key requests get a 429

	padDiscovery, padJWKS bool // pad that body past maxBody (set before first fetch)
}

// overCap is a JSON string field long enough to push a body past maxBody.
var overCap = `"pad":"` + strings.Repeat("x", maxBody) + `",`

func newTestProvider(t *testing.T) *testProvider {
	t.Helper()
	raw, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	priv, err := jwk.FromRaw(raw)
	if err != nil {
		t.Fatalf("jwk from raw: %v", err)
	}
	_ = priv.Set(jwk.KeyIDKey, "test-key-1")
	_ = priv.Set(jwk.AlgorithmKey, jwa.RS256)
	pub, err := priv.PublicKey()
	if err != nil {
		t.Fatalf("public key: %v", err)
	}
	pubSet := jwk.NewSet()
	_ = pubSet.AddKey(pub)

	tp := &testProvider{signKey: priv, audience: "party-treasure-web"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		tp.discoveries.Add(1)
		if tp.stall != nil {
			select {
			case <-tp.stall:
			case <-r.Context().Done():
				return
			}
		}
		if tp.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		body, _ := json.Marshal(map[string]string{
			"issuer":   tp.issuer,
			"jwks_uri": tp.issuer + "/oauth/discovery/keys",
		})
		_, _ = w.Write(padJSON(body, tp.padDiscovery))
	})
	mux.HandleFunc("/oauth/discovery/keys", func(w http.ResponseWriter, r *http.Request) {
		if tp.refuseKeys.Add(-1) >= 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		body, _ := json.Marshal(pubSet)
		_, _ = w.Write(padJSON(body, tp.padJWKS))
	})
	tp.server = httptest.NewServer(mux)
	tp.issuer = tp.server.URL
	return tp
}

// padJSON prepends the overCap field to a JSON object when pad is set; the
// padded body is still valid JSON, so only the size cap can reject it.
func padJSON(obj []byte, pad bool) []byte {
	if !pad {
		return obj
	}
	return append([]byte("{"+overCap), obj[1:]...)
}

func (tp *testProvider) close() { tp.server.Close() }

// mint builds and signs a token, applying any per-test overrides.
func (tp *testProvider) mint(t *testing.T, build func(b *jwt.Builder) *jwt.Builder) string {
	t.Helper()
	b := jwt.NewBuilder().
		Issuer(tp.issuer).
		Subject("42").
		Audience([]string{tp.audience}).
		IssuedAt(time.Now()).
		Expiration(time.Now().Add(15 * time.Minute))
	if build != nil {
		b = build(b)
	}
	tok, err := b.Build()
	if err != nil {
		t.Fatalf("build token: %v", err)
	}
	signed, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return string(signed)
}

func (tp *testProvider) verifier(t *testing.T) *Verifier {
	t.Helper()
	v, err := NewVerifier(context.Background(), Config{
		Issuer:   tp.issuer,
		Audience: tp.audience,
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	return v
}

func TestVerify_ValidTokenYieldsSubject(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t) // discovers JWKS from the fake issuer, no JWKSURL override

	tok, err := v.Verify(context.Background(), tp.mint(t, nil))
	if err != nil {
		t.Fatalf("expected valid token, got error: %v", err)
	}
	if tok.Subject() != "42" {
		t.Fatalf("subject = %q, want 42", tok.Subject())
	}
}

func TestVerify_RejectsBadCases(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	// A token signed by a DIFFERENT key must fail signature verification.
	other := newTestProvider(t)
	defer other.close()
	foreign := other.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Issuer(tp.issuer) })

	cases := map[string]string{
		"wrong signature": foreign,
		"wrong audience":  tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Audience([]string{"some-other-app"}) }),
		"wrong issuer":    tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Issuer("https://evil.example.com") }),
		"ID token":        tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Claim("azp", tp.audience) }),
		"expired":         tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Expiration(time.Now().Add(-1 * time.Hour)) }),
	}
	for name, raw := range cases {
		if _, err := v.Verify(context.Background(), raw); err == nil {
			t.Errorf("%s: expected rejection, got nil error", name)
		}
	}
}

func TestMiddleware_401WithoutValidToken(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(Subject(r.Context())))
	}))

	// No token -> 401.
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: status = %d, want 401", rec.Code)
	}

	// Valid token -> 200 and the subject reaches the handler.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+tp.mint(t, nil))
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token: status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "42" {
		t.Fatalf("handler saw subject %q, want 42", rec.Body.String())
	}
}

// TestMiddleware_PropagatesRawToken proves the verified bearer reaches the
// handler via RawToken — the forwarding path the campaign GM-check depends on.
func TestMiddleware_PropagatesRawToken(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(RawToken(r.Context())))
	}))

	raw := tp.mint(t, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	protected.ServeHTTP(rec, req)
	if rec.Body.String() != raw {
		t.Fatalf("handler saw raw token %q, want the verified bearer", rec.Body.String())
	}
}

// TestMiddleware_AcceptsForwardedBearerHeader proves the X-Access-Token
// fallback: behind CloudFront OAC the bearer arrives here (Authorization is
// consumed by SigV4), and the middleware must still authenticate.
func TestMiddleware_AcceptsForwardedBearerHeader(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(Subject(r.Context())))
	}))

	// No Authorization header — token only in X-Access-Token (raw JWT).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Access-Token", tp.mint(t, nil))
	protected.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("forwarded bearer: status = %d, want 200", rec.Code)
	}
	if rec.Body.String() != "42" {
		t.Fatalf("handler saw subject %q, want 42", rec.Body.String())
	}
}

// TestMiddleware_RejectsInvalidToken guards the fail-open path: a present but
// invalid token must 401 AND must not reach the handler. (Without this, a
// regression that dropped the Verify-error early-return would go uncaught.)
func TestMiddleware_RejectsInvalidToken(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	reached := false
	protected := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
	}))

	tokens := map[string]string{
		"garbage":        "not-a-jwt",
		"expired":        tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Expiration(time.Now().Add(-time.Hour)) }),
		"wrong audience": tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Audience([]string{"evil"}) }),
	}
	for name, token := range tokens {
		reached = false
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		protected.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", name, rec.Code)
		}
		if reached {
			t.Errorf("%s: handler was reached despite an invalid token (fail-open!)", name)
		}
	}
}

// TestVerify_RejectsAlgNone covers the classic alg=none JWT bypass vector.
func TestVerify_RejectsAlgNone(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload, _ := json.Marshal(map[string]any{
		"sub": "42", "iss": tp.issuer, "aud": tp.audience, "exp": time.Now().Add(time.Hour).Unix(),
	})
	none := header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
	if _, err := v.Verify(context.Background(), none); err == nil {
		t.Fatal("alg=none token was accepted")
	}
}

// TestVerify_RejectsUnknownKid: a token whose kid isn't in the JWKS is rejected
// (key not found), distinct from the same-kid wrong-signature case.
func TestVerify_RejectsUnknownKid(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)

	raw, _ := rsa.GenerateKey(rand.Reader, 2048)
	k, _ := jwk.FromRaw(raw)
	_ = k.Set(jwk.KeyIDKey, "unknown-kid")
	_ = k.Set(jwk.AlgorithmKey, jwa.RS256)
	tok, _ := jwt.NewBuilder().Issuer(tp.issuer).Subject("42").
		Audience([]string{tp.audience}).Expiration(time.Now().Add(time.Hour)).Build()
	signed, _ := jwt.Sign(tok, jwt.WithKey(jwa.RS256, k))
	if _, err := v.Verify(context.Background(), string(signed)); err == nil {
		t.Fatal("token with an unknown kid was accepted")
	}
}

// TestVerify_RejectsMissingAudience: when an audience is required, a token with
// no aud claim at all must be rejected (absence, not just mismatch).
func TestVerify_RejectsMissingAudience(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t) // audience = party-treasure-web

	tok, _ := jwt.NewBuilder().Issuer(tp.issuer).Subject("42").
		Expiration(time.Now().Add(time.Hour)).Build() // no Audience()
	signed, _ := jwt.Sign(tok, jwt.WithKey(jwa.RS256, tp.signKey))
	if _, err := v.Verify(context.Background(), string(signed)); err == nil {
		t.Fatal("token with no audience claim was accepted despite a required audience")
	}
}

func TestNewVerifier_NonFatalWhenDiscoveryUnreachable(t *testing.T) {
	v, err := NewVerifier(context.Background(), Config{Issuer: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("NewVerifier must tolerate an unreachable provider at startup: %v", err)
	}
	if _, err := v.Verify(context.Background(), "x.y.z"); err == nil {
		t.Fatal("Verify should error while the provider is unreachable")
	}
}

func TestNewVerifier_RecoversAfterStartupDiscoveryDown(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)

	tp.down.Store(false)
	got, err := v.Verify(context.Background(), tp.mint(t, nil))
	if err != nil {
		t.Fatalf("Verify after provider recovery: %v", err)
	}
	if got.Subject() != "42" {
		t.Fatalf("subject = %q, want 42", got.Subject())
	}
}

// jwje: one refused key fetch at startup used to 401 every request after it.
func TestMiddleware_KeyFetchRefused(t *testing.T) {
	for _, c := range []struct {
		name   string
		refuse int32
		want   int
		body   string
	}{
		{"at startup and once more", 2, http.StatusOK, ""},
		{"every time", 1000, http.StatusServiceUnavailable, "temporarily_unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tp := newTestProvider(t)
			defer tp.close()
			tp.refuseKeys.Store(c.refuse)
			h := tp.verifier(t).Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("X-Access-Token", tp.mint(t, nil))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("got %d %s, want %d %q", rec.Code, rec.Body, c.want, c.body)
			}
			// Once it has keys it keeps them.
			tp.refuseKeys.Store(1000)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Fatalf("second request: got %d, want %d", rec.Code, c.want)
			}
		})
	}
}

// A provider that accepts the connection and never answers. The caller's ctx has
// no deadline here, as in the cache's background refresh, so only the client's
// own timeout can end the fetch.
func TestHungProvider_FetchTimesOut(t *testing.T) {
	t.Parallel()
	srv := hungProvider(t, 0)
	v, err := NewVerifier(context.Background(), Config{Issuer: srv.URL, JWKSURL: srv.URL + "/keys"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := v.cache.Refresh(context.Background(), srv.URL+"/keys")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("got keys from a hung provider")
		}
	case <-time.After(2 * fetchTimeout):
		t.Fatal("the key fetch has no timeout")
	}
}

// fk0w: discovery and the key fetch share one startup limit, as Lambda gives the
// whole init 10 s. A hung provider still isn't a startup error.
func TestNewVerifier_HungProviderDoesNotHoldStartup(t *testing.T) {
	t.Parallel()
	for name, discovery := range map[string]time.Duration{
		"discovery hangs":           0,
		"slow discovery, keys hang": startupTimeout * 3 / 4,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := hungProvider(t, discovery)
			start := time.Now()
			if _, err := NewVerifier(context.Background(), Config{Issuer: srv.URL}); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(start); d > startupTimeout+500*time.Millisecond {
				t.Errorf("startup took %v, want at most %v", d, startupTimeout)
			}
		})
	}
}

// hungProvider never answers, except for discovery after the given delay (0 = never).
func hungProvider(t *testing.T, discovery time.Duration) *httptest.Server {
	stall := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if discovery > 0 && strings.HasSuffix(r.URL.Path, "/openid-configuration") {
			time.Sleep(discovery)
			_ = json.NewEncoder(w).Encode(map[string]string{"jwks_uri": "http://" + r.Host + "/keys"})
			return
		}
		<-stall
	}))
	t.Cleanup(func() { close(stall); srv.Close() })
	return srv
}

func TestVerify_ConcurrentFirstUseDiscoversOnce(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)
	tp.discoveries.Store(0)
	tp.down.Store(false)

	tok := tp.mint(t, nil)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.Verify(context.Background(), tok)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
	}
	if n := tp.discoveries.Load(); n != 1 {
		t.Fatalf("discovery ran %d times, want 1", n)
	}
}

// A request queued behind a hung discovery must give up on its own deadline,
// not wait out the holder's fetch.
func TestVerify_WaiterHonoursOwnContext(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.down.Store(true)
	v := tp.verifier(t)
	tp.discoveries.Store(0)
	tp.stall = make(chan struct{})
	defer close(tp.stall)

	go func() { _, _ = v.Verify(context.Background(), "x.y.z") }() // holds the slot
	for tp.discoveries.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := v.Verify(ctx, "x.y.z"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Verify err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("waiter took %v; it should give up on its own 50ms ctx", d)
	}
}

func TestNewVerifier_JWKSURLSkipsDiscovery(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v, err := NewVerifier(context.Background(), Config{
		Issuer:   tp.issuer,
		Audience: tp.audience,
		JWKSURL:  tp.issuer + "/oauth/discovery/keys",
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	if _, err := v.Verify(context.Background(), tp.mint(t, nil)); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if n := tp.discoveries.Load(); n != 0 {
		t.Fatalf("discovery ran %d times with JWKSURL set, want 0", n)
	}
}

func TestVerify_RejectsOversizedDiscovery(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.padDiscovery = true
	v := tp.verifier(t)
	if _, err := v.Verify(context.Background(), tp.mint(t, nil)); err == nil {
		t.Fatal("Verify must fail closed when the discovery body exceeds maxBody")
	}
}

func TestVerify_RejectsOversizedJWKS(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.padJWKS = true
	v := tp.verifier(t)
	if _, err := v.Verify(context.Background(), tp.mint(t, nil)); err == nil {
		t.Fatal("Verify must fail closed when the JWKS body exceeds maxBody")
	}
}

type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func TestVerify_CallerClientKeepsTransportAndCap(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	tp.padDiscovery = true
	ct := &countingTransport{}
	v, err := NewVerifier(context.Background(), Config{
		Issuer:     tp.issuer,
		Audience:   tp.audience,
		HTTPClient: &http.Client{Transport: ct},
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	if _, err := v.Verify(context.Background(), tp.mint(t, nil)); err == nil {
		t.Fatal("Verify must fail closed on an oversized discovery body with a caller client")
	}
	if ct.n.Load() == 0 {
		t.Fatal("caller's transport was bypassed")
	}
}

// TestLiveProvider_JWKSLoads proves the seam against the REAL lets-roll OIDC
// provider: discovery + JWKS actually fetch and parse. Opt-in (needs network)
// via OIDC_ISSUER, so CI stays hermetic; run locally with e.g.
//
//	OIDC_ISSUER=https://lets-roll.staging.521studios.com go test ./internal/auth -run Live
func TestLiveProvider_JWKSLoads(t *testing.T) {
	issuer := os.Getenv("OIDC_ISSUER")
	if issuer == "" {
		t.Skip("set OIDC_ISSUER to run the live-provider check")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := NewVerifier(ctx, Config{Issuer: issuer, Audience: ""}); err != nil {
		t.Fatalf("live provider %s: %v", issuer, err)
	}
}

// TestMiddleware_APITokenScopes (8l2c.6): the -api audience is accepted beside the
// SPA's; an API token needs pt.read for GET/HEAD and pt.write for anything else
// (write implies read); SPA tokens are never scope-checked; other audiences 401.
func TestMiddleware_APITokenScopes(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	const apiAud = "party-treasure-test-api"
	v, err := NewVerifier(context.Background(), Config{Issuer: tp.issuer, Audience: tp.audience, APIAudience: apiAud})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	ok := v.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	tok := func(aud, scope string) string {
		return tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			b = b.Audience([]string{aud})
			if scope != "" {
				b = b.Claim("scope", scope)
			}
			return b
		})
	}
	for _, c := range []struct {
		name, method, tok string
		want              int
	}{
		{"spa token, no scope, write", http.MethodPost, tok(tp.audience, ""), 200},
		{"api read, GET", http.MethodGet, tok(apiAud, ScopeRead), 200},
		{"api read, HEAD", http.MethodHead, tok(apiAud, ScopeRead), 200},
		{"api read, POST", http.MethodPost, tok(apiAud, ScopeRead), 403},
		{"api read, PATCH", http.MethodPatch, tok(apiAud, ScopeRead), 403},
		{"api write, POST", http.MethodPost, tok(apiAud, ScopeWrite), 200},
		{"api write implies read", http.MethodGet, tok(apiAud, ScopeWrite), 200},
		{"api both", http.MethodPatch, tok(apiAud, ScopeRead+" "+ScopeWrite), 200},
		{"api no scope, GET", http.MethodGet, tok(apiAud, ""), 403},
		{"api other app's scope", http.MethodGet, tok(apiAud, "eb.read eb.write"), 403},
		{"api scope substring", http.MethodGet, tok(apiAud, "pt.readx"), 403},
		{"other app's -api aud", http.MethodGet, tok("encounter-builder-test-api", "pt.read"), 401},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(c.method, "/", nil)
		req.Header.Set("X-Access-Token", c.tok)
		ok.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: status = %d, want %d (%s)", c.name, rec.Code, c.want, rec.Body.String())
		}
		// public-api.md §2 (zf78): the body carries the RFC 6750 code; the header may be renamed in transit.
		var body map[string]string
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		switch c.want {
		case 403:
			want := ScopeWrite
			if c.method == http.MethodGet {
				want = ScopeRead
			}
			if body["error"] != "insufficient_scope" || body["scope"] != want || body["error_description"] != "this API token needs the "+want+" scope" {
				t.Errorf("%s: body = %v", c.name, body)
			}
		case 401:
			if body["error"] != "invalid_token" || body["error_description"] == "" || body["scope"] != "" {
				t.Errorf("%s: body = %v", c.name, body)
			}
		}
		if c.want != 200 && rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%s: no WWW-Authenticate", c.name)
		}
	}
}

// TestVerify_NoSPAAudienceStillRefusesOtherAppsTokens (8l2c.6 review): with
// OIDC_AUDIENCE unset (prod today), another app's -api/-svc token must not pass
// as an unscoped SPA token; our own -api token and a plain token still do.
func TestVerify_NoSPAAudienceStillRefusesOtherAppsTokens(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v, err := NewVerifier(context.Background(), Config{Issuer: tp.issuer, APIAudience: "party-treasure-test-api"})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	for aud, wantOK := range map[string]bool{
		"party-treasure-web":         true,
		"party-treasure-test-api":    true,
		"encounter-builder-test-api": false,
		"encounter-builder-test-svc": false,
	} {
		raw := tp.mint(t, func(b *jwt.Builder) *jwt.Builder { return b.Audience([]string{aud}) })
		if _, err := v.Verify(context.Background(), raw); (err == nil) != wantOK {
			t.Errorf("aud %s: err = %v, want ok=%v", aud, err, wantOK)
		}
	}
}

func TestActor(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	v := tp.verifier(t)
	for name, c := range map[string]struct {
		act  any
		want string
	}{"impersonated": {map[string]any{"sub": "7"}, "7"}, "own": {nil, ""}, "junk": {"7", ""}} {
		raw := tp.mint(t, func(b *jwt.Builder) *jwt.Builder {
			if c.act != nil {
				b = b.Claim("act", c.act)
			}
			return b
		})
		tok, err := v.Verify(context.Background(), raw)
		if err != nil {
			t.Fatalf("%s: verify: %v", name, err)
		}
		if got := Actor(tok); got != c.want {
			t.Errorf("%s: Actor = %q, want %q", name, got, c.want)
		}
	}
}

// What the page and the handlers need to know of a token while the app is closed.
func TestMiddleware_Access(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	const apiAud = "party-treasure-test-api"
	v, err := NewVerifier(context.Background(), Config{Issuer: tp.issuer, Audience: tp.audience, APIAudience: apiAud})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		build    func(b *jwt.Builder) *jwt.Builder
		has, own bool
	}{
		{"no claim", nil, false, true},
		{"listed", func(b *jwt.Builder) *jwt.Builder { return b.Claim("apps", []string{"lets-roll", "party-treasure"}) }, true, true},
		{"only a feature", func(b *jwt.Builder) *jwt.Builder { return b.Claim("apps", []string{"party-treasure/trades"}) }, false, true},
		{"not a list", func(b *jwt.Builder) *jwt.Builder { return b.Claim("apps", "party-treasure") }, false, true},
		{"odd entries", func(b *jwt.Builder) *jwt.Builder { return b.Claim("apps", []any{1, "party-treasure"}) }, true, true},
		{"acting as someone", func(b *jwt.Builder) *jwt.Builder { return b.Claim("act", map[string]string{"sub": "9"}) }, false, false},
		{"a malformed act", func(b *jwt.Builder) *jwt.Builder { return b.Claim("act", "9") }, false, false},
		{"a personal token", func(b *jwt.Builder) *jwt.Builder {
			return b.Audience([]string{apiAud}).Claim("scope", ScopeRead).Claim("apps", []string{"party-treasure"})
		}, true, false},
	} {
		var a Access
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Access-Token", tp.mint(t, c.build))
		rec := httptest.NewRecorder()
		v.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { a = AccessFrom(r.Context()) })).ServeHTTP(rec, req)
		if rec.Code != 200 || a.Has("party-treasure") != c.has || a.OwnPage != c.own {
			t.Errorf("%s: %d %+v, want has %v own %v", c.name, rec.Code, a, c.has, c.own)
		}
	}
	if a := AccessFrom(context.Background()); a.Has("party-treasure") || a.OwnPage {
		t.Errorf("no token: %+v", a)
	}
}

func TestServiceMiddleware(t *testing.T) {
	tp := newTestProvider(t)
	defer tp.close()
	const aud, scope = "party-treasure-test-svc", "pt:game-use"
	h := tp.verifier(t).ServiceMiddleware(aud, scope)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if Subject(r.Context()) != "" {
			t.Error("a client was taken for a user")
		}
	}))
	good := func(b *jwt.Builder) *jwt.Builder {
		return b.Subject("lets-roll-test").Audience([]string{aud}).Claim("scope", "x "+scope).Expiration(time.Now().Add(5 * time.Minute))
	}
	for _, c := range []struct {
		name  string
		build func(b *jwt.Builder) *jwt.Builder
		want  int
	}{
		{"good", good, 200},
		{"another audience", func(b *jwt.Builder) *jwt.Builder { return good(b).Audience([]string{"party-treasure-prod-svc"}) }, 401},
		{"two audiences", func(b *jwt.Builder) *jwt.Builder { return good(b).Audience([]string{aud, tp.audience}) }, 401},
		{"no audience", func(b *jwt.Builder) *jwt.Builder { return good(b).Audience(nil) }, 401},
		{"the page's token", nil, 401},
		{"a personal token", func(b *jwt.Builder) *jwt.Builder { return good(b).Audience([]string{"party-treasure-test-api"}) }, 401},
		{"another scope", func(b *jwt.Builder) *jwt.Builder { return good(b).Claim("scope", scope+"x") }, 401},
		{"no scope", func(b *jwt.Builder) *jwt.Builder { return good(b).Claim("scope", "") }, 401},
		{"an ID token", func(b *jwt.Builder) *jwt.Builder { return good(b).Claim("azp", "x") }, 401},
		{"acting", func(b *jwt.Builder) *jwt.Builder { return good(b).Claim("act", map[string]string{"sub": "9"}) }, 401},
		{"expired", func(b *jwt.Builder) *jwt.Builder { return good(b).Expiration(time.Now().Add(-time.Minute)) }, 401},
		{"long-lived", func(b *jwt.Builder) *jwt.Builder { return good(b).Expiration(time.Now().Add(time.Hour)) }, 401},
		{"another issuer", func(b *jwt.Builder) *jwt.Builder { return good(b).Issuer("https://evil.test") }, 401},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(ServiceTokenHeader, tp.mint(t, c.build))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, rec.Code, c.want)
		}
	}
	// It rides in its own header only, and must be there. A token with no exp is refused.
	noExp := jwt.New()
	for k, val := range map[string]any{"iss": tp.issuer, "aud": aud, "scope": scope, "sub": "lets-roll-test"} {
		_ = noExp.Set(k, val)
	}
	signed, err := jwt.Sign(noExp, jwt.WithKey(jwa.RS256, tp.signKey))
	if err != nil {
		t.Fatal(err)
	}
	for name, hdr := range map[string][2]string{
		"none": {"X-Other", "x"}, "in the user's header": {"X-Access-Token", tp.mint(t, good)},
		"not a token": {ServiceTokenHeader, "x"}, "no exp": {ServiceTokenHeader, string(signed)},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(hdr[0], hdr[1])
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Errorf("%s: %d, want 401", name, rec.Code)
		}
	}
}
