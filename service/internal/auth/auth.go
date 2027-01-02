// Package auth verifies the RS256 bearer access tokens minted by the lets-roll
// OIDC provider. It is app-level authorization on top of the Function URL's
// AWS_IAM/CloudFront-OAC network gate: the JWT proves *which user* is calling.
//
// The signing keys are fetched from the provider's JWKS (discovered from its
// issuer's /.well-known/openid-configuration) and cached with periodic refresh,
// so key rotation is picked up without a redeploy and verification is offline
// on the request path.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

type ctxKey string

const (
	subjectKey  ctxKey = "oidc.subject"
	tokenKey    ctxKey = "oidc.token"
	rawTokenKey ctxKey = "oidc.raw"
	accessKey   ctxKey = "oidc.access"
)

// Config configures a Verifier.
type Config struct {
	// Issuer is the OIDC issuer, e.g. https://lets-roll.staging.521studios.com.
	// It is both the discovery base and the expected `iss` claim.
	Issuer string
	// Audience, when non-empty, is the required `aud` claim (the SPA client_id,
	// e.g. encounter-builder-web). Empty accepts any audience.
	Audience string
	// APIAudience is the -api audience of user-minted API tokens (PATs), e.g.
	// party-treasure-staging-api. It is accepted beside Audience, and a token for
	// it must carry pt.read (GET/HEAD) or pt.write (anything else). Empty = none. (8l2c.6)
	APIAudience string
	// JWKSURL overrides discovery (mainly for tests). Empty = discover from Issuer.
	JWKSURL string
	// HTTPClient is used for discovery + JWKS fetch. nil = http.DefaultClient.
	HTTPClient *http.Client
}

// Verifier validates bearer tokens against a cached JWKS. jwksURL is resolved
// via OIDC discovery and may be empty until the first authed request if the
// provider was unreachable at startup (see NewVerifier).
//
// sem is a 1-slot channel: holding the slot is what owns jwksURL and interim. A channel, not
// a Mutex, so a request queued behind a slow discovery gives up on its OWN ctx
// rather than waiting out the holder's fetch (and sync.Once can't retry).
type Verifier struct {
	issuer     string
	audience   string
	apiAud     string
	httpClient *http.Client
	cache      *jwk.Cache
	sem        chan struct{}
	jwksURL    string
	interim    jwk.Set // held by sem; used while cache is empty (fetchKeys)
}

// NewVerifier returns a Verifier for the issuer. With Config.JWKSURL set it
// registers that URL directly (tests); otherwise it discovers the JWKS from the
// issuer.
//
// OIDC discovery is NOT a fatal startup dependency: a transient provider outage
// (e.g. lets-roll staging's nightly scale-to-zero) would otherwise crash every
// Lambda cold start into a 502 at the edge. A startup discovery failure is
// logged and deferred to the first authed request, which retries; the public
// /healthz and the SigV4 service-release path never touch the provider. JWKS
// warming is likewise best-effort.
func NewVerifier(ctx context.Context, cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("auth: Issuer is required")
	}
	if cfg.Audience == "" {
		slog.Warn("auth: no Audience configured — access tokens for any client will be accepted")
	}
	httpClient := capBodies(cfg.HTTPClient)
	// The JWKS cache's background refresh goroutine lives for the ctx passed to
	// NewCache. Callers hand us a short startup-timeout ctx, which would kill that
	// goroutine ~30s after boot and freeze key rotation — so detach it (keep
	// values, drop the deadline). startupTimeout bounds the startup fetches.
	v := &Verifier{
		issuer:     cfg.Issuer,
		audience:   cfg.Audience,
		apiAud:     cfg.APIAudience,
		httpClient: httpClient,
		cache:      jwk.NewCache(context.WithoutCancel(ctx)),
		sem:        make(chan struct{}, 1),
	}

	ctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	var err error
	jwksURL := cfg.JWKSURL
	if jwksURL != "" {
		if err := v.register(jwksURL); err != nil {
			return nil, err
		}
	} else if jwksURL, err = v.resolve(ctx); err != nil {
		slog.Warn("auth: OIDC discovery failed at startup; will retry on first authed request",
			"issuer", cfg.Issuer, "err", err)
	}

	// Best-effort warm when the jwks url is known, so a healthy boot serves the
	// first authed request without a fetch stall. A blip is fine — the first
	// authed request triggers the fetch; a persistent failure is a 503 there.
	if jwksURL != "" {
		if _, err := v.cache.Refresh(ctx, jwksURL); err != nil {
			slog.Warn("auth: initial JWKS fetch failed; will retry on first request",
				"jwks", jwksURL, "err", err)
		}
	}

	return v, nil
}

// maxBody caps the discovery and JWKS response bodies. Both are read through
// the Verifier's client (jwx reads JWKS with io.ReadAll), so the cap lives on
// its transport. A truncated body fails to decode, so oversize fails closed.
const maxBody = 1 << 20

// fetchTimeout bounds every fetch from the provider. The cache's background
// refresh has no other deadline, and while it hangs, cache.Get waits for it
// whatever the request's ctx says.
const fetchTimeout = 3 * time.Second

// startupTimeout bounds NewVerifier's fetches together. Lambda kills an init at
// 10 s, and api.BuildConfig still has a secret to read after this (fk0w).
const startupTimeout = 2 * time.Second

// capBodies returns a copy of c (nil = http.DefaultClient) whose responses
// yield at most maxBody bytes, and whose requests time out (fetchTimeout unless
// c sets its own).
func capBodies(c *http.Client) *http.Client {
	if c == nil {
		c = http.DefaultClient
	}
	cc := *c
	if cc.Timeout == 0 {
		cc.Timeout = fetchTimeout
	}
	rt := cc.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	cc.Transport = cappedTransport{rt}
	return &cc
}

type cappedTransport struct{ rt http.RoundTripper }

func (t cappedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.rt.RoundTrip(r)
	if err == nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, maxBody), resp.Body}
	}
	return resp, err
}

// register adds jwksURL to the cache and records it. The caller holds v.sem
// (resolve) or runs at init before the Verifier is shared.
func (v *Verifier) register(jwksURL string) error {
	if err := v.cache.Register(jwksURL,
		jwk.WithHTTPClient(v.httpClient),
		jwk.WithMinRefreshInterval(15*time.Minute),
	); err != nil {
		return fmt.Errorf("auth: register jwks: %w", err)
	}
	v.jwksURL = jwksURL
	return nil
}

// resolve returns the jwks url, discovering and registering it on first need.
func (v *Verifier) resolve(ctx context.Context) (string, error) {
	select {
	case v.sem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-v.sem }()
	if v.jwksURL != "" {
		return v.jwksURL, nil
	}
	jwksURL, err := discoverJWKS(ctx, v.httpClient, v.issuer)
	if err != nil {
		return "", err
	}
	if err := v.register(jwksURL); err != nil {
		return "", err
	}
	return v.jwksURL, nil
}

// discoverJWKS reads jwks_uri from the issuer's OIDC discovery document.
func discoverJWKS(ctx context.Context, client *http.Client, issuer string) (string, error) {
	url := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("auth: discovery %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("auth: discovery %s: status %d", url, resp.StatusCode)
	}
	var doc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", fmt.Errorf("auth: decode discovery: %w", err)
	}
	if doc.JWKSURI == "" {
		return "", fmt.Errorf("auth: discovery %s has no jwks_uri", url)
	}
	return doc.JWKSURI, nil
}

// errNoKeys: the provider's keys can't be had, so the token was never judged.
var errNoKeys = errors.New("auth: jwks unavailable")

// keys returns the provider's keys. It retries for about a second, because the
// auth service answers a burst with 429 (jwje). A provider that hangs gets 5 s in
// all, so the caller still has time to answer before the Lambda's timeout.
func (v *Verifier) keys(ctx context.Context) (jwk.Set, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for wait := 100 * time.Millisecond; ; wait *= 3 {
		set, err := v.fetchKeys(ctx)
		if err == nil || wait > time.Second {
			return set, err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, err
		}
	}
}

func (v *Verifier) fetchKeys(ctx context.Context) (jwk.Set, error) {
	jwksURL, err := v.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if set, err := v.cache.Get(ctx, jwksURL); err == nil {
		return set, nil
	}
	// Get never fetches again after a failed first fetch; it stays empty until the
	// background refresh, at least 15 minutes later. Fetch our own set to use until
	// then. Not cache.Refresh: each failed one adds another background refresh for good.
	select {
	case v.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-v.sem }()
	if v.interim == nil {
		set, err := fetchJWKS(ctx, v.httpClient, jwksURL)
		if err != nil {
			return nil, err
		}
		v.interim = set
	}
	return v.interim, nil
}

func fetchJWKS(ctx context.Context, client *http.Client, url string) (jwk.Set, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: jwks %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auth: jwks %s: status %d", url, resp.StatusCode)
	}
	return jwk.ParseReader(resp.Body)
}

// parse checks what every token needs: signature (against the current JWKS), issuer
// and expiry, and that it isn't an ID token. The audience is the caller's to check.
func (v *Verifier) parse(ctx context.Context, raw string) (jwt.Token, error) {
	set, err := v.keys(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errNoKeys, err)
	}
	opts := []jwt.ParseOption{
		jwt.WithKeySet(set),
		jwt.WithValidate(true),
		jwt.WithIssuer(v.issuer),
		jwt.WithAcceptableSkew(30 * time.Second),
	}
	tok, err := jwt.ParseString(raw, opts...)
	if err != nil {
		return nil, err
	}
	// An ID token has the same iss, aud and key, but carries azp; it travels in the
	// sign-out URL (id_token_hint), so it must not work as a bearer. lets-roll's rule too.
	if _, ok := tok.Get("azp"); ok {
		return nil, errors.New("auth: an ID token is not a bearer token")
	}
	return tok, nil
}

// Verify parses and validates a user's raw bearer token: parse, and — when
// configured — audience: the SPA's Audience or the APIAudience.
func (v *Verifier) Verify(ctx context.Context, raw string) (jwt.Token, error) {
	tok, err := v.parse(ctx, raw)
	if err != nil {
		return nil, err
	}
	if v.audience != "" && !hasAud(tok, v.audience) && !v.isAPIToken(tok) {
		return nil, fmt.Errorf("auth: aud %v not accepted", tok.Audience())
	}
	// With no SPA audience pinned (prod today), still refuse another app's API or
	// service token: it would otherwise pass as a full-rights SPA token, since only
	// our own -api audience is scope-checked.
	if v.audience == "" {
		for _, a := range tok.Audience() {
			if (strings.HasSuffix(a, "-api") || strings.HasSuffix(a, "-svc")) && a != v.apiAud {
				return nil, fmt.Errorf("auth: aud %q is another app's", a)
			}
		}
	}
	return tok, nil
}

// User API token scopes (public-api.md): write covers everything and implies read.
const (
	ScopeRead  = "pt.read"
	ScopeWrite = "pt.write"
)

func hasAud(tok jwt.Token, aud string) bool {
	for _, a := range tok.Audience() {
		if a == aud {
			return true
		}
	}
	return false
}

// isAPIToken reports whether tok is a user API token (aud is the -api audience).
// Only those are scope-checked; SPA tokens keep the user's full rights.
func (v *Verifier) isAPIToken(tok jwt.Token) bool {
	return v.apiAud != "" && hasAud(tok, v.apiAud)
}

// hasScope reads the RFC 9068 space-delimited `scope` claim.
func hasScope(tok jwt.Token, scope string) bool {
	s, _ := tok.PrivateClaims()["scope"].(string)
	for _, f := range strings.Fields(s) {
		if f == scope {
			return true
		}
	}
	return false
}

// scopeFor is the scope an API token needs for method: read for GET/HEAD
// (write also grants it), write for anything else.
func scopeFor(method string) []string {
	if method == http.MethodGet || method == http.MethodHead {
		return []string{ScopeRead, ScopeWrite}
	}
	return []string{ScopeWrite}
}

// Middleware requires a valid bearer token on every wrapped request and stashes
// the verified subject + token on the request context. It fails closed: any
// missing/invalid token is a 401, and a 503 if the provider's keys can't be had.
func (v *Verifier) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := bearerToken(r)
		if raw == "" {
			writeUnauthorized(w, "missing bearer token")
			return
		}
		tok, err := v.Verify(r.Context(), raw)
		if err != nil {
			slog.Warn("auth: token rejected", "err", err)
			writeRejected(w, err, "invalid token")
			return
		}
		if v.isAPIToken(tok) {
			need := scopeFor(r.Method)
			ok := false
			for _, sc := range need {
				ok = ok || hasScope(tok, sc)
			}
			if !ok {
				w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+need[0]+`"`)
				writeAuthError(w, http.StatusForbidden, "insufficient_scope", "this API token needs the "+need[0]+" scope", need[0])
				return
			}
		}
		if a := Actor(tok); a != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			// impersonation.md: writes made while impersonating name the real actor.
			slog.Info("impersonated write", "act", a, "sub", tok.Subject(), "method", r.Method, "path", r.URL.Path)
		}
		ctx := context.WithValue(r.Context(), subjectKey, tok.Subject())
		ctx = context.WithValue(ctx, tokenKey, tok)
		ctx = WithRawToken(ctx, raw)
		_, acting := tok.Get("act")
		ctx = WithAccess(ctx, Access{Apps: appsClaim(tok), OwnPage: !acting && !v.isAPIToken(tok)})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Access is what a user's token says about the 521 apps (admin-app.md §2). The zero
// value sees none.
type Access struct {
	Apps    []string
	OwnPage bool // the person's own sign-in on our page: not a script's token, nor someone acting as them
}

// Has reports whether the token lists app.
func (a Access) Has(app string) bool { return slices.Contains(a.Apps, app) }

// AccessFrom returns what Middleware read from the token.
func AccessFrom(ctx context.Context) Access {
	a, _ := ctx.Value(accessKey).(Access)
	return a
}

// WithAccess seeds what Middleware sets (for tests).
func WithAccess(ctx context.Context, a Access) context.Context {
	return context.WithValue(ctx, accessKey, a)
}

// appsClaim reads the apps claim; a missing or malformed one is an empty list.
func appsClaim(tok jwt.Token) []string {
	v, _ := tok.Get("apps")
	list, _ := v.([]interface{})
	var out []string
	for _, a := range list {
		if s, ok := a.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// ServiceTokenHeader carries another service's token. A user's never rides here.
const ServiceTokenHeader = "X-Service-Token"

// maxServiceTTL caps a service token's life: auth-service mints them for 5 minutes,
// plus the skew allowed on exp.
const maxServiceTTL = 5*time.Minute + 30*time.Second

// ServiceMiddleware admits only a service token for exactly audience, with scope.
// Fails closed. Adapted from encounter-builder-api's; Subject stays "", since the
// token's sub is a client, not a user.
func (v *Verifier) ServiceMiddleware(audience, scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := strings.TrimSpace(r.Header.Get(ServiceTokenHeader))
			if raw == "" {
				writeUnauthorized(w, "missing service token")
				return
			}
			tok, err := v.parse(r.Context(), raw)
			if err == nil {
				err = checkService(tok, audience, scope)
			}
			if err != nil {
				slog.Warn("auth: service token rejected", "err", err)
				writeRejected(w, err, "invalid service token")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func checkService(tok jwt.Token, audience, scope string) error {
	_, acting := tok.Get("act")
	switch aud := tok.Audience(); {
	case len(aud) != 1 || aud[0] != audience:
		return fmt.Errorf("auth: service token aud %v", aud)
	case acting:
		return errors.New("auth: a user's token is not a service token")
	case tok.Expiration().IsZero(): // jwx accepts a token with no exp
		return errors.New("auth: service token has no exp")
	case time.Until(tok.Expiration()) > maxServiceTTL:
		return errors.New("auth: service token lives longer than 5 minutes")
	case !hasScope(tok, scope):
		return fmt.Errorf("auth: service token lacks scope %q", scope)
	}
	return nil
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	// Fallback: behind CloudFront Lambda OAC the viewer's Authorization header is
	// overwritten by the OAC SigV4 signature, so the bearer can't ride there. The
	// SPA forwards the raw OIDC JWT in X-Access-Token, which the CloudFront
	// origin-request-policy passes through untouched. The token is still fully
	// verified downstream, so this is transport only — no trust in the header.
	if t := strings.TrimSpace(r.Header.Get("X-Access-Token")); t != "" {
		return t
	}
	return ""
}

// writeRejected answers a token that failed verify: a 401, or a 503 when there
// were no keys to judge it by, as signing in again wouldn't help.
func writeRejected(w http.ResponseWriter, err error, msg string) {
	if errors.Is(err, errNoKeys) {
		writeAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "couldn't check your sign-in; try again in a moment", "")
		return
	}
	writeUnauthorized(w, msg)
}

func writeUnauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
	writeAuthError(w, http.StatusUnauthorized, "invalid_token", msg, "")
}

// writeAuthError writes the auth error body (public-api.md §2): an RFC 6750 code
// in error, the human text in error_description, and the needed scope on
// insufficient_scope. The body is the contract because the Function URL renames
// WWW-Authenticate to x-amzn-Remapped-WWW-Authenticate (zf78).
func writeAuthError(w http.ResponseWriter, code int, errCode, desc, scope string) {
	body := map[string]string{"error": errCode, "error_description": desc}
	if scope != "" {
		body["scope"] = scope
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// Subject returns the verified user id (`sub`) from a request context, or "".
func Subject(ctx context.Context) string {
	s, _ := ctx.Value(subjectKey).(string)
	return s
}

// Token returns the verified token from a request context, or nil.
func Token(ctx context.Context) jwt.Token {
	t, _ := ctx.Value(tokenKey).(jwt.Token)
	return t
}

// Actor returns act.sub (RFC 8693) for an impersonation token, or "".
func Actor(tok jwt.Token) string {
	v, _ := tok.Get("act")
	m, _ := v.(map[string]interface{})
	s, _ := m["sub"].(string)
	return s
}

// RawToken returns the verified request's original bearer string, for
// forwarding to lets-roll's /api/v1 on the user's behalf (campaign authZ).
func RawToken(ctx context.Context) string {
	s, _ := ctx.Value(rawTokenKey).(string)
	return s
}

// WithSubject seeds the verified subject the middleware sets (for tests).
func WithSubject(ctx context.Context, sub string) context.Context {
	return context.WithValue(ctx, subjectKey, sub)
}

// WithRawToken seeds the bearer string the middleware sets. Exported so
// downstream packages (and their tests) can construct an authorized context.
func WithRawToken(ctx context.Context, raw string) context.Context {
	return context.WithValue(ctx, rawTokenKey, raw)
}
