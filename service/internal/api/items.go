package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// updateItem applies a lifecycle PATCH to one held item: assign/for_sale/status/
// identify changes, each recorded as append-only history. GM-only, like releases.
func (h *handler) updateItem(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	itemID := chi.URLParam(r, "itemID")

	var up model.ItemUpdate
	if !decodeBody(w, r, &up) {
		return
	}

	it, err := h.cfg.Store.GetItem(r.Context(), gameID, itemID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("item not found"))
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not load the item"))
		return
	}

	updated, err := model.ApplyItemUpdate(it, up, time.Now().UTC())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}

	if err := h.cfg.Store.PutItem(r.Context(), gameID, updated); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save the item"))
		return
	}

	writeJSON(w, http.StatusOK, updated)
}
