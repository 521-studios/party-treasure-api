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

// partyAccess is what the caller may do in a party, resolved once per request.
type partyAccess struct {
	gm        bool
	name      string
	stub      bool            // PT holds the roster (no lets-roll game)
	owned     map[string]bool // stub: the CHARACTER#<id> owners the caller plays
	gameID    string          // lets-roll: the game to ask about membership
	adopted   bool            // a former stub: lets-roll's roster, plus its local rows (NPCs, old names)
	relinking bool            // adopted, but its move into the game hasn't finished
}

type accessCtxKey struct{}

func accessFrom(ctx context.Context) partyAccess {
	a, _ := ctx.Value(accessCtxKey{}).(partyAccess)
	return a
}

// resolveParty works out the caller's standing in the party named by the URL. A
// stub (a META with no lets-roll game) answers from its own META and roster. A
// linked party, or a legacy one with no META (its id is the game id), asks
// the game source (membership-service or lets-roll) about the caller. Non-members get 403; an
// outage is a 502, never a silent allow. ok=false means a response was written.
func (h *handler) resolveParty(w http.ResponseWriter, r *http.Request) (partyAccess, bool) {
	ctx := r.Context()
	partyID := chi.URLParam(r, "gameID")
	if partyID == "" {
		writeJSON(w, http.StatusBadRequest, errBody("party id is required"))
		return partyAccess{}, false
	}
	sub := auth.Subject(ctx)
	meta, err := h.cfg.Store.GetMeta(ctx, partyID)
	gameID := partyID
	switch {
	case err == nil && meta.LetsRollGameID == "":
		chars, err := h.cfg.Store.ListCharacters(ctx, partyID)
		if err != nil {
			internalError(w, r, "could not read the party", err)
			return partyAccess{}, false
		}
		a := partyAccess{gm: sub != "" && meta.GMSub == sub, name: meta.Name, stub: true, owned: map[string]bool{}}
		for _, c := range chars {
			if sub != "" && c.OwnerSub == sub {
				a.owned[c.Owner()] = true
			}
		}
		if !a.gm && len(a.owned) == 0 {
			writeJSON(w, http.StatusForbidden, errBody("not a member of this party"))
			return partyAccess{}, false
		}
		return a, true
	case err == nil:
		gameID = meta.LetsRollGameID
	case !errors.Is(err, store.ErrNotFound):
		internalError(w, r, "could not read the party", err)
		return partyAccess{}, false
	case !gameIDRe.MatchString(partyID): // no party here, and not a game id lets-roll can answer for
		writeJSON(w, http.StatusNotFound, errBody("no such party"))
		return partyAccess{}, false
	}
	u := caller(ctx)
	if u.Bearer == "" { // shouldn't happen behind the auth middleware
		writeJSON(w, http.StatusUnauthorized, errBody("missing token"))
		return partyAccess{}, false
	}
	game, err := h.games().FetchGame(ctx, u, gameID)
	if errors.Is(err, letsroll.ErrForbidden) {
		writeJSON(w, http.StatusForbidden, errBody("not a member of this campaign"))
		return partyAccess{}, false
	}
	if err != nil {
		slog.ErrorContext(ctx, "membership check failed", "campaign", gameID, "error", err)
		writeJSON(w, http.StatusBadGateway, errBody("could not verify campaign membership"))
		return partyAccess{}, false
	}
	if meta.Name != "" {
		game.Name = meta.Name
	}
	return partyAccess{gm: game.AmGM, name: game.Name, gameID: gameID, adopted: meta.LetsRollGameID != "", relinking: meta.Relinking}, true
}

func withAccess(ctx context.Context, a partyAccess) context.Context {
	return context.WithValue(withGM(ctx, a.gm), accessCtxKey{}, a)
}

// requireMember gates read routes: any party member (GM or player) may pass.
// It records the caller's standing on the context so handlers can mask content.
func (h *handler) requireMember(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := h.resolveParty(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, r.WithContext(withAccess(r.Context(), a)))
	})
}

// requireGM gates write routes: only the party's GM may pass.
func (h *handler) requireGM(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := h.resolveParty(w, r)
		if !ok {
			return
		}
		if !a.gm {
			writeJSON(w, http.StatusForbidden, errBody("only the GM can do this"))
			return
		}
		next.ServeHTTP(w, r.WithContext(withAccess(r.Context(), a)))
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
			// verify a bearer or call lets-roll. It still never reaches a deleted
			// party (5c66), which resolveParty would 404 on the bearer path.
			if h.isDeletedParty(w, r) {
				return
			}
			next.ServeHTTP(w, r.WithContext(withGM(r.Context(), true)))
			return
		}
		// GM-bearer fall-through. In production cfg.Auth is the only verifier for
		// this route (it's outside the group), so verify the bearer here, then do
		// the GM membership check. Tests seed a verified token on the context and
		// leave cfg.Auth nil, so skip straight to the GM check in that case.
		gmGate := requireOpen(h.requireGM(next))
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

	if h.replayRelease(w, r, gameID, in.ClientULID) {
		return
	}

	salePct, ok := h.defaultSalePercent(w, r, gameID)
	if !ok {
		return
	}

	now := time.Now().UTC()
	created := make([]model.Item, 0, len(in.Items))
	itemIDs := make([]string, 0, len(in.Items))
	for _, ii := range in.Items {
		it := model.Item{
			ID:          ulid.New(),
			Ref:         ii.Ref,
			Variant:     ii.Variant,
			Name:        ii.Name,
			Qty:         ii.Qty,
			Masked:      ii.Masked,
			MaskLabel:   ii.MaskLabel,
			IdentifyDC:  ii.IdentifyDC,
			Owner:       model.OwnerPool,
			SalePercent: salePct,
			SaleClass:   ii.SaleClass,
			ValueCp:     ii.ValueCp,
			Status:      model.StatusHeld,
			History:     []model.ItemEvent{{At: now, Kind: "released"}},
		}
		if err := it.Validate(); err != nil { // normalizes defaults incl. pure_treasure⇒100
			writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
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
	switch err := h.cfg.Store.CreateRelease(r.Context(), gameID, created, entry); {
	case errors.Is(err, store.ErrConflict):
		// Another request took this client_ulid after our check, and nothing of
		// ours was written. The same release replays; anything else collides.
		if !h.replayRelease(w, r, gameID, in.ClientULID) {
			writeJSON(w, http.StatusConflict, errBody("a concurrent request used this client_ulid; retry"))
		}
		return
	case err != nil:
		internalError(w, r, "could not save the release", err)
		return
	}

	writeJSON(w, http.StatusCreated, releaseResult{Items: created, Ledger: entry})
}

// replayRelease writes the response for a client_ulid that is already a ledger
// entry and reports whether it did. A prior release replays (200). Any other entry
// at that id is a collision (409): a release shares the LEDGER# namespace with
// currency moves and sales, and must not stand in for one. (5l2p)
func (h *handler) replayRelease(w http.ResponseWriter, r *http.Request, gameID, id string) bool {
	prior, found, err := h.cfg.Store.GetLedgerEntry(r.Context(), gameID, id)
	if err != nil {
		internalError(w, r, "could not check for a prior release", err)
		return true
	}
	if !found {
		return false
	}
	if prior.Kind != model.LedgerRelease {
		writeJSON(w, http.StatusConflict, errBody("client_ulid collides with an existing non-release ledger entry"))
		return true
	}
	items, err := h.resolveItems(r.Context(), gameID, prior.ItemIDs)
	if err != nil {
		internalError(w, r, "could not load the prior release", err)
		return true
	}
	writeJSON(w, http.StatusOK, releaseResult{Items: items, Ledger: prior})
	return true
}

// defaultSalePercent resolves the party's default sale percent for newly-released
// items (the PF2e half-price default when no settings are saved).
func (h *handler) defaultSalePercent(w http.ResponseWriter, r *http.Request, gameID string) (int, bool) {
	party, err := h.partySettings(r.Context(), gameID)
	if err != nil {
		internalError(w, r, "could not load party settings", err)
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
		internalError(w, r, "could not list items", err)
		return
	}
	ledger, err := h.cfg.Store.ListLedger(r.Context(), gameID)
	if err != nil {
		internalError(w, r, "could not list ledger", err)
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

// isDeletedParty writes the 404 (or a 500) and reports true when {gameID} is a
// deleted stub. A legacy party has no META and isn't one.
func (h *handler) isDeletedParty(w http.ResponseWriter, r *http.Request) bool {
	m, err := h.cfg.Store.GetMetaIncludingDeleted(r.Context(), chi.URLParam(r, "gameID"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return false
	case err != nil:
		internalError(w, r, "could not read the party", err)
		return true
	case m.DeletedAt != nil:
		writeJSON(w, http.StatusNotFound, errBody("no such party"))
		return true
	}
	return false
}
