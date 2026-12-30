// Package membership asks membership-service who GMs a lets-roll game, who plays in it
// and which games a person is in (6gju.15, 521-architect membership-service.md). It
// answers in letsroll's types and errors, so it stands in for letsroll.Client's reads.
// Adapted from encounter-builder-api's internal/membership.
package membership

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/521studios/party-treasure-api/internal/letsroll"
)

// Tokens hands out PT's mem:read service token.
type Tokens interface {
	Token(ctx context.Context) (string, error)
}

// Client talks to membership-service, whose routes sit on lets-roll's host.
type Client struct {
	baseURL string
	tokens  Tokens
	http    *http.Client
}

// New builds a client; baseURL is lets-roll's host. With nil tokens every call fails.
func New(baseURL string, tokens Tokens) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), tokens: tokens, http: &http.Client{
		Timeout: 5 * time.Second,
		// Following one would send X-Service-Token to wherever it points.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// The service's ids are text, but a lets-roll game's and character's are always digits.
type game struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	AmGM       bool   `json:"am_gm"`
	Characters []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		OwnerSub string `json:"owner_sub"`
		Username string `json:"username"`
	} `json:"characters"`
}

func (g game) toLetsRoll() (letsroll.Game, error) {
	id, err := strconv.Atoi(g.ID)
	if err != nil {
		return letsroll.Game{}, fmt.Errorf("membership: game id %q is not a number", g.ID)
	}
	return letsroll.Game{ID: id, Name: g.Name, AmGM: g.AmGM}, nil
}

// FetchGame answers the game if u is in it, else letsroll.ErrForbidden.
func (c *Client) FetchGame(ctx context.Context, u letsroll.User, gameID string) (letsroll.Game, error) {
	g, err := c.fetch(ctx, u, gameID)
	if err != nil {
		return letsroll.Game{}, err
	}
	return g.toLetsRoll()
}

// FetchMembers answers the game's characters and who plays them. Errors as FetchGame.
func (c *Client) FetchMembers(ctx context.Context, u letsroll.User, gameID string) ([]letsroll.Member, error) {
	g, err := c.fetch(ctx, u, gameID)
	if err != nil {
		return nil, err
	}
	ms := make([]letsroll.Member, len(g.Characters))
	for i, ch := range g.Characters {
		id, err := strconv.Atoi(ch.ID)
		if err != nil || id == 0 {
			return nil, fmt.Errorf("membership: character id %q is not a number", ch.ID)
		}
		ms[i] = letsroll.Member{PrincipalID: ch.OwnerSub, CharacterID: id, CharacterName: ch.Name, Username: ch.Username}
	}
	return ms, nil
}

// ListGames answers u's unarchived games.
func (c *Client) ListGames(ctx context.Context, u letsroll.User) ([]letsroll.Game, error) {
	var gs []game
	if err := c.get(ctx, "", u, &gs); err != nil {
		return nil, err
	}
	out := make([]letsroll.Game, len(gs))
	for i, g := range gs {
		var err error
		if out[i], err = g.toLetsRoll(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *Client) fetch(ctx context.Context, u letsroll.User, gameID string) (game, error) {
	var g game
	if err := c.get(ctx, "/"+url.PathEscape(gameID), u, &g); err != nil {
		return game{}, err
	}
	if g.ID != gameID {
		return game{}, fmt.Errorf("membership: asked for game %q, got %q", gameID, g.ID)
	}
	return g, nil
}

func (c *Client) get(ctx context.Context, path string, u letsroll.User, out any) error {
	if u.Subject == "" {
		return fmt.Errorf("membership: no user to ask for")
	}
	if c.tokens == nil {
		return fmt.Errorf("membership: no service client credentials")
	}
	tok, err := c.tokens.Token(ctx)
	if err != nil {
		return fmt.Errorf("membership: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/membership/games"+path+"?on_behalf_of="+url.QueryEscape(u.Subject), nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Service-Token", tok)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("membership: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("membership: read answer: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("membership: decode answer: %w", err)
		}
		return nil
	}
	// Only this 404 means "not in the game". Any other, and a 401 or 403, is PT's own
	// URL, token or scope being wrong, which must not read as "no access".
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e) // not JSON: not that 404
	if resp.StatusCode == http.StatusNotFound && e.Error == "game_not_found" {
		return letsroll.ErrForbidden
	}
	return fmt.Errorf("membership: status %d %s", resp.StatusCode, e.Error)
}
