package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
)

// GameSource answers who is in a lets-roll game: letsroll.Client or membership.Client (6gju.15).
type GameSource interface {
	FetchGame(ctx context.Context, u letsroll.User, gameID string) (letsroll.Game, error)
	FetchMembers(ctx context.Context, u letsroll.User, gameID string) ([]letsroll.Member, error)
	ListGames(ctx context.Context, u letsroll.User) ([]letsroll.Game, error)
}

func (h *handler) games() GameSource {
	if h.cfg.Games != nil {
		return h.cfg.Games
	}
	return h.cfg.LetsRoll
}

func caller(ctx context.Context) letsroll.User {
	return letsroll.User{Bearer: auth.RawToken(ctx), Subject: auth.Subject(ctx)}
}

type gameView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	AmGM bool   `json:"am_gm"`
}

// listGames answers the lets-roll games the caller is in, each a party by its game id.
func (h *handler) listGames(w http.ResponseWriter, r *http.Request) {
	games, err := h.games().ListGames(r.Context(), caller(r.Context()))
	if err != nil {
		slog.ErrorContext(r.Context(), "game list failed", "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not list your Let's Roll games"))
		return
	}
	out := make([]gameView, len(games))
	for i, g := range games {
		out[i] = gameView{ID: strconv.Itoa(g.ID), Name: g.Name, AmGM: g.AmGM}
	}
	writeJSON(w, http.StatusOK, out)
}

type memberView struct {
	ID     string `json:"id"`
	Owner  string `json:"owner"` // the holder string items and coins use
	Name   string `json:"name"`
	Player string `json:"player,omitempty"`
	Mine   bool   `json:"mine"`
}

// listMembers is the lets-roll roster of a linked or legacy party. A stub's is
// /characters. Players' subs stay here: the caller learns only which are theirs.
func (h *handler) listMembers(w http.ResponseWriter, r *http.Request) {
	acc := accessFrom(r.Context())
	if acc.stub {
		writeJSON(w, http.StatusConflict, errBody("this party has no Let's Roll game; its characters are at /characters"))
		return
	}
	u := caller(r.Context())
	members, err := h.games().FetchMembers(r.Context(), u, acc.gameID)
	if errors.Is(err, letsroll.ErrForbidden) {
		writeJSON(w, http.StatusForbidden, errBody("not a member of this campaign"))
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "roster fetch failed", "campaign", acc.gameID, "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not read that game's characters"))
		return
	}
	out := make([]memberView, 0, len(members))
	for _, m := range members {
		if m.CharacterID == 0 {
			continue
		}
		id := strconv.Itoa(m.CharacterID)
		out = append(out, memberView{ID: id, Owner: "CHARACTER#" + id, Name: m.CharacterName, Player: m.Username, Mine: m.Is(u.Subject)})
	}
	writeJSON(w, http.StatusOK, out)
}
