// Package letsroll is a thin client for lets-roll's /api/v1: GM and membership
// checks (forwarding the caller's bearer) and creating a game.
package letsroll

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

// ErrForbidden means lets-roll says the caller can't see this game — either
// they aren't a member or it doesn't exist. Either way, no access.
var ErrForbidden = fmt.Errorf("letsroll: caller has no access to this game")

// Client talks to a lets-roll instance. baseURL is the same host as the OIDC
// issuer (e.g. https://lets-roll.staging.521studios.com).
type Client struct {
	baseURL string
	http    *http.Client
	// Service, when set, is PT's own token source (scope lr:create-game): writes
	// then carry it in X-Service-Token beside the user's in X-Access-Token. Nil
	// sends the user's bearer alone, which lets-roll also accepts.
	Service interface {
		Token(context.Context) (string, error)
	}
}

// New builds a client. baseURL trailing slash is trimmed.
func New(baseURL string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: 5 * time.Second},
	}
}

// User is who a game is asked about: their bearer, which lets-roll is sent, and their
// sub, which membership-service is asked on behalf of.
type User struct{ Bearer, Subject string }

// Game is the subset of lets-roll's /api/v1/games/:id we care about.
type Game struct {
	ID   int    `json:"id"` // lets-roll game ids are integers
	Name string `json:"name"`
	AmGM bool   `json:"am_gm"`
	// GMSub is who GMs it, from membership-service's read of one game only. Never
	// sent to a page, so never in JSON.
	GMSub string `json:"-"`
}

// FetchGame calls GET /api/v1/games/:id as the user (forwarding their bearer).
// 404/403 collapse to ErrForbidden — the caller has no business with this game.
func (c *Client) FetchGame(ctx context.Context, u User, gameID string) (Game, error) {
	var g Game
	err := c.get(ctx, u.Bearer, "/api/v1/games/"+gameID, "game", &g)
	return g, err
}

// ListGames calls GET /api/v1/games as the user: the unarchived games they are in.
func (c *Client) ListGames(ctx context.Context, u User) ([]Game, error) {
	var gs []Game
	err := c.get(ctx, u.Bearer, "/api/v1/games", "games", &gs)
	return gs, err
}

// Member is one entry of lets-roll's party roster: a character and the user who
// owns it (lets-roll is the system of record for who plays which character).
type Member struct {
	PrincipalID string `json:"principal_id"` // the player's auth-service sub; "" = unowned
	CharacterID int    `json:"character_id"`
	// For display and adoption's name match only; never for authorization.
	CharacterName string `json:"character_name"`
	Username      string `json:"username"`
}

// Is reports whether the verified token subject is this member's user. It matches
// the auth-service sub only, never lets-roll's own user id (6gju.15).
func (m Member) Is(sub string) bool { return sub != "" && m.PrincipalID == sub }

// FetchMembers calls GET /api/v1/games/:id/members as the user. Errors as FetchGame.
func (c *Client) FetchMembers(ctx context.Context, u User, gameID string) ([]Member, error) {
	var m []Member
	err := c.get(ctx, u.Bearer, "/api/v1/games/"+gameID+"/members", "members", &m)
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
	code, err := c.do(req, what, out)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("letsroll: unexpected status %d fetching %s", code, what)
	}
	return err
}

// do sends req and decodes a 2xx body into out, returning the status. 401/403/404
// → ErrForbidden: our verifier already accepted the bearer, so a 401 here means
// lets-roll itself rejected it; from the caller's view, no access.
func (c *Client) do(req *http.Request, what string, out any) (int, error) {
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("letsroll: %s: %w", what, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated:
		// Cap the read: a party roster is a few KB; never buffer an unbounded body.
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("letsroll: decode %s: %w", what, err)
		}
		return resp.StatusCode, nil
	case resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden, resp.StatusCode == http.StatusNotFound:
		return resp.StatusCode, ErrForbidden
	case resp.StatusCode == http.StatusUnprocessableEntity:
		var e struct {
			Error string `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&e) != nil || e.Error == "" {
			e.Error = "the request was invalid"
		}
		return resp.StatusCode, &InvalidError{Message: e.Error}
	default:
		return resp.StatusCode, fmt.Errorf("letsroll: unexpected status %d for %s", resp.StatusCode, what)
	}
}

// InvalidError is lets-roll's 422: it refused the request body, saying why.
type InvalidError struct{ Message string }

func (e *InvalidError) Error() string { return "letsroll: refused: " + e.Message }

// NewCharacter is one character of a game to create. No OwnerSub makes it the
// GM's NPC; any sub but the GM's is held for that player to claim (lets-roll ic6q).
type NewCharacter struct {
	Name              string `json:"name"`
	OwnerSub          string `json:"owner_sub,omitempty"`
	SourceCharacterID string `json:"source_character_id,omitempty"`
}

// NewGame is POST /api/v1/games's body. lets-roll is idempotent on
// SourcePartyID per GM: a retry returns the same game.
type NewGame struct {
	Name          string         `json:"name"`
	Characters    []NewCharacter `json:"characters"`
	SourcePartyID string         `json:"source_party_id"`
}

// CreatedGame is lets-roll's answer. Each character echoes its
// source_character_id; map by that, never by position (the GM's comes first).
type CreatedGame struct {
	Game       Game `json:"game"`
	Characters []struct {
		ID                int    `json:"id"`
		SourceCharacterID string `json:"source_character_id"` // null for lets-roll's own GM character
	} `json:"characters"`
}

// CreateGame creates a game the user GMs (POST /api/v1/games). With a Service
// source it sends both proofs, as EB's push does.
func (c *Client) CreateGame(ctx context.Context, bearer string, in NewGame) (CreatedGame, error) {
	var out CreatedGame
	body, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/games", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Service != nil {
		svc, err := c.Service.Token(ctx)
		if err != nil {
			return out, fmt.Errorf("letsroll: service token: %w", err)
		}
		req.Header.Set("X-Service-Token", svc)
		req.Header.Set("X-Access-Token", bearer)
	} else {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if _, err = c.do(req, "create game", &out); err == nil && out.Game.ID == 0 {
		err = fmt.Errorf("letsroll: create game: no game id in the answer")
	}
	return out, err
}
