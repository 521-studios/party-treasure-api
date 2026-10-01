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
	entry := model.BuildLedgerEntry(in, ulid.New(), time.Now().UTC())
	if err := h.cfg.Store.PutLedger(r.Context(), gameID, entry); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save the ledger entry"))
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}
