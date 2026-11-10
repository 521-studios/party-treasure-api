package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/ulid"
	"github.com/go-chi/chi/v5"
)

// Trades let party members move items + coins between owners. This is the only
// player-initiated write surface (everything else is GM-only), so it is gated with
// requireMember rather than requireGM.
//
// ponytail: TRUST MODEL — party-treasure-api has no user→character mapping yet, so
// a trade handler does NOT verify the caller actually controls the claimed `from`
// owner. It trusts the claimed from/to within a cooperative, GM-run party (balances
// are already member-visible, and a GM presides over the table). Per-character
// authz is a future slice; do not infer it from the bearer here.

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

	// Idempotent replay: a prior trade with this client_ulid wins.
	id := in.ClientULID
	if id != "" {
		if prior, found, err := h.cfg.Store.GetTrade(r.Context(), gameID, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not check for a prior trade"))
			return
		} else if found {
			writeJSON(w, http.StatusOK, prior)
			return
		}
	} else {
		id = ulid.New()
	}

	// Offer-time validation: every item exists and is owned by `from`.
	if code, err := h.checkItemsOwnedBy(r.Context(), gameID, in.ItemIDs, in.From); err != nil {
		writeJSON(w, code, errBody(err.Error()))
		return
	}
	// ...and `from` can currently cover the coins.
	if !model.IsZeroCurrency(in.Coins) {
		ok, code, err := h.fromCanCover(r.Context(), gameID, in.From, in.Coins)
		if err != nil {
			writeJSON(w, code, errBody(err.Error()))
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
		ItemIDs:   in.ItemIDs,
		Coins:     in.Coins,
		Status:    model.TradeOffered,
		Note:      in.Note,
		CreatedAt: time.Now().UTC(),
	}
	if err := h.cfg.Store.PutTrade(r.Context(), gameID, trade); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save the trade"))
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

// acceptTrade transfers an offered trade's items + coins from `from` to `to`. It
// re-validates against current state (an item may have moved or coins been spent
// since the offer), so a stale offer fails with 409 instead of transferring. The
// items, the ledger entry and the accepted status are written in one transaction
// conditioned on what was read, so two racing accepts (or an accept and a
// cancel) can't both apply.
func (h *handler) acceptTrade(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	gameID := chi.URLParam(r, "gameID")
	h.writeResolved(w, r, func(t model.Trade, getItem func(string) (model.Item, error)) (model.Trade, []model.Item, *model.LedgerEntry, error) {
		if t.Status != model.TradeOffered {
			return t, nil, nil, tradeNotOffered{t.Status}
		}
		// Genuine drift (item missing/moved, coins spent) is a 409; a store failure
		// must stay a 500 so a client treating 409 as "stale, don't retry" can't
		// abandon a valid trade over a transient blip.
		now := time.Now().UTC()
		note := "trade " + t.ID
		items := make([]model.Item, 0, len(t.ItemIDs))
		for _, id := range t.ItemIDs {
			it, err := getItem(id)
			if errors.Is(err, store.ErrNotFound) {
				return t, nil, nil, tradeStale{fmt.Sprintf("item %s not found", id)}
			}
			if err != nil {
				return t, nil, nil, err
			}
			if it.Owner != t.From {
				return t, nil, nil, tradeStale{fmt.Sprintf("item %s is not owned by %s", id, t.From)}
			}
			updated, err := model.ApplyItemUpdate(it, model.ItemUpdate{Owner: &t.To, Note: &note}, now)
			if err != nil {
				return t, nil, nil, err
			}
			items = append(items, updated)
		}
		var entry *model.LedgerEntry
		if !model.IsZeroCurrency(t.Coins) {
			// ponytail: the cover check reads the ledger outside the transaction, so
			// two different trades from one owner accepted at once can overdraw it
			// (balances may already go negative via adjust). Guard per-owner if that
			// ever matters.
			ok, _, err := h.fromCanCover(ctx, gameID, t.From, t.Coins)
			if err != nil {
				return t, nil, nil, err
			}
			if !ok {
				return t, nil, nil, tradeStale{"from cannot cover the coins"}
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
		return t, items, entry, nil
	})
}

// declineTrade / cancelTrade resolve an offered trade without transferring
// anything. Decline is the recipient's no; cancel is the offerer's withdrawal —
// same effect here (no user→character mapping to distinguish the two callers yet).
func (h *handler) declineTrade(w http.ResponseWriter, r *http.Request) {
	h.resolveTrade(w, r, model.TradeDeclined)
}

func (h *handler) cancelTrade(w http.ResponseWriter, r *http.Request) {
	h.resolveTrade(w, r, model.TradeCancelled)
}

func (h *handler) resolveTrade(w http.ResponseWriter, r *http.Request, status string) {
	h.writeResolved(w, r, func(t model.Trade, _ func(string) (model.Item, error)) (model.Trade, []model.Item, *model.LedgerEntry, error) {
		if t.Status != model.TradeOffered {
			return t, nil, nil, tradeNotOffered{t.Status}
		}
		now := time.Now().UTC()
		t.Status = status
		t.ResolvedAt = &now
		return t, nil, nil, nil
	})
}

// writeResolved runs apply through store.ResolveTrade and writes the response:
// the resolved trade (200), 404 for an unknown trade, 409 for a trade no longer
// open or no longer valid, and 409 when a concurrent request resolved or changed
// it first (saying what it is now, when it can tell).
func (h *handler) writeResolved(w http.ResponseWriter, r *http.Request,
	apply func(model.Trade, func(string) (model.Item, error)) (model.Trade, []model.Item, *model.LedgerEntry, error)) {
	gameID := chi.URLParam(r, "gameID")
	tradeID := chi.URLParam(r, "tradeID")
	trade, err := h.cfg.Store.ResolveTrade(r.Context(), gameID, tradeID, apply)
	var notOffered tradeNotOffered
	var stale tradeStale
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, trade)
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
		writeJSON(w, http.StatusInternalServerError, errBody("could not list trades"))
		return
	}
	writeJSON(w, http.StatusOK, trades)
}

// checkItemsOwnedBy confirms every id names an existing item currently owned by
// owner. Returns (404, err) if any item is missing, (400, err) if any is not owned
// by owner, (500, err) on a store failure; (200, nil) when all check out.
func (h *handler) checkItemsOwnedBy(ctx context.Context, gameID string, itemIDs []string, owner string) (int, error) {
	for _, id := range itemIDs {
		it, err := h.cfg.Store.GetItem(ctx, gameID, id)
		if errors.Is(err, store.ErrNotFound) {
			return http.StatusNotFound, fmt.Errorf("item %s not found", id)
		}
		if err != nil {
			return http.StatusInternalServerError, fmt.Errorf("could not load item %s", id)
		}
		if it.Owner != owner {
			return http.StatusBadRequest, fmt.Errorf("item %s is not owned by %s", id, owner)
		}
	}
	return http.StatusOK, nil
}

// fromCanCover reports whether owner's current ledger balance covers coins.
func (h *handler) fromCanCover(ctx context.Context, gameID, owner string, coins model.Currency) (bool, int, error) {
	ledger, err := h.cfg.Store.ListLedger(ctx, gameID)
	if err != nil {
		return false, http.StatusInternalServerError, fmt.Errorf("could not load the ledger")
	}
	return model.CanCover(model.Balances(ledger)[owner], coins), http.StatusOK, nil
}
