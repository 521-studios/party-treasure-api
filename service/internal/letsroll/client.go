// Package letsroll is a thin client for lets-roll's /api/v1, used to authorize
// campaign operations. encounter-builder-api owns no notion of who runs a game;
// it forwards the caller's bearer to lets-roll and trusts lets-roll's answer.
package letsroll

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrForbidden means lets-roll says the caller can't see this game — either
// they aren't a member or it doesn't exist. Either way, no access.
var ErrForbidden = fmt.Errorf("letsroll: caller has no access to this game")

// Client talks to a lets-roll instance. baseURL is the same host as the OIDC
// issuer (e.g. https://lets-roll.staging.521studios.com).
type Client struct {
	baseURL string
	http    *http.Client
}

// New builds a client. baseURL trailing slash is trimmed.
func New(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 5 * time.Second},
	}
}

// Game is the subset of lets-roll's /api/v1/games/:id we care about.
type Game struct {
	ID   int    `json:"id"` // lets-roll game ids are integers
	Name string `json:"name"`
	AmGM bool   `json:"am_gm"`
}

// FetchGame calls GET /api/v1/games/:id as the user (forwarding their bearer).
// 404/403 collapse to ErrForbidden — the caller has no business with this game.
func (c *Client) FetchGame(ctx context.Context, bearer, gameID string) (Game, error) {
	var g Game
	err := c.get(ctx, bearer, "/api/v1/games/"+gameID, "game", &g)
	return g, err
}

// Member is one entry of lets-roll's party roster: a character and the user who
// owns it (lets-roll is the system of record for who plays which character).
type Member struct {
	UserID      int    `json:"user_id"`
	PrincipalID string `json:"principal_id"` // auth-service sub; "" from older lets-roll
	CharacterID int    `json:"character_id"`
	// For display and adoption's name match only; never for authorization.
	CharacterName string `json:"character_name"`
	Username      string `json:"username"`
}

// Is reports whether the verified token subject is this member's user. It
// matches the auth-service sub (principal_id: a ULID for sign-ups, the user id
// as text for migrated users) or the lets-roll user id (Doorkeeper's sub). The
// two can't collide across users because lets-roll keeps a numeric principal_id
// equal to its own user's id and refuses all-digit sign-up subs (User.provision;
// principal_id is unique). Revisit if auth-service ever issues other numeric subs.
func (m Member) Is(sub string) bool {
	if sub == "" {
		return false
	}
	return m.PrincipalID == sub || (m.UserID != 0 && strconv.Itoa(m.UserID) == sub)
}

// FetchMembers calls GET /api/v1/games/:id/members as the user. Errors as FetchGame.
func (c *Client) FetchMembers(ctx context.Context, bearer, gameID string) ([]Member, error) {
	var m []Member
	err := c.get(ctx, bearer, "/api/v1/games/"+gameID+"/members", "members", &m)
	return m, err
}

const maxBody = 1 << 20

// get GETs path as the user and decodes a 200 into out. 401/403/404 → ErrForbidden.
func (c *Client) get(ctx context.Context, bearer, path, what string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("letsroll: fetch %s: %w", what, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		// Cap the read: a party roster is a few KB; never buffer an unbounded body.
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
			return fmt.Errorf("letsroll: decode %s: %w", what, err)
		}
		return nil
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		// Our verifier already accepted this bearer, so a 401 here means
		// lets-roll itself rejected it — from the caller's view, no access.
		return ErrForbidden
	default:
		return fmt.Errorf("letsroll: unexpected status %d fetching %s", resp.StatusCode, what)
	}
}
