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

	var invalid error // ApplyItemUpdate's rejection: the request's fault, a 400
	updated, err := h.cfg.Store.UpdateItem(r.Context(), gameID, itemID, func(it model.Item) (model.Item, error) {
		out, err := model.ApplyItemUpdate(it, up, time.Now().UTC())
		invalid = err
		return out, err
	})
	switch {
	case err == nil:
	case invalid != nil:
		writeJSON(w, http.StatusBadRequest, errBody(invalid.Error()))
		return
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("item not found"))
		return
	case errors.Is(err, store.ErrConflict):
		// A trade, sale or other edit changed the item after we read it; saving
		// now would undo that change.
		writeJSON(w, http.StatusConflict, errBody("the item changed while saving it; reload and retry"))
		return
	default:
		internalError(w, r, "could not save the item", err)
		return
	}

	writeJSON(w, http.StatusOK, updated)
}
