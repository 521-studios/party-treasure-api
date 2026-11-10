package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/ulid"
	"github.com/go-chi/chi/v5"
)

// createLedgerEntry records a currency move (assign/split/adjust) as an
// append-only ledger entry with server-built signed allocations. GM-only. The
// server builds the allocations from the operation, so the web never duplicates
// split math. release/sale are created elsewhere, not via this endpoint.
func (h *handler) createLedgerEntry(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	var in model.LedgerInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}

	// A client-supplied id makes the move idempotent: a retry with the same id
	// returns the prior entry (200) rather than moving money a second time. No id
	// → a fresh server ulid and a plain create.
	id := in.ClientULID
	if id != "" {
		if h.replayMove(w, r, gameID, id) {
			return
		}
	} else {
		id = ulid.New()
	}

	entry := model.BuildLedgerEntry(in, id, time.Now().UTC())
	err := h.cfg.Store.PutLedger(r.Context(), gameID, entry)
	if errors.Is(err, store.ErrConflict) && h.replayMove(w, r, gameID, id) {
		return // a same-id request won the race; answer as its replay
	}
	if err != nil {
		internalError(w, r, "could not save the ledger entry", err)
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

// replayMove writes the response for a client_ulid that is already a ledger
// entry and reports whether it did. A prior move replays (200). Releases and
// sales share the LEDGER# namespace, and each one's id IS its client_ulid, so a
// move whose id hits one is a collision (409): replaying it would silently
// discard this move. (5l2p)
func (h *handler) replayMove(w http.ResponseWriter, r *http.Request, gameID, id string) bool {
	prior, found, err := h.cfg.Store.GetLedgerEntry(r.Context(), gameID, id)
	if err != nil {
		internalError(w, r, "could not check for a prior entry", err)
		return true
	}
	if !found {
		return false
	}
	if prior.Kind == model.LedgerRelease || prior.Kind == model.LedgerSale {
		writeJSON(w, http.StatusConflict, errBody("client_ulid collides with an existing "+prior.Kind+" entry"))
		return true
	}
	writeJSON(w, http.StatusOK, prior)
	return true
}
