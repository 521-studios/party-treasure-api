package api

// Adoption (modules-and-parties.md, "Adoption"; 32oq.3): a stub's GM, who is
// also GM of a lets-roll game, links the stub to that game. One-way: lets-roll
// becomes the roster authority, the invite link dies, and each mapped stub
// character's holdings move to its lets-roll character (append-only: a relink
// ledger entry and a relinked item event). Unmapped characters stay as
// party-local NPCs.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// gameIDRe is a canonical Let's Roll game id: digits, no leading zero. lets-roll's
// find_by casts "1abc" or "01" to game 1, so anything looser would let a member of
// game 1 reach a phantom party under that id.
var gameIDRe = regexp.MustCompile(`^[1-9][0-9]{0,17}$`)

// followAdoption runs before every /parties/{gameID} route. A lets-roll game id
// that was adopted is rewritten to its party's id, so every lookup by game finds
// the one party (the pointer first, then the legacy id). Stub ids are ULIDs and
// never look like game ids, so they cost no read. While a party is still moving
// its holdings (relinking), every write but the two that finish it is a 409.
func (h *handler) followAdoption(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := h.followGame(w, r)
		if !ok || (isWrite(r) && !finishesLink(r) && h.relinking(w, r, id)) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func finishesLink(r *http.Request) bool {
	return strings.HasSuffix(r.URL.Path, "/adopt") || strings.HasSuffix(r.URL.Path, "/lets-roll-game")
}

func isWrite(r *http.Request) bool { return r.Method != http.MethodGet && r.Method != http.MethodHead }

// followGame rewrites an adopted game id in {gameID} to its party's id.
func (h *handler) followGame(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := chi.URLParam(r, "gameID")
	if !gameIDRe.MatchString(id) {
		return id, true
	}
	party, err := h.cfg.Store.AdoptedParty(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return id, true
	}
	if err != nil {
		internalError(w, r, "could not read the party", err)
		return "", false
	}
	setURLParam(r, "gameID", party)
	return party, true
}

// relinking writes the 409 (or a 500) and reports true when the party is mid-relink.
func (h *handler) relinking(w http.ResponseWriter, r *http.Request, id string) bool {
	meta, err := h.cfg.Store.GetMeta(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internalError(w, r, "could not read the party", err)
		return true
	}
	if meta.Relinking {
		writeJSON(w, http.StatusConflict, errBody("this party is being linked to a Let's Roll game; retry in a moment"))
	}
	return meta.Relinking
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
	Suggested string `json:"suggested,omitempty"`
}

type letsRollCharacter struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Player string `json:"player,omitempty"`
}

type adoptionView struct {
	Game         letsroll.Game       `json:"game"`
	Characters   []adoptionCharacter `json:"characters"`
	LetsRoll     []letsRollCharacter `json:"lets_roll_characters"`
	LosingAccess []string            `json:"losing_access"`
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
	if !h.gameFree(w, r, gameID, partyID) {
		return model.PartyMeta{}, letsroll.Game{}, nil, false
	}
	return meta, game, members, true
}

// gameFree checks one party per game: no other party has adopted it and its
// legacy partition is empty. It writes the response when it isn't.
func (h *handler) gameFree(w http.ResponseWriter, r *http.Request, gameID, partyID string) bool {
	other, err := h.cfg.Store.AdoptedParty(r.Context(), gameID)
	switch {
	case err == nil && other != partyID:
		writeJSON(w, http.StatusConflict, errBody("that game already has a Party Treasure party"))
		return false
	case err != nil && !errors.Is(err, store.ErrNotFound):
		internalError(w, r, "could not read the game's party", err)
		return false
	}
	has, err := h.cfg.Store.HasPartyData(r.Context(), gameID)
	if err != nil {
		internalError(w, r, "could not read the game's party", err)
		return false
	}
	if has {
		writeJSON(w, http.StatusConflict, errBody("that game already has treasure in Party Treasure"))
	}
	return !has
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
		ac, inGame := propose(c, members, sub)
		if c.OwnerSub != "" && !inGame {
			out.LosingAccess = append(out.LosingAccess, c.Name)
		}
		out.Characters = append(out.Characters, ac)
	}
	writeJSON(w, http.StatusOK, out)
}

// propose suggests the game character c's player plays under c's name, and
// reports whether c's player is in the game at all.
func propose(c model.Character, members []letsroll.Member, sub string) (adoptionCharacter, bool) {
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
	return ac, inGame
}

// adopt links the stub to the game, then moves the mapped characters' holdings.
// Body: { game_id, map: { <stub character id>: <lets-roll character id or ""> } }.
// A re-POST for the same game finishes an adoption a failure interrupted.
func (h *handler) adopt(w http.ResponseWriter, r *http.Request) {
	var in struct {
		GameID string            `json:"game_id"`
		Map    map[string]string `json:"map"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	h.adoptInto(w, r, in.GameID, in.Map)
}

// adoptInto is adopt after its body: link the stub to gameID by m, or finish an
// interrupted link, and write the adopted party.
func (h *handler) adoptInto(w http.ResponseWriter, r *http.Request, gameID string, m map[string]string) {
	meta, _, members, ok := h.adoptCheck(w, r, gameID)
	if !ok {
		return
	}
	if meta.LetsRollGameID == "" {
		next, ok := h.link(w, r, meta, members, gameID, m)
		if !ok {
			return
		}
		meta = next
	}
	if meta.Relinking {
		err := h.finishRelink(r, meta)
		if errors.Is(err, store.ErrConflict) {
			writeJSON(w, http.StatusConflict, errBody("the party changed while linking; retry to finish"))
			return
		}
		if err != nil {
			internalError(w, r, "could not move everything; retry to finish", err)
			return
		}
	}
	writeJSON(w, http.StatusOK, partyView{ID: meta.ID, Name: meta.Name, AmGM: true, LetsRollGameID: meta.LetsRollGameID})
}

// plan turns the GM's map into the rewritten roster and the old→new owner map,
// or a 400 message.
func plan(chars []model.Character, members []letsroll.Member, m map[string]string) ([]model.Character, map[string]string, string) {
	inGame := map[string]bool{}
	for _, mb := range members {
		if mb.CharacterID != 0 {
			inGame[strconv.Itoa(mb.CharacterID)] = true
		}
	}
	known := map[string]bool{}
	for _, c := range chars {
		known[c.ID] = true
	}
	taken := map[string]bool{}
	for id, to := range m {
		switch {
		case !known[id]:
			return nil, nil, "no character " + id + " in this party"
		case to == "":
		case !inGame[to]:
			return nil, nil, "character " + id + " maps to a character that isn't in that game"
		case taken[to]:
			return nil, nil, "two characters map to Let's Roll character " + to
		}
		taken[to] = true
	}
	out := make([]model.Character, len(chars))
	relink := map[string]string{}
	for i, c := range chars {
		c.OwnerSub = ""
		if to := m[c.ID]; to != "" {
			c.LinkedTo = to
			relink[c.Owner()] = "CHARACTER#" + to
		} else {
			c.NPC = true
		}
		out[i] = c
	}
	return out, relink, ""
}

// link is adoption's one transaction: it writes the response on failure.
func (h *handler) link(w http.ResponseWriter, r *http.Request, meta model.PartyMeta, members []letsroll.Member, gameID string, m map[string]string) (model.PartyMeta, bool) {
	ctx := r.Context()
	chars, err := h.cfg.Store.ListCharacters(ctx, meta.ID)
	if err != nil {
		internalError(w, r, "could not read the roster", err)
		return meta, false
	}
	next, relink, bad := plan(chars, members, m)
	if bad != "" {
		writeJSON(w, http.StatusBadRequest, errBody(bad))
		return meta, false
	}
	if !h.noOpenTrades(w, r, meta.ID) {
		return meta, false
	}
	hash := ""
	if inv, err := h.cfg.Store.GetInvite(ctx, meta.ID); err == nil {
		hash = inv.Hash
	} else if !errors.Is(err, store.ErrNotFound) {
		internalError(w, r, "could not read the invite", err)
		return meta, false
	}
	linked := meta
	linked.LetsRollGameID, linked.Relink, linked.Relinking, linked.RelinkID = gameID, relink, true, ulid.New()
	// ponytail: a legacy party's very first write landing between HasPartyData and
	// this transaction isn't conditioned against; close it with a GAME# ConditionCheck
	// in the legacy write transactions if it ever matters (architect, 2026-12-17).
	err = h.cfg.Store.Adopt(ctx, store.Adoption{Old: meta, Meta: linked, OldCharacters: chars, Characters: next, InviteHash: hash})
	switch {
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("the party or the game changed; reload and retry"))
	case errors.Is(err, store.ErrTooBig):
		writeJSON(w, http.StatusConflict, errBody("too many characters to link in one step"))
	case err != nil:
		internalError(w, r, "could not link the party", err)
	default:
		return linked, true
	}
	return meta, false
}

// finishRelink runs once the party is frozen (relinking): it moves the mapped
// characters' coins, then their items, then unfreezes. Coins move after the
// freeze so a write racing the link can't leave a balance behind; each step
// re-reads, so a retry moves only what's left.
// ponytail: a coin write that passed followAdoption just before the link committed
// and lands after the coin move stays on the old owner; condition ledger writes on
// META if that's ever seen.
func (h *handler) finishRelink(r *http.Request, meta model.PartyMeta) error {
	ctx := r.Context()
	ledger, err := h.cfg.Store.ListLedger(ctx, meta.ID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if e, ok := relinkEntry(meta, ledger, now); ok {
		if err := h.cfg.Store.PutLedger(ctx, meta.ID, e); err != nil {
			return err
		}
	}
	items, err := h.cfg.Store.ListItems(ctx, meta.ID)
	if err != nil {
		return err
	}
	for _, it := range items {
		if _, ok := meta.Relink[it.Owner]; !ok {
			continue
		}
		_, err := h.cfg.Store.UpdateItem(ctx, meta.ID, it.ID, func(cur model.Item) (model.Item, error) {
			if to, ok := meta.Relink[cur.Owner]; ok {
				cur.History = append(cur.History, model.ItemEvent{At: now, Kind: "relinked", Note: cur.Owner + " → " + to})
				cur.Owner = to
			}
			return cur, nil
		})
		if err != nil {
			return err
		}
	}
	_, err = h.cfg.Store.UpdateMeta(ctx, meta.ID, func(m model.PartyMeta) model.PartyMeta {
		m.Relinking, m.Relink, m.RelinkID = false, nil, ""
		return m
	})
	return err
}

// relinkEntry is the coin move for the balances in ledger. Its id is the adoption's
// RelinkID plus a hash of the move and the ledger it was read from, so two
// finishers computing the same move write the same key and the second conflicts
// instead of moving the coins twice.
func relinkEntry(meta model.PartyMeta, ledger []model.LedgerEntry, now time.Time) (model.LedgerEntry, bool) {
	e, ok := model.RelinkEntry(model.Balances(ledger), meta.Relink, "", now)
	if !ok {
		return e, false
	}
	// The ledger is append-only: its length tells a later sweep from a racing twin.
	b, _ := json.Marshal(struct {
		N     int
		Moves []model.Allocation
	}{len(ledger), e.Allocations})
	sum := sha256.Sum256(b)
	e.ID = meta.RelinkID + "-" + hex.EncodeToString(sum[:4])
	return e, true
}

// noOpenTrades writes the 409 (listing them) or a 500 unless the party has no open trades.
func (h *handler) noOpenTrades(w http.ResponseWriter, r *http.Request, partyID string) bool {
	open := h.openTrades(w, r, partyID)
	if len(open) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "resolve the open trades first", "open_trades": open})
	}
	return open != nil && len(open) == 0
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

// createGame is "Create a Let's Roll game from this party" (32oq.5): lets-roll
// creates a game the GM runs with one character per stub character, and the
// stub is adopted into it, each character mapped to its copy. Players' characters
// are held for them in lets-roll until they join it, so they lose this party until
// then. Retry-safe: lets-roll replays the game for this party's id, and an
// interrupted link finishes as adopt's does.
func (h *handler) createGame(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	meta, err := h.cfg.Store.GetMeta(ctx, chi.URLParam(r, "gameID"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusConflict, errBody("this party is already a Let's Roll game"))
		return
	}
	if err != nil {
		internalError(w, r, "could not read the party", err)
		return
	}
	if meta.LetsRollGameID != "" { // linked, or a link to finish
		h.adoptInto(w, r, meta.LetsRollGameID, nil)
		return
	}
	// Fail before lets-roll makes a game the link would then refuse.
	if !h.noOpenTrades(w, r, meta.ID) {
		return
	}
	chars, err := h.cfg.Store.ListCharacters(ctx, meta.ID)
	if err != nil {
		internalError(w, r, "could not read the roster", err)
		return
	}
	in := letsroll.NewGame{Name: meta.Name, SourcePartyID: meta.ID, Characters: []letsroll.NewCharacter{}}
	for _, c := range chars {
		in.Characters = append(in.Characters, letsroll.NewCharacter{Name: c.Name, OwnerSub: c.OwnerSub, SourceCharacterID: c.ID})
	}
	game, err := h.cfg.LetsRoll.CreateGame(ctx, auth.RawToken(ctx), in)
	if err != nil {
		createFailed(w, r, meta.ID, err)
		return
	}
	h.adoptInto(w, r, strconv.Itoa(game.Game.ID), createdMap(chars, game))
}

// createdMap maps each stub character to the game character that echoes its id.
// ponytail: a replayed game (a retry) has the roster of the first try; a
// character added since isn't in it and stays here as an NPC.
func createdMap(chars []model.Character, game letsroll.CreatedGame) map[string]string {
	known := map[string]bool{}
	for _, c := range chars {
		known[c.ID] = true
	}
	m := map[string]string{}
	for _, c := range game.Characters {
		if known[c.SourceCharacterID] {
			m[c.SourceCharacterID] = strconv.Itoa(c.ID)
		}
	}
	return m
}

// createFailed writes lets-roll's refusal of a create-game call.
func createFailed(w http.ResponseWriter, r *http.Request, partyID string, err error) {
	var invalid *letsroll.InvalidError
	switch {
	case errors.As(err, &invalid):
		writeJSON(w, http.StatusBadRequest, errBody("Let's Roll refused the game: "+invalid.Message))
	case errors.Is(err, letsroll.ErrForbidden):
		// Also lets-roll refusing PT's own service token (scope, rotated secret).
		slog.WarnContext(r.Context(), "lets-roll refused create game", "party", partyID, "error", err)
		writeJSON(w, http.StatusForbidden, errBody("Let's Roll refused to create the game"))
	default:
		slog.ErrorContext(r.Context(), "lets-roll create game failed", "party", partyID, "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not reach Let's Roll"))
	}
}
