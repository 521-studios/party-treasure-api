package api

// Party Treasure while it's closed to strangers (521-architect admin-app.md §3,
// 04mpl.8): a user's token lists the apps they can see, and without this one every
// route is a 403 not_open. Two ways in, each ending in one call to auth-service: a
// party's invite link (invites.go), and being a player in a Let's Roll game that
// uses Party Treasure.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/invited"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/go-chi/chi/v5"
)

const appName = "party-treasure"

// Inviter lets sub into the app because by invited them: invited.Client.
type Inviter interface {
	Invite(ctx context.Context, sub, by string) error
}

func hasApp(ctx context.Context) bool { return auth.AccessFrom(ctx).Has(appName) }

func writeNotOpen(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "not_open", "app": appName})
}

// requireOpen refuses a user whose token doesn't list this app.
func requireOpen(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hasApp(r.Context()) {
			writeNotOpen(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// letIn lets in a caller who lacks the app and is claiming charID ("" = making their
// own) through party's link. It comes before the claim: if it fails, the link and the
// character are still there to try again with. A character they can't have is refused
// first, so it doesn't use up one of the GM's invites. false means a response was
// written. Nobody gets in from a script, or while someone acts as them.
func (h *handler) letIn(w http.ResponseWriter, r *http.Request, party model.PartyMeta, charID string) bool {
	ctx, cancel := context.WithTimeout(r.Context(), accessTimeout)
	defer cancel()
	if !auth.AccessFrom(ctx).OwnPage {
		writeNotOpen(w)
		return false
	}
	sub := auth.Subject(ctx)
	if charID != "" {
		if _, _, err := h.cfg.Store.Claimable(ctx, party.ID, charID, sub); writeClaimError(w, r, err) {
			return false
		}
	}
	err := h.cfg.Invited.Invite(ctx, sub, party.GMSub)
	var no *invited.Refused
	switch {
	case err == nil:
		return true
	case errors.As(err, &no):
		slog.InfoContext(ctx, "invite refused", "reason", no.Reason)
		writeJSON(w, http.StatusForbidden, errBody("invite_refused"))
	default:
		slog.ErrorContext(ctx, "invite call failed", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, errBody("invite_failed"))
	}
	return false
}

// accessTimeout leaves the answer time to get out before the Lambda's 30 s.
const accessTimeout = 20 * time.Second

// postAccess is what the page asks before it says "isn't open to your account yet":
// is the caller a player in a Let's Roll game that uses Party Treasure? If so they're
// let in, invited by its GM. {"access": "yes" | "no" | "refused"}, about the caller
// only; every no is the same. A 503 means not known: could_not_check, or invite_failed.
func (h *handler) postAccess(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), accessTimeout)
	defer cancel()
	answer := func(a string) { writeJSON(w, http.StatusOK, map[string]string{"access": a}) }
	if hasApp(ctx) {
		answer("yes")
		return
	}
	if !auth.AccessFrom(ctx).OwnPage {
		answer("no")
		return
	}
	access, code, err := h.letInByGame(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "access check failed", "code", code, "error", err)
		writeJSON(w, http.StatusServiceUnavailable, errBody(code))
		return
	}
	answer(access)
}

// letInByGame is postAccess's answer, or what failed and why. A GM who can't let the
// caller in doesn't stop another game's GM from doing it.
func (h *handler) letInByGame(ctx context.Context) (access, code string, err error) {
	u := caller(ctx)
	games, err := h.games().ListGames(ctx, u) // unarchived only
	if err != nil {
		return "", "could_not_check", err
	}
	access = "no"
	asked := map[string]bool{}
	for _, g := range games {
		gm, err := h.gameInviter(ctx, u, g)
		if err != nil {
			return "", "could_not_check", err
		}
		if gm == "" || asked[gm] {
			continue
		}
		asked[gm] = true
		err = h.cfg.Invited.Invite(ctx, u.Subject, gm)
		if err == nil {
			return "yes", "", nil
		}
		var no *invited.Refused
		if !errors.As(err, &no) {
			return "", "invite_failed", err
		}
		slog.InfoContext(ctx, "invite refused", "game", g.ID, "reason", no.Reason)
		access = "refused"
		if no.AnyInviter() {
			break
		}
	}
	return access, "", nil
}

// gameInviter is the GM who lets u in because u plays in g, or "" when g gives no way
// in: u runs it, it doesn't use Party Treasure, or u has left it since it was listed.
func (h *handler) gameInviter(ctx context.Context, u letsroll.User, g letsroll.Game) (string, error) {
	if g.AmGM {
		return "", nil
	}
	id := strconv.Itoa(g.ID)
	if used, err := h.cfg.Store.GameInUse(ctx, id); err != nil || !used {
		return "", err
	}
	g, err := h.games().FetchGame(ctx, u, id)
	switch {
	case errors.Is(err, letsroll.ErrForbidden) || (err == nil && g.AmGM):
		return "", nil
	case err == nil && g.GMSub == "":
		return "", errors.New("the game's answer names no GM")
	}
	return g.GMSub, err
}

// gameInUse tells Let's Roll's server whether a game uses Party Treasure, so its
// menu can show a player the way here. Nothing else about the game.
func (h *handler) gameInUse(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "gameID")
	if !gameIDRe.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, errBody("not a Let's Roll game id"))
		return
	}
	used, err := h.cfg.Store.GameInUse(r.Context(), id)
	if err != nil {
		internalError(w, r, "could not read the game's party", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"in_use": used})
}

// writeClaimError writes why a claim failed, or can't work, and reports whether it did.
func writeClaimError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("no such character"))
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("that character is someone else's, or changed; reload and retry"))
	default:
		internalError(w, r, "could not join the party", err)
	}
	return true
}
