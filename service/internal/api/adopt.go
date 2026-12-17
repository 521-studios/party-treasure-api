package api

// Adoption (modules-and-parties.md, "Adoption"; 32oq.3): a stub's GM, who is
// also GM of a lets-roll game, links the stub to that game. One-way: lets-roll
// becomes the roster authority, the invite link dies, and each mapped stub
// character's holdings move to its lets-roll character (append-only: a relink
// ledger entry and a relinked item event). Unmapped characters stay as
// party-local NPCs.

import (
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/ulid"
	"github.com/go-chi/chi/v5"
)

var gameIDRe = regexp.MustCompile(`^[0-9]{1,18}$`)

// followAdoption runs before every /parties/{gameID} route. A lets-roll game id
// that was adopted is rewritten to its party's id, so every lookup by game finds
// the one party (the pointer first, then the legacy id). Stub ids are ULIDs and
// never look like game ids, so they cost no read. While a party is still moving
// its holdings (relinking), every write but the adopt that finishes it is a 409.
func (h *handler) followAdoption(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		id := chi.URLParam(r, "gameID")
		if gameIDRe.MatchString(id) {
			party, err := h.cfg.Store.AdoptedParty(ctx, id)
			switch {
			case err == nil:
				setURLParam(r, "gameID", party)
				id = party
			case !errors.Is(err, store.ErrNotFound):
				internalError(w, r, "could not read the party", err)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !strings.HasSuffix(r.URL.Path, "/adopt") {
			meta, err := h.cfg.Store.GetMeta(ctx, id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				internalError(w, r, "could not read the party", err)
				return
			}
			if meta.Relinking {
				writeJSON(w, http.StatusConflict, errBody("this party is being linked to a Let's Roll game; retry in a moment"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func setURLParam(r *http.Request, name, value string) {
	rc := chi.RouteContext(r.Context())
	for i, k := range rc.URLParams.Keys {
		if k == name {
			rc.URLParams.Values[i] = value
		}
	}
}

type adoptionCharacter struct {
	characterView
	Suggested string `json:"suggested,omitempty"` // a lets-roll character id that matches by player and name
}

type letsRollCharacter struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Player string `json:"player,omitempty"`
}

type adoptionView struct {
	Game       letsroll.Game       `json:"game"`
	Characters []adoptionCharacter `json:"characters"`
	LetsRoll   []letsRollCharacter `json:"lets_roll_characters"`
	// Players who hold a stub character but aren't in the game: they lose access.
	LosingAccess []string `json:"losing_access"` // the stub character names
}

// adoptCheck is what both adoption routes verify first: the party is an
// unlinked stub whose GM is the caller, the game is one they GM, and the game
// has no party yet. It writes the response and returns ok=false on failure.
func (h *handler) adoptCheck(w http.ResponseWriter, r *http.Request, gameID string) (model.PartyMeta, letsroll.Game, []letsroll.Member, bool) {
	ctx := r.Context()
	partyID := chi.URLParam(r, "gameID")
	fail := func(code int, msg string) (model.PartyMeta, letsroll.Game, []letsroll.Member, bool) {
		writeJSON(w, code, errBody(msg))
		return model.PartyMeta{}, letsroll.Game{}, nil, false
	}
	if !gameIDRe.MatchString(gameID) {
		return fail(http.StatusBadRequest, "game_id must be a Let's Roll game id")
	}
	meta, err := h.cfg.Store.GetMeta(ctx, partyID)
	if errors.Is(err, store.ErrNotFound) {
		return fail(http.StatusConflict, "this party is already a Let's Roll game")
	}
	if err != nil {
		internalError(w, r, "could not read the party", err)
		return model.PartyMeta{}, letsroll.Game{}, nil, false
	}
	if meta.LetsRollGameID != "" && meta.LetsRollGameID != gameID {
		return fail(http.StatusConflict, "this party is already linked to another Let's Roll game")
	}
	bearer := auth.RawToken(ctx)
	game, err := h.cfg.LetsRoll.FetchGame(ctx, bearer, gameID)
	if errors.Is(err, letsroll.ErrForbidden) || (err == nil && !game.AmGM) {
		return fail(http.StatusForbidden, "you must be the GM of that Let's Roll game")
	}
	if err != nil {
		slog.ErrorContext(ctx, "lets-roll game fetch failed", "campaign", gameID, "error", err)
		return fail(http.StatusBadGateway, "could not reach Let's Roll")
	}
	members, err := h.cfg.LetsRoll.FetchMembers(ctx, bearer, gameID)
	if err != nil {
		slog.ErrorContext(ctx, "lets-roll roster fetch failed", "campaign", gameID, "error", err)
		return fail(http.StatusBadGateway, "could not read that game's characters")
	}
	if meta.LetsRollGameID == gameID { // a retry of this adoption: let it finish
		return meta, game, members, true
	}
	if other, err := h.cfg.Store.AdoptedParty(ctx, gameID); err == nil && other != partyID {
		return fail(http.StatusConflict, "that game already has a Party Treasure party")
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		internalError(w, r, "could not read the game's party", err)
		return model.PartyMeta{}, letsroll.Game{}, nil, false
	}
	if has, err := h.cfg.Store.HasPartyData(ctx, gameID); err != nil {
		internalError(w, r, "could not read the game's party", err)
		return model.PartyMeta{}, letsroll.Game{}, nil, false
	} else if has {
		return fail(http.StatusConflict, "that game already has treasure in Party Treasure")
	}
	return meta, game, members, true
}

func sameName(a, b string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) }

// getAdoption proposes a mapping: a stub character matches a lets-roll one when
// the same person plays both and the names agree. The GM confirms or picks the rest.
func (h *handler) getAdoption(w http.ResponseWriter, r *http.Request) {
	gameID := r.URL.Query().Get("game_id")
	meta, game, members, ok := h.adoptCheck(w, r, gameID)
	if !ok {
		return
	}
	if meta.LetsRollGameID != "" {
		writeJSON(w, http.StatusConflict, errBody("this party is already linked to that game"))
		return
	}
	chars, err := h.cfg.Store.ListCharacters(r.Context(), meta.ID)
	if err != nil {
		internalError(w, r, "could not read the roster", err)
		return
	}
	sub := auth.Subject(r.Context())
	out := adoptionView{Game: game, Characters: []adoptionCharacter{}, LetsRoll: []letsRollCharacter{}, LosingAccess: []string{}}
	for _, m := range members {
		if m.CharacterID != 0 {
			out.LetsRoll = append(out.LetsRoll, letsRollCharacter{ID: strconv.Itoa(m.CharacterID), Name: m.CharacterName, Player: m.Username})
		}
	}
	for _, c := range chars {
		ac := adoptionCharacter{characterView: viewCharacter(c, sub)}
		inGame := false
		for _, m := range members {
			if c.OwnerSub == "" || !m.Is(c.OwnerSub) {
				continue
			}
			inGame = true
			if m.CharacterID != 0 && sameName(m.CharacterName, c.Name) {
				ac.Suggested = strconv.Itoa(m.CharacterID)
			}
		}
		if c.OwnerSub != "" && !inGame {
			out.LosingAccess = append(out.LosingAccess, c.Name)
		}
		out.Characters = append(out.Characters, ac)
	}
	writeJSON(w, http.StatusOK, out)
}

// adopt links the stub to the game, then moves the mapped characters' items.
// Body: { game_id, map: { <stub character id>: <lets-roll character id or ""> } }.
// A re-POST for the same game finishes an adoption a failure interrupted.
func (h *handler) adopt(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var in struct {
		GameID string            `json:"game_id"`
		Map    map[string]string `json:"map"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	meta, _, members, ok := h.adoptCheck(w, r, in.GameID)
	if !ok {
		return
	}
	if meta.LetsRollGameID == "" {
		chars, err := h.cfg.Store.ListCharacters(ctx, meta.ID)
		if err != nil {
			internalError(w, r, "could not read the roster", err)
			return
		}
		inGame := map[string]bool{}
		for _, m := range members {
			if m.CharacterID != 0 {
				inGame[strconv.Itoa(m.CharacterID)] = true
			}
		}
		relink := map[string]string{}
		known := map[string]bool{}
		for i, c := range chars {
			known[c.ID] = true
			to := in.Map[c.ID]
			if to != "" && !inGame[to] {
				writeJSON(w, http.StatusBadRequest, errBody("character "+c.ID+" maps to a character that isn't in that game"))
				return
			}
			if to == "" { // stays here as the GM's
				chars[i].NPC, chars[i].OwnerSub = true, ""
				continue
			}
			chars[i].LinkedTo, chars[i].OwnerSub = to, ""
			relink[c.Owner()] = "CHARACTER#" + to
		}
		for id := range in.Map {
			if !known[id] {
				writeJSON(w, http.StatusBadRequest, errBody("no character "+id+" in this party"))
				return
			}
		}
		if open := h.openTrades(w, r, meta.ID); open == nil {
			return
		} else if len(open) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "resolve the open trades first", "open_trades": open})
			return
		}
		ledger, err := h.cfg.Store.ListLedger(ctx, meta.ID)
		if err != nil {
			internalError(w, r, "could not read the ledger", err)
			return
		}
		now := time.Now().UTC()
		var entry *model.LedgerEntry
		if e, ok := model.RelinkEntry(model.Balances(ledger), relink, ulid.New(), now); ok {
			entry = &e
		}
		hash := ""
		if inv, err := h.cfg.Store.GetInvite(ctx, meta.ID); err == nil {
			hash = inv.Hash
		} else if !errors.Is(err, store.ErrNotFound) {
			internalError(w, r, "could not read the invite", err)
			return
		}
		next := meta
		next.LetsRollGameID, next.Relink, next.Relinking = in.GameID, relink, true
		// ponytail: a legacy party's very first write landing between HasPartyData and
		// this transaction isn't conditioned against; close it with a GAME# ConditionCheck
		// in the legacy write transactions if it ever matters (architect, 2026-12-17).
		err = h.cfg.Store.Adopt(ctx, store.Adoption{Old: meta, Meta: next, Characters: chars, Entry: entry, InviteHash: hash})
		switch {
		case errors.Is(err, store.ErrConflict):
			writeJSON(w, http.StatusConflict, errBody("the party or the game changed; reload and retry"))
			return
		case errors.Is(err, store.ErrTooBig):
			writeJSON(w, http.StatusConflict, errBody("too many characters to link in one step"))
			return
		case err != nil:
			internalError(w, r, "could not link the party", err)
			return
		}
		meta = next
	}
	if meta.Relinking {
		if err := h.relinkItems(r, meta); err != nil {
			internalError(w, r, "could not move every item; retry to finish", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, partyView{ID: meta.ID, Name: meta.Name, AmGM: true, LetsRollGameID: meta.LetsRollGameID})
}

// relinkItems moves every item a mapped character holds to its lets-roll
// character, then marks the adoption done. Each move is its own conditional
// write, so a retry after a failure only moves what's left.
func (h *handler) relinkItems(r *http.Request, meta model.PartyMeta) error {
	ctx := r.Context()
	items, err := h.cfg.Store.ListItems(ctx, meta.ID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, it := range items {
		to, ok := meta.Relink[it.Owner]
		if !ok {
			continue
		}
		from := it.Owner
		_, err := h.cfg.Store.UpdateItem(ctx, meta.ID, it.ID, func(cur model.Item) (model.Item, error) {
			if cur.Owner != from { // moved since the read: another retry did it
				return cur, nil
			}
			cur.Owner = to
			cur.History = append(cur.History, model.ItemEvent{At: now, Kind: "relinked", Note: from + " → " + to})
			return cur, nil
		})
		if err != nil {
			return err
		}
	}
	_, err = h.cfg.Store.UpdateMeta(ctx, meta.ID, func(m model.PartyMeta) model.PartyMeta {
		m.Relinking = false
		return m
	})
	return err
}

// openTrades lists the ids of trades still offered; nil (after writing a 500)
// when the trades can't be read.
func (h *handler) openTrades(w http.ResponseWriter, r *http.Request, partyID string) []string {
	ts, err := h.cfg.Store.ListTrades(r.Context(), partyID)
	if err != nil {
		internalError(w, r, "could not read the trades", err)
		return nil
	}
	open := []string{}
	for _, t := range ts {
		if t.Status == model.TradeOffered {
			open = append(open, t.ID)
		}
	}
	sort.Strings(open)
	return open
}
