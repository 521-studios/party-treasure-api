package api

import (
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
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
		if prior, found, err := h.cfg.Store.GetLedgerEntry(r.Context(), gameID, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not check for a prior entry"))
			return
		} else if found {
			// Releases and sales share the LEDGER# namespace, and each one's id IS its
			// client_ulid. A move whose client_ulid hits one must NOT replay-and-drop
			// (it would silently discard this move), so reject the collision. (5l2p)
			if prior.Kind == model.LedgerRelease || prior.Kind == model.LedgerSale {
				writeJSON(w, http.StatusConflict, errBody("client_ulid collides with an existing "+prior.Kind+" entry"))
				return
			}
			writeJSON(w, http.StatusOK, prior)
			return
		}
	} else {
		id = ulid.New()
	}

	entry := model.BuildLedgerEntry(in, id, time.Now().UTC())
	if err := h.cfg.Store.PutLedger(r.Context(), gameID, entry); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save the ledger entry"))
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}
