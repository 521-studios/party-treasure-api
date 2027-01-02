// Package invited tells auth-service that someone accepted an invite into Party
// Treasure, so they get the app while it's closed to strangers (521-architect
// admin-app.md §3.1). auth-service takes the app from PT's service token.
package invited

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Refused is auth-service's no. Asking again won't change it; any other error is a
// call that failed, and may be repeated.
type Refused struct{ Reason string }

func (e *Refused) Error() string { return "invited: refused: " + e.Reason }

// The reasons. NoAccount is the person accepting having no account any more.
const (
	Removed   = "removed"
	Off       = "invites_off"
	NoInviter = "inviter_has_no_access"
	Limit     = "limit"
	NoAccount = "no_such_account"
)

// AnyInviter reports whether the no is about the person or the app, so that no
// other inviter would get a different answer.
func (e *Refused) AnyInviter() bool { return e.Reason != NoInviter && e.Reason != Limit }

// Tokens hands out PT's apps:invite service token. Drop forgets one that was refused.
type Tokens interface {
	Token(ctx context.Context) (string, error)
	Drop(ctx context.Context, tok string) error
}

// Client calls auth-service.
type Client struct {
	url    string
	tokens Tokens
	http   *http.Client
}

// New builds a client; issuer is auth-service.
func New(issuer string, tokens Tokens) *Client {
	return &Client{url: strings.TrimRight(issuer, "/") + "/apps/invited", tokens: tokens, http: &http.Client{
		Timeout: 5 * time.Second,
		// Following one would send the token to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Invite lets sub in because by invited them. nil means sub has the app now, whether
// or not they had it before. The caller has checked the invite.
func (c *Client) Invite(ctx context.Context, sub, by string) error {
	body, err := json.Marshal(map[string]string{"sub": sub, "invited_by": by})
	if err != nil {
		return err
	}
	for try := 0; ; try++ {
		tok, err := c.tokens.Token(ctx)
		if err != nil {
			return fmt.Errorf("invited: %w", err)
		}
		code, reason, err := c.post(ctx, tok, body)
		if err != nil {
			return fmt.Errorf("invited: %w", err)
		}
		switch {
		case code == http.StatusOK:
			return nil
		case code == http.StatusForbidden && (reason == Removed || reason == Off || reason == NoInviter || reason == Limit),
			code == http.StatusNotFound && reason == NoAccount:
			return &Refused{reason}
		case code == http.StatusUnauthorized && try == 0: // our token's fault: once more with a new one
			if err := c.tokens.Drop(ctx, tok); err != nil {
				return fmt.Errorf("invited: %w", err)
			}
		default: // any other 403 or 404 is the gate in front, or a wrong address
			return fmt.Errorf("invited: status %d %s", code, reason)
		}
	}
}

func (c *Client) post(ctx context.Context, tok string, body []byte) (code int, reason string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return 0, "", err
	}
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(b, &out) // not JSON: no reason
	if resp.StatusCode == http.StatusOK && !out.OK {
		return 0, "", fmt.Errorf("a 200 that isn't {\"ok\":true}")
	}
	return resp.StatusCode, out.Error, nil
}
