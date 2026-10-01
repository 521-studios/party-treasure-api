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

// acceptTrade transfers an offered trade's items + coins from `from` to `to`. It
// re-validates against current state (an item may have moved or coins been spent
// since the offer), so a stale offer fails with 409 instead of transferring.
func (h *handler) acceptTrade(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	tradeID := chi.URLParam(r, "tradeID")

	trade, found, err := h.cfg.Store.GetTrade(r.Context(), gameID, tradeID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not load the trade"))
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, errBody("trade not found"))
		return
	}
	if trade.Status != model.TradeOffered {
		writeJSON(w, http.StatusConflict, errBody("trade is already "+trade.Status))
		return
	}

	// Re-validate: items must still exist and be owned by `from`; `from` must still
	// cover the coins. Genuine drift (item missing/moved) is a 409; a store failure
	// must stay a 500 so a client treating 409 as "stale, don't retry" can't abandon
	// a valid trade over a transient blip.
	if code, err := h.checkItemsOwnedBy(r.Context(), gameID, trade.ItemIDs, trade.From); err != nil {
		if code == http.StatusInternalServerError {
			writeJSON(w, code, errBody(err.Error()))
			return
		}
		writeJSON(w, http.StatusConflict, errBody("trade no longer valid: "+err.Error()))
		return
	}
	if !model.IsZeroCurrency(trade.Coins) {
		ok, code, err := h.fromCanCover(r.Context(), gameID, trade.From, trade.Coins)
		if err != nil {
			writeJSON(w, code, errBody(err.Error()))
			return
		}
		if !ok {
			writeJSON(w, http.StatusConflict, errBody("trade no longer valid: from cannot cover the coins"))
			return
		}
	}

	// ponytail: non-atomic apply (items, then ledger, then the trade status) — mirrors
	// the release handler's pragmatic ordering. A crash mid-apply leaves a partial
	// transfer with the trade still "offered"; acceptable at a GM-run table, and a
	// re-accept is blocked only once the status flips. A DynamoDB TransactWriteItems
	// would close it if trades ever run unsupervised.
	now := time.Now().UTC()
	note := "trade " + trade.ID
	for _, itemID := range trade.ItemIDs {
		it, err := h.cfg.Store.GetItem(r.Context(), gameID, itemID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not load a traded item"))
			return
		}
		updated, err := model.ApplyItemUpdate(it, model.ItemUpdate{Owner: &trade.To, Note: &note}, now)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not reassign a traded item"))
			return
		}
		if err := h.cfg.Store.PutItem(r.Context(), gameID, updated); err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not save a traded item"))
			return
		}
	}

	if !model.IsZeroCurrency(trade.Coins) {
		entry := model.LedgerEntry{
			ID:    ulid.New(),
			Kind:  model.LedgerTrade,
			Coins: trade.Coins,
			Allocations: []model.Allocation{
				{Owner: trade.From, Coins: model.Neg(trade.Coins)},
				{Owner: trade.To, Coins: trade.Coins},
			},
			Note: note,
			At:   now,
		}
		if err := h.cfg.Store.PutLedger(r.Context(), gameID, entry); err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not save the trade ledger entry"))
			return
		}
	}

	trade.Status = model.TradeAccepted
	trade.ResolvedAt = &now
	if err := h.cfg.Store.PutTrade(r.Context(), gameID, trade); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save the accepted trade"))
		return
	}
	writeJSON(w, http.StatusOK, trade)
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
	gameID := chi.URLParam(r, "gameID")
	tradeID := chi.URLParam(r, "tradeID")

	trade, found, err := h.cfg.Store.GetTrade(r.Context(), gameID, tradeID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not load the trade"))
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, errBody("trade not found"))
		return
	}
	if trade.Status != model.TradeOffered {
		writeJSON(w, http.StatusConflict, errBody("trade is already "+trade.Status))
		return
	}

	now := time.Now().UTC()
	trade.Status = status
	trade.ResolvedAt = &now
	if err := h.cfg.Store.PutTrade(r.Context(), gameID, trade); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save the trade"))
		return
	}
	writeJSON(w, http.StatusOK, trade)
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
