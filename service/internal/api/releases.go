package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/ulid"
	core "github.com/awslabs/aws-lambda-go-api-proxy/core"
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
			writeJSON(w, http.StatusForbidden, errBody("only the GM can do this"))
			return
		}
		next.ServeHTTP(w, r.WithContext(withGM(r.Context(), true)))
	})
}

// requireReleaseAuth gates POST /releases. A release is authorized by EITHER the
// trusted encounter-builder-api service role (SigV4 caller identity, when
// configured) OR — the existing path — the campaign's GM OIDC bearer. Nothing
// else. The service path is disabled when ServiceReleaseRoleARN is empty, so an
// unconfigured deploy behaves exactly like requireGM.
//
// This route lives OUTSIDE the router's blanket bearer group (so the no-bearer
// service call isn't 401'd before its identity is checked), so on the GM
// fall-through this gate applies the OIDC bearer verifier itself.
func (h *handler) requireReleaseAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.cfg.ServiceReleaseRoleARN != "" &&
			IsServiceReleaseCaller(callerUserARN(r.Context()), h.cfg.ServiceReleaseRoleARN) {
			// Trusted service release: it is GM-authorized by identity; do NOT
			// verify a bearer or call lets-roll.
			next.ServeHTTP(w, r.WithContext(withGM(r.Context(), true)))
			return
		}
		// GM-bearer fall-through. In production cfg.Auth is the only verifier for
		// this route (it's outside the group), so verify the bearer here, then do
		// the GM membership check. Tests seed a verified token on the context and
		// leave cfg.Auth nil, so skip straight to the GM check in that case.
		gmGate := h.requireGM(next)
		if h.cfg.Auth != nil {
			h.cfg.Auth.Middleware(gmGate).ServeHTTP(w, r)
			return
		}
		gmGate.ServeHTTP(w, r)
	})
}

// callerUserARN returns the SigV4 caller's IAM user ARN that the Function URL's
// AWS_IAM authorizer puts on the APIGW-v2 request context, or "" when absent
// (local server, or no IAM authorizer — e.g. the GM-bearer path).
func callerUserARN(ctx context.Context) string {
	rc, ok := core.GetAPIGatewayV2ContextFromContext(ctx)
	if !ok || rc.Authorizer == nil || rc.Authorizer.IAM == nil {
		return ""
	}
	return rc.Authorizer.IAM.UserARN
}

// IsServiceReleaseCaller reports whether a SigV4 caller identity is EXACTLY the
// configured service role. A loose match would let any IAM principal inject loot,
// so it requires exact string equality on BOTH the account id AND the role name
// — no substring/prefix/contains matching, and malformed ARNs are rejected.
//
// configuredRoleARN is a role ARN:
//
//	arn:aws:iam::123:role/encounter-builder-api-production
//
// callerUserARN from a SigV4 assumed-role call is:
//
//	arn:aws:sts::123:assumed-role/encounter-builder-api-production/<session>
//
// A plain role ARN as the caller is also accepted (defensive), still exact-match.
func IsServiceReleaseCaller(callerUserARN, configuredRoleARN string) bool {
	if callerUserARN == "" || configuredRoleARN == "" {
		return false
	}
	wantAcct, wantRole, ok := parseConfiguredRoleARN(configuredRoleARN)
	if !ok {
		return false
	}
	gotAcct, gotRole, ok := parseCallerRoleName(callerUserARN)
	if !ok {
		return false
	}
	return wantAcct == gotAcct && wantRole == gotRole
}

// parseConfiguredRoleARN extracts (account, roleName) from an IAM role ARN:
// arn:aws:iam::<account>:role/<roleName>. The role name is everything after
// "role/" (a path, if any, is part of it). Both must be non-empty.
func parseConfiguredRoleARN(arn string) (account, role string, ok bool) {
	p := strings.Split(arn, ":")
	if len(p) != 6 || p[0] != "arn" {
		return "", "", false
	}
	account = p[4]
	role, found := strings.CutPrefix(p[5], "role/")
	if account == "" || !found || role == "" {
		return "", "", false
	}
	return account, role, true
}

// parseCallerRoleName extracts (account, roleName) from a SigV4 caller ARN. It
// accepts an STS assumed-role ARN (role name = the segment between "assumed-role/"
// and the next "/") or, defensively, a plain IAM role ARN. Anything else (e.g. a
// user ARN) is rejected.
func parseCallerRoleName(arn string) (account, role string, ok bool) {
	p := strings.Split(arn, ":")
	if len(p) != 6 || p[0] != "arn" {
		return "", "", false
	}
	account = p[4]
	if account == "" {
		return "", "", false
	}
	resource := p[5]
	if rest, found := strings.CutPrefix(resource, "assumed-role/"); found {
		// Require role/session form: role name is up to the next "/".
		name, session, hasSession := strings.Cut(rest, "/")
		if !hasSession || name == "" || session == "" {
			return "", "", false
		}
		return account, name, true
	}
	if name, found := strings.CutPrefix(resource, "role/"); found && name != "" {
		return account, name, true
	}
	return "", "", false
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

	// Idempotency + collision guard: look up ANY ledger entry at this id (a
	// release's id IS its client_ulid, sharing the LEDGER# namespace with currency
	// moves). A same-id release replays (200); a same-id NON-release entry is a
	// collision — a bare create here would OVERWRITE that append-only move row and
	// corrupt the balance, so reject it (409) instead. (5l2p)
	prior, found, err := h.cfg.Store.GetLedgerEntry(r.Context(), gameID, in.ClientULID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errBody("could not check for a prior release"))
		return
	}
	if found {
		if prior.Kind != model.LedgerRelease {
			writeJSON(w, http.StatusConflict, errBody("client_ulid collides with an existing non-release ledger entry"))
			return
		}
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
	if err := h.cfg.Store.PutLedger(r.Context(), gameID, entry); errors.Is(err, store.ErrConflict) {
		// Another request took this client_ulid after our check. A retry replays
		// it, or reports the collision.
		writeJSON(w, http.StatusConflict, errBody("a concurrent request used this client_ulid; retry"))
		return
	} else if err != nil {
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
