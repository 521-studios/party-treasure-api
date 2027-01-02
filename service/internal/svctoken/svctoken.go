// Package svctoken fetches and caches PT's own client-credentials access token
// from the auth service (auth-service.md "Service tokens"), for PT's calls into
// other services (lets-roll's create-game, scope lr:create-game). The scope picks
// the audience; the client authenticates with client_secret_post. Copied from
// encounter-builder-api's internal/svctoken, but waiters honour ctx (a 1-slot
// channel, not a mutex).
package svctoken

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// refreshBefore renews the token this long before it expires, so a call never
// leaves with a token that dies in flight (tokens live 5 min).
const refreshBefore = 60 * time.Second

// Source hands out a cached token for one scope.
type Source struct {
	issuer, clientID, secret, scope string
	load                            func(context.Context) (clientID, secret string, err error) // NewLazy: read on first use
	http                            *http.Client
	now                             func() time.Time

	sem      chan struct{} // 1-slot: holding it serialises fetches; waiters give up on ctx
	tokenURL string        // discovered once
	tok      string
	exp      time.Time
}

// New builds a Source. Nothing is fetched until the first Token call.
func New(issuer, clientID, secret, scope string) *Source {
	return &Source{
		issuer:   strings.TrimRight(issuer, "/"),
		clientID: clientID,
		secret:   secret,
		scope:    scope,
		// Never follow a redirect: a 307/308 would replay the secret elsewhere.
		http: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now: time.Now,
		sem: make(chan struct{}, 1),
	}
}

// NewLazy is New for credentials read by the first Token call that needs them, and
// again after a failure, so a brief outage of their store doesn't outlast itself.
func NewLazy(issuer, scope string, load func(context.Context) (clientID, secret string, err error)) *Source {
	s := New(issuer, "", "", scope)
	s.load = load
	return s
}

// Token returns a valid access token, fetching a new one when the cached one is
// missing or within refreshBefore of expiry.
func (s *Source) Token(ctx context.Context) (string, error) {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-s.sem }()
	if s.tok != "" && s.now().Before(s.exp.Add(-refreshBefore)) {
		return s.tok, nil
	}
	if s.clientID == "" && s.load != nil {
		id, secret, err := s.load(ctx)
		if err != nil {
			return "", fmt.Errorf("svctoken: %w", err)
		}
		s.clientID, s.secret = id, secret
	}
	if s.tokenURL == "" {
		u, err := s.discover(ctx)
		if err != nil {
			return "", err
		}
		s.tokenURL = u
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"scope":         {s.scope},
		"client_id":     {s.clientID},
		"client_secret": {s.secret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := s.do(req, &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" || out.ExpiresIn <= 0 {
		return "", fmt.Errorf("svctoken: token response has no access_token or expires_in")
	}
	s.tok, s.exp = out.AccessToken, s.now().Add(time.Duration(out.ExpiresIn)*time.Second)
	return s.tok, nil
}

// Drop forgets tok, which the service it was for refused, so the next Token fetches
// a new one. A newer token is kept.
func (s *Source) Drop(ctx context.Context, tok string) error {
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.sem }()
	if s.tok == tok {
		s.tok = ""
	}
	return nil
}

// discover reads token_endpoint from the issuer's OIDC discovery document.
func (s *Source) discover(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return "", err
	}
	var doc struct {
		TokenEndpoint string `json:"token_endpoint"`
	}
	if err := s.do(req, &doc); err != nil {
		return "", err
	}
	// The secret only ever goes to the issuer's own host.
	te, err := url.Parse(doc.TokenEndpoint)
	if err != nil || doc.TokenEndpoint == "" || te.Scheme != req.URL.Scheme || te.Host != req.URL.Host {
		return "", fmt.Errorf("svctoken: token_endpoint %q is not on the issuer's host", doc.TokenEndpoint)
	}
	return doc.TokenEndpoint, nil
}

func (s *Source) do(req *http.Request, out any) error {
	resp, err := s.http.Do(req)
	if err != nil {
		return fmt.Errorf("svctoken: %s: %w", req.URL.Path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// The body may echo the error code (invalid_client, invalid_scope); never the secret.
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("svctoken: %s returned %d: %s", req.URL.Path, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out); err != nil {
		return fmt.Errorf("svctoken: decode %s: %w", req.URL.Path, err)
	}
	return nil
}
