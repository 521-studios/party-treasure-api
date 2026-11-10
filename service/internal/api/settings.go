package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/go-chi/chi/v5"
)

// partySettings returns a party's effective settings: what its GM saved, with
// defaults for anything unsaved (model.DefaultParty when nothing is).
func (h *handler) partySettings(ctx context.Context, gameID string) (model.Party, error) {
	p, err := h.cfg.Store.GetParty(ctx, gameID)
	if errors.Is(err, store.ErrNotFound) {
		return model.DefaultParty(gameID), nil
	}
	if err != nil {
		return model.Party{}, err
	}
	return p.Effective(), nil
}

// getSettings returns the party's effective settings. Any member.
func (h *handler) getSettings(w http.ResponseWriter, r *http.Request) {
	p, err := h.partySettings(r.Context(), chi.URLParam(r, "gameID"))
	if err != nil {
		internalError(w, r, "could not load party settings", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// updateSettings changes only the fields sent (default_sale_percent 0..100,
// sale_proceeds owner|pool) and returns the effective settings. GM only. A
// concurrent settings edit is a 409, not a silent overwrite.
func (h *handler) updateSettings(w http.ResponseWriter, r *http.Request) {
	var up model.PartyUpdate
	if !decodeBody(w, r, &up) {
		return
	}
	var invalid error // ApplyPartyUpdate's rejection: the request's fault, a 400
	p, err := h.cfg.Store.UpdateParty(r.Context(), chi.URLParam(r, "gameID"), func(p model.Party) (model.Party, error) {
		out, err := model.ApplyPartyUpdate(p, up)
		invalid = err
		return out, err
	})
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, p)
	case invalid != nil:
		writeJSON(w, http.StatusBadRequest, errBody(invalid.Error()))
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("the settings changed while saving them; reload and retry"))
	default:
		internalError(w, r, "could not save party settings", err)
	}
}
