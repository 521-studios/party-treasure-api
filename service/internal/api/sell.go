package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// sellResult is the sell response: the sold item and its sale ledger entry.
type sellResult struct {
	Item   model.Item        `json:"item"`
	Ledger model.LedgerEntry `json:"ledger"`
}

// sellItem marks an item sold and credits the coins to its owner, in one store
// transaction. GM-only. Idempotent by client_ulid: the sale entry's id is the
// client_ulid, so a replay returns the prior result instead of paying twice.
func (h *handler) sellItem(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	itemID := chi.URLParam(r, "itemID")
	var in model.SellInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}

	if h.replaySale(w, r, gameID, itemID, in.ClientULID) {
		return
	}

	party, err := h.partySettings(r.Context(), gameID)
	if err != nil {
		internalError(w, r, "could not load party settings", err)
		return
	}
	now := time.Now().UTC()
	item, entry, err := h.cfg.Store.SellItem(r.Context(), gameID, itemID, func(it model.Item) (model.Item, model.LedgerEntry, error) {
		return model.ApplySale(it, in, now, party.SaleCredit(it.Owner))
	})
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, sellResult{Item: item, Ledger: entry})
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("item not found"))
	case errors.Is(err, model.ErrAlreadySold):
		writeJSON(w, http.StatusConflict, errBody(err.Error()))
	case errors.Is(err, store.ErrConflict):
		// A same-id request that won the race is a replay. Anything else changed
		// the item underneath us; the client should reload and retry.
		if !h.replaySale(w, r, gameID, itemID, in.ClientULID) {
			writeJSON(w, http.StatusConflict, errBody("the item changed while selling it; reload and retry"))
		}
	default:
		internalError(w, r, "could not sell the item", err)
	}
}

// replaySale writes the response for a client_ulid that is already a ledger entry
// and reports whether it did. A prior sale of this item replays (200). Any other
// entry at that id is a collision (409): replaying it would silently drop this
// sale.
func (h *handler) replaySale(w http.ResponseWriter, r *http.Request, gameID, itemID, id string) bool {
	prior, found, err := h.cfg.Store.GetLedgerEntry(r.Context(), gameID, id)
	if err != nil {
		internalError(w, r, "could not check for a prior sale", err)
		return true
	}
	if !found {
		return false
	}
	if prior.Kind != model.LedgerSale || len(prior.ItemIDs) != 1 || prior.ItemIDs[0] != itemID {
		writeJSON(w, http.StatusConflict, errBody("client_ulid collides with an existing ledger entry"))
		return true
	}
	it, err := h.cfg.Store.GetItem(r.Context(), gameID, itemID)
	if err != nil {
		internalError(w, r, "could not load the sold item", err)
		return true
	}
	writeJSON(w, http.StatusOK, sellResult{Item: it, Ledger: prior})
	return true
}
