package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/ulid"
	"github.com/go-chi/chi/v5"
)

// Trades let party members move items + coins between owners. This is the only
// player-initiated write surface (everything else is GM-only), so it is gated with
// requireMember rather than requireGM.
//
// Per-character authZ (fcu0.2): the GM acts for any owner; a player only for
// their own characters, per lets-roll's roster. A player offers only from their
// own character (never POOL), accepts/declines only trades to it, and cancels
// only offers from it.

// createTrade records an offer to move items + coins from one owner to another.
// Validated at offer time against current state (items exist + owned by from; from
// can cover the coins), but nothing transfers until the recipient accepts.
// Idempotent by client_ulid — a replay returns the prior trade (200).
func (h *handler) createTrade(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	var in model.TradeInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	mine, ok := h.controls(w, r)
	if !ok {
		return
	}
	if !mine(in.From) {
		writeJSON(w, http.StatusForbidden, errBody(notYours{}.Error()))
		return
	}

	// Idempotent replay: a prior trade with this client_ulid wins.
	id := in.ClientULID
	if id != "" {
		if prior, found, err := h.cfg.Store.GetTrade(r.Context(), gameID, id); err != nil {
			internalError(w, r, "could not check for a prior trade", err)
			return
		} else if found {
			writeJSON(w, http.StatusOK, prior)
			return
		}
	} else {
		id = ulid.New()
	}

	// Offer-time validation: every item exists, is owned by `from` and has the qty.
	// A whole-item line is pinned to the lot's qty now, so a lot that shrinks before
	// accept (a partial trade or sale) makes the offer stale instead of quietly
	// delivering fewer.
	lines := make([]model.TradeItem, len(in.Items))
	ids := make([]string, len(in.Items))
	for i, l := range in.Items {
		lines[i], ids[i] = model.TradeItem{ID: l.ID}, l.ID
		if l.Qty != nil {
			lines[i].Qty = *l.Qty
		}
	}
	if code, err := h.checkItemsOwnedBy(r.Context(), gameID, lines, in.From); code == http.StatusInternalServerError {
		internalError(w, r, "could not load the offered items", err)
		return
	} else if err != nil {
		writeJSON(w, code, errBody(err.Error()))
		return
	}
	// ...and `from` can currently cover the coins.
	if !model.IsZeroCurrency(in.Coins) {
		ok, err := h.fromCanCover(r.Context(), gameID, in.From, in.Coins)
		if err != nil {
			internalError(w, r, "could not load the ledger", err)
			return
		}
		if !ok {
			writeJSON(w, http.StatusBadRequest, errBody("from cannot cover the offered coins"))
			return
		}
	}

	trade := model.Trade{
		ID:        id,
		From:      in.From,
		To:        in.To,
		ItemIDs:   ids,
		Items:     lines,
		Coins:     in.Coins,
		Status:    model.TradeOffered,
		Note:      in.Note,
		CreatedAt: time.Now().UTC(),
	}
	if err := h.cfg.Store.PutTrade(r.Context(), gameID, trade); err != nil {
		internalError(w, r, "could not save the trade", err)
		return
	}
	writeJSON(w, http.StatusCreated, trade)
}

// tradeNotOffered is apply's error for a trade that is no longer open.
type tradeNotOffered struct{ status string }

func (e tradeNotOffered) Error() string { return "trade is already " + e.status }

// tradeStale is apply's error for an offer the current state no longer backs.
type tradeStale struct{ reason string }

func (e tradeStale) Error() string { return "trade no longer valid: " + e.reason }

// notYours is the error for acting for an owner the caller doesn't control.
type notYours struct{}

func (notYours) Error() string { return "you can only act for your own characters" }

// controls reports which owners the caller may act for: any for the GM, else
// the caller's characters: a stub's from its local roster, a lets-roll party's
// from lets-roll's members list for the caller's user id. Fails closed: on a roster
// error it writes the response and returns ok=false.
func (h *handler) controls(w http.ResponseWriter, r *http.Request) (mine func(owner string) bool, ok bool) {
	if isGM(r.Context()) {
		return func(string) bool { return true }, true
	}
	acc := accessFrom(r.Context())
	if acc.stub {
		return func(owner string) bool { return acc.owned[owner] }, true
	}
	gameID := acc.gameID
	if gameID == "" { // a route that skipped resolveParty (tests seed the URL id only)
		gameID = chi.URLParam(r, "gameID")
	}
	members, err := h.cfg.LetsRoll.FetchMembers(r.Context(), auth.RawToken(r.Context()), gameID)
	if errors.Is(err, letsroll.ErrForbidden) {
		writeJSON(w, http.StatusForbidden, errBody("not a member of this campaign"))
		return nil, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "lets-roll roster fetch failed", "campaign", gameID, "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not verify your characters"))
		return nil, false
	}
	sub := auth.Subject(r.Context())
	own := map[string]bool{}
	for _, m := range members {
		if m.Is(sub) {
			own["CHARACTER#"+strconv.Itoa(m.CharacterID)] = true
		}
	}
	return func(owner string) bool { return own[owner] }, true
}

// acceptTrade transfers an offered trade's items + coins from `from` to `to`. It
// re-validates against current state (an item may have moved or coins been spent
// since the offer), so a stale offer fails with 409 instead of transferring. The
// items, the ledger entry and the accepted status are written in one transaction
// conditioned on what was read, so two racing accepts (or an accept and a
// cancel) can't both apply.
func (h *handler) acceptTrade(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gameID := chi.URLParam(r, "gameID")
	mine, ok := h.controls(w, r)
	if !ok {
		return
	}
	partial := false // a part-of-a-lot line: a lost race is retried, not failed (nwfu)
	h.writeResolved(w, r, func() bool { return partial }, func(t model.Trade, getItem func(string) (model.Item, error)) (store.Resolution, error) {
		fail := func(err error) (store.Resolution, error) { return store.Resolution{Trade: t}, err }
		if !mine(t.To) {
			return fail(notYours{})
		}
		if t.Status != model.TradeOffered {
			return fail(tradeNotOffered{t.Status})
		}
		// Genuine drift (item missing/moved, coins spent) is a 409; a store failure
		// must stay a 500 so a client treating 409 as "stale, don't retry" can't
		// abandon a valid trade over a transient blip.
		now := time.Now().UTC()
		note := "trade " + t.ID
		var items, created []model.Item
		for _, l := range t.Lines() {
			it, err := getItem(l.ID)
			if errors.Is(err, store.ErrNotFound) {
				return fail(tradeStale{fmt.Sprintf("item %s not found", l.ID)})
			}
			if err != nil {
				return fail(err)
			}
			if it.Owner != t.From {
				return fail(tradeStale{fmt.Sprintf("item %s is not owned by %s", l.ID, t.From)})
			}
			if l.Qty > it.Qty {
				return fail(tradeStale{model.ErrShort{ID: l.ID, Has: it.Qty, Want: l.Qty}.Error()})
			}
			if l.Qty > 0 && l.Qty < it.Qty {
				partial = true
				src, part, err := model.SplitItem(it, l.Qty, ulid.New(), t.To, note, now)
				if err != nil {
					return fail(err)
				}
				items, created = append(items, src), append(created, part)
				continue
			}
			updated, err := model.ApplyItemUpdate(it, model.ItemUpdate{Owner: &t.To, Note: &note}, now)
			if err != nil {
				return fail(err)
			}
			items = append(items, updated)
		}
		var entry *model.LedgerEntry
		if !model.IsZeroCurrency(t.Coins) {
			// The cover check reads the ledger outside the transaction; ResolveTrade's
			// per-owner trade version row makes a racing accept from the same owner
			// fail with 409 instead of overdrawing (zd14).
			ok, err := h.fromCanCover(ctx, gameID, t.From, t.Coins)
			if err != nil {
				return fail(err)
			}
			if !ok {
				return fail(tradeStale{"from cannot cover the coins"})
			}
			entry = &model.LedgerEntry{
				ID:    ulid.New(),
				Kind:  model.LedgerTrade,
				Coins: t.Coins,
				Allocations: []model.Allocation{
					{Owner: t.From, Coins: model.Neg(t.Coins)},
					{Owner: t.To, Coins: t.Coins},
				},
				Note: note,
				At:   now,
			}
		}
		t.Status = model.TradeAccepted
		t.ResolvedAt = &now
		return store.Resolution{Trade: t, Items: items, Created: created, Entry: entry}, nil
	})
}

// declineTrade / cancelTrade resolve an offered trade without transferring
// anything. Decline is the recipient's no; cancel is the offerer's withdrawal.
func (h *handler) declineTrade(w http.ResponseWriter, r *http.Request) {
	h.resolveTrade(w, r, model.TradeDeclined, func(t model.Trade) string { return t.To })
}

func (h *handler) cancelTrade(w http.ResponseWriter, r *http.Request) {
	h.resolveTrade(w, r, model.TradeCancelled, func(t model.Trade) string { return t.From })
}

// resolveTrade closes an offered trade with status; side names the owner the
// caller must control.
func (h *handler) resolveTrade(w http.ResponseWriter, r *http.Request, status string, side func(model.Trade) string) {
	mine, ok := h.controls(w, r)
	if !ok {
		return
	}
	h.writeResolved(w, r, nil, func(t model.Trade, _ func(string) (model.Item, error)) (store.Resolution, error) {
		if !mine(side(t)) {
			return store.Resolution{Trade: t}, notYours{}
		}
		if t.Status != model.TradeOffered {
			return store.Resolution{Trade: t}, tradeNotOffered{t.Status}
		}
		now := time.Now().UTC()
		t.Status = status
		t.ResolvedAt = &now
		return store.Resolution{Trade: t}, nil
	})
}

// writeResolved runs apply through store.ResolveTrade and writes the response:
// the resolved trade (200), 404 for an unknown trade, 409 for a trade no longer
// open or no longer valid, and 409 when a concurrent request resolved or changed
// it first (saying what it is now, when it can tell). When retry reports true
// after a lost race, the whole read-check-write runs again, up to resolveAttempts
// times, so a still-valid partial accept isn't failed by an unrelated change to
// its lot; apply re-checks owner and qty each time.
func (h *handler) writeResolved(w http.ResponseWriter, r *http.Request, retry func() bool,
	apply func(model.Trade, func(string) (model.Item, error)) (store.Resolution, error)) {
	gameID := chi.URLParam(r, "gameID")
	tradeID := chi.URLParam(r, "tradeID")
	trade, err := h.cfg.Store.ResolveTrade(r.Context(), gameID, tradeID, apply)
	for i := 1; i < resolveAttempts && errors.Is(err, store.ErrConflict) && retry != nil && retry(); i++ {
		trade, err = h.cfg.Store.ResolveTrade(r.Context(), gameID, tradeID, apply)
	}
	var notOffered tradeNotOffered
	var stale tradeStale
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, trade)
	case errors.As(err, new(notYours)):
		writeJSON(w, http.StatusForbidden, errBody(err.Error()))
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("trade not found"))
	case errors.As(err, &notOffered), errors.As(err, &stale):
		writeJSON(w, http.StatusConflict, errBody(err.Error()))
	case errors.Is(err, store.ErrConflict):
		if now, found, gerr := h.cfg.Store.GetTrade(r.Context(), gameID, tradeID); gerr == nil && found && now.Status != model.TradeOffered {
			writeJSON(w, http.StatusConflict, errBody("trade is already "+now.Status))
			return
		}
		writeJSON(w, http.StatusConflict, errBody("the trade or its items changed while resolving it; reload and retry"))
	default:
		internalError(w, r, "could not resolve the trade", err)
	}
}

// listTrades returns the party's trades. Open to any member; no masking needed.
func (h *handler) listTrades(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	trades, err := h.cfg.Store.ListTrades(r.Context(), gameID)
	if err != nil {
		internalError(w, r, "could not list trades", err)
		return
	}
	writeJSON(w, http.StatusOK, trades)
}

// resolveAttempts bounds writeResolved's retries of a partial accept.
const resolveAttempts = 3

// checkItemsOwnedBy confirms every line names an existing item currently owned by
// owner with at least the line's qty, and pins each whole-item line (qty 0) to the
// item's current qty, in place. Returns (404, err) if any item is missing,
// (400, err) if any is not owned by owner or is short, (500, err) on a store
// failure; (200, nil) when all check out.
func (h *handler) checkItemsOwnedBy(ctx context.Context, gameID string, lines []model.TradeItem, owner string) (int, error) {
	for i, l := range lines {
		id := l.ID
		it, err := h.cfg.Store.GetItem(ctx, gameID, id)
		if errors.Is(err, store.ErrNotFound) {
			return http.StatusNotFound, fmt.Errorf("item %s not found", id)
		}
		if err != nil {
			return http.StatusInternalServerError, fmt.Errorf("load item %s: %w", id, err)
		}
		if it.Owner != owner {
			return http.StatusBadRequest, fmt.Errorf("item %s is not owned by %s", id, owner)
		}
		if l.Qty > it.Qty {
			return http.StatusBadRequest, model.ErrShort{ID: id, Has: it.Qty, Want: l.Qty}
		}
		if l.Qty == 0 {
			lines[i].Qty = it.Qty // pin "whole" to what it is now
		}
	}
	return http.StatusOK, nil
}

// fromCanCover reports whether owner's current ledger balance covers coins under
// the party's coin rule (fungible by default; exact change per denomination).
func (h *handler) fromCanCover(ctx context.Context, gameID, owner string, coins model.Currency) (bool, error) {
	ledger, err := h.cfg.Store.ListLedger(ctx, gameID)
	if err != nil {
		return false, fmt.Errorf("load the ledger: %w", err)
	}
	party, err := h.partySettings(ctx, gameID)
	if err != nil {
		return false, err
	}
	return party.Covers(model.Balances(ledger)[owner], coins), nil
}
