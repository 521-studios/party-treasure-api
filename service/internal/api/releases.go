package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/ulid"
	"github.com/go-chi/chi/v5"
)

// fetchGame asks lets-roll — as the caller, forwarding their bearer — whether
// they can see this campaign. Non-members get 403; an outage is a 502, never a
// silent allow. ok=false means a response was already written.
func (h *handler) fetchGame(w http.ResponseWriter, r *http.Request) (letsroll.Game, bool) {
	gameID := chi.URLParam(r, "gameID")
	if gameID == "" {
		writeJSON(w, http.StatusBadRequest, errBody("game id is required"))
		return letsroll.Game{}, false
	}
	bearer := auth.RawToken(r.Context())
	if bearer == "" { // shouldn't happen behind the auth middleware
		writeJSON(w, http.StatusUnauthorized, errBody("missing token"))
		return letsroll.Game{}, false
	}
	game, err := h.cfg.LetsRoll.FetchGame(r.Context(), bearer, gameID)
	if errors.Is(err, letsroll.ErrForbidden) {
		writeJSON(w, http.StatusForbidden, errBody("not a member of this campaign"))
		return letsroll.Game{}, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "lets-roll membership check failed", "campaign", gameID, "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not verify campaign membership"))
		return letsroll.Game{}, false
	}
	return game, true
}

// requireMember gates read routes: any campaign member (GM or player) may pass.
// It records the caller's GM status on the context so handlers can mask content.
func (h *handler) requireMember(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		game, ok := h.fetchGame(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, r.WithContext(withGM(r.Context(), game.AmGM)))
	})
}

// requireGM gates write routes: only the campaign's GM may pass.
func (h *handler) requireGM(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		game, ok := h.fetchGame(w, r)
		if !ok {
			return
		}
		if !game.AmGM {
			writeJSON(w, http.StatusForbidden, errBody("only the GM can release treasure"))
			return
		}
		next.ServeHTTP(w, r.WithContext(withGM(r.Context(), true)))
	})
}

// releaseResult / treasureResult are the response envelopes.
type releaseResult struct {
	Items  []model.Item      `json:"items"`
	Ledger model.LedgerEntry `json:"ledger"`
}

type treasureResult struct {
	Items    []model.Item              `json:"items"`
	Ledger   []model.LedgerEntry       `json:"ledger"`
	Balances map[string]model.Currency `json:"balances"`
}

// createRelease records loot handed to the party: one held, pool-owned Item per
// input plus one "release" ledger entry for the coins. Idempotent by client_ulid
// — a replay returns the prior result (200) instead of duplicating.
func (h *handler) createRelease(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	var in model.ReleaseInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.Validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}

	// Idempotent replay: a prior release with this client_ulid wins.
	prior, found, err := h.cfg.Store.FindReleaseByClientULID(r.Context(), gameID, in.ClientULID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not check for a prior release"))
		return
	}
	if found {
		items, err := h.resolveItems(r.Context(), gameID, prior.ItemIDs)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not load the prior release"))
			return
		}
		writeJSON(w, http.StatusOK, releaseResult{Items: items, Ledger: prior})
		return
	}

	salePct, ok := h.defaultSalePercent(w, r, gameID)
	if !ok {
		return
	}

	// ponytail: items are written before the ledger key that de-dupes them, so two
	// *concurrent* identical requests could both create items (sequential retries —
	// the real idempotency case — are covered). Close it with a conditional ledger
	// put (attribute_not_exists) if concurrent double-submits ever show up.
	now := time.Now().UTC()
	created := make([]model.Item, 0, len(in.Items))
	itemIDs := make([]string, 0, len(in.Items))
	for _, ii := range in.Items {
		it := model.Item{
			ID:          ulid.New(),
			Ref:         ii.Ref,
			Name:        ii.Name,
			Qty:         ii.Qty,
			Masked:      ii.Masked,
			MaskLabel:   ii.MaskLabel,
			IdentifyDC:  ii.IdentifyDC,
			Owner:       model.OwnerPool,
			SalePercent: salePct,
			SaleClass:   ii.SaleClass,
			Status:      model.StatusHeld,
			History:     []model.ItemEvent{{At: now, Kind: "released"}},
		}
		if err := it.Validate(); err != nil { // normalizes defaults incl. pure_treasure⇒100
			writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
			return
		}
		if err := h.cfg.Store.PutItem(r.Context(), gameID, it); err != nil {
			writeJSON(w, http.StatusInternalServerError, errBody("could not save released item"))
			return
		}
		created = append(created, it)
		itemIDs = append(itemIDs, it.ID)
	}

	entry := model.LedgerEntry{
		ID:      in.ClientULID, // the release's id IS its idempotency key
		Kind:    model.LedgerRelease,
		Coins:   in.Coins,
		At:      now,
		ItemIDs: itemIDs,
	}
	if err := h.cfg.Store.PutLedger(r.Context(), gameID, entry); err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not save the release ledger entry"))
		return
	}

	writeJSON(w, http.StatusCreated, releaseResult{Items: created, Ledger: entry})
}

// defaultSalePercent resolves the party's default sale percent for newly-released
// items, falling back to the PF2e half-price default when no settings exist.
func (h *handler) defaultSalePercent(w http.ResponseWriter, r *http.Request, gameID string) (int, bool) {
	party, err := h.cfg.Store.GetParty(r.Context(), gameID)
	if errors.Is(err, store.ErrNotFound) {
		return model.DefaultSalePercentFallback, true
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not load party settings"))
		return 0, false
	}
	return party.DefaultSalePercent, true
}

// resolveItems loads the current state of a release's created items (for an
// idempotent replay) from the party's item list.
func (h *handler) resolveItems(ctx context.Context, gameID string, ids []string) ([]model.Item, error) {
	out := make([]model.Item, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	all, err := h.cfg.Store.ListItems(ctx, gameID)
	if err != nil {
		return nil, err
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	for _, it := range all {
		if want[it.ID] {
			out = append(out, it)
		}
	}
	return out, nil
}

// getTreasure returns the party's items + ledger. A non-GM member sees each item
// through MaskItemFor, so masked-unidentified loot hides its identity.
func (h *handler) getTreasure(w http.ResponseWriter, r *http.Request) {
	gameID := chi.URLParam(r, "gameID")
	items, err := h.cfg.Store.ListItems(r.Context(), gameID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not list items"))
		return
	}
	ledger, err := h.cfg.Store.ListLedger(r.Context(), gameID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not list ledger"))
		return
	}
	gm := isGM(r.Context())
	view := make([]model.Item, len(items))
	for i, it := range items {
		view[i] = model.MaskItemFor(it, gm)
	}
	writeJSON(w, http.StatusOK, treasureResult{Items: view, Ledger: ledger, Balances: model.Balances(ledger)})
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)) // 1 MiB cap
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody("invalid JSON body: "+err.Error()))
		return false
	}
	return true
}
