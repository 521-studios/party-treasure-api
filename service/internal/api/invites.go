package api

// Invite links (modules-and-parties.md, "The stub"): a stub's GM shares one
// link; whoever opens it picks an unclaimed character or makes their own.
// The token travels only in request bodies (never a path, which requestLogger
// logs), is stored only as its sha256, and is never logged.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/go-chi/chi/v5"
)

const maxInviteDays = 365

var tokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`) // 32 random bytes, base64url

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

type inviteView struct {
	Token     string     `json:"token,omitempty"` // only in the response that made it
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// putInvite makes a new invite link, replacing (revoking) the old one (GM only).
func (h *handler) putInvite(w http.ResponseWriter, r *http.Request) {
	if !stubOnly(w, r) {
		return
	}
	var in struct {
		ExpiresInDays int `json:"expires_in_days"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.ExpiresInDays < 0 || in.ExpiresInDays > maxInviteDays {
		writeJSON(w, http.StatusBadRequest, errBody("expires_in_days must be 0 (never) to 365"))
		return
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		internalError(w, r, "could not make an invite link", err)
		return
	}
	tok := base64.RawURLEncoding.EncodeToString(b)
	now := time.Now().UTC()
	inv := model.PartyInvite{Hash: hashToken(tok), PartyID: chi.URLParam(r, "gameID"), CreatedAt: now}
	if in.ExpiresInDays > 0 {
		exp := now.AddDate(0, 0, in.ExpiresInDays)
		inv.ExpiresAt = &exp
	}
	err := h.cfg.Store.PutInvite(r.Context(), inv)
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, errBody("the invite link changed; retry"))
		return
	}
	if err != nil {
		internalError(w, r, "could not make an invite link", err)
		return
	}
	writeJSON(w, http.StatusCreated, inviteView{Token: tok, CreatedAt: inv.CreatedAt, ExpiresAt: inv.ExpiresAt})
}

// getInvite says whether the party has a link and when it expires (GM only).
// The token itself can't be shown again: only its hash is kept.
func (h *handler) getInvite(w http.ResponseWriter, r *http.Request) {
	if !stubOnly(w, r) {
		return
	}
	inv, err := h.cfg.Store.GetInvite(r.Context(), chi.URLParam(r, "gameID"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("this party has no invite link"))
		return
	}
	if err != nil {
		internalError(w, r, "could not read the invite link", err)
		return
	}
	writeJSON(w, http.StatusOK, inviteView{CreatedAt: inv.CreatedAt, ExpiresAt: inv.ExpiresAt})
}

// deleteInvite revokes the party's link (GM only).
func (h *handler) deleteInvite(w http.ResponseWriter, r *http.Request) {
	if !stubOnly(w, r) {
		return
	}
	err := h.cfg.Store.DeleteInvite(r.Context(), chi.URLParam(r, "gameID"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("this party has no invite link"))
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("the invite link changed; retry"))
	case err != nil:
		internalError(w, r, "could not revoke the invite link", err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// inviteParty resolves a token to its stub party. Every way a token can fail
// (malformed, unknown, revoked, expired, party adopted) is the same 404, so
// the answer says nothing about which.
func (h *handler) inviteParty(w http.ResponseWriter, r *http.Request, tok string) (model.PartyMeta, bool) {
	bad := func() (model.PartyMeta, bool) {
		writeJSON(w, http.StatusNotFound, errBody("this invite link isn't valid: it may have been revoked or have expired"))
		return model.PartyMeta{}, false
	}
	if !tokenRe.MatchString(tok) {
		return bad()
	}
	inv, err := h.cfg.Store.LookupInvite(r.Context(), hashToken(tok))
	if errors.Is(err, store.ErrNotFound) {
		return bad()
	}
	if err != nil {
		internalError(w, r, "could not read the invite link", err)
		return model.PartyMeta{}, false
	}
	if !inv.Live(time.Now()) {
		return bad()
	}
	meta, err := h.cfg.Store.GetMeta(r.Context(), inv.PartyID)
	if errors.Is(err, store.ErrNotFound) {
		return bad()
	}
	if err != nil {
		internalError(w, r, "could not read the party", err)
		return model.PartyMeta{}, false
	}
	if meta.LetsRollGameID != "" { // adopted: players join through lets-roll now
		return bad()
	}
	return meta, true
}

type inviteLookup struct {
	Party      partyView       `json:"party"`
	Characters []characterView `json:"characters"`
}

// lookupInvite shows a link's party and the characters its holder can pick:
// the unclaimed ones and their own. Any signed-in user with the token may ask.
func (h *handler) lookupInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	// No sub would match every unowned character below, NPCs too (dvaq).
	sub := auth.Subject(r.Context())
	if sub == "" {
		writeJSON(w, http.StatusUnauthorized, errBody("token has no subject"))
		return
	}
	meta, ok := h.inviteParty(w, r, in.Token)
	if !ok {
		return
	}
	cs, err := h.cfg.Store.ListCharacters(r.Context(), meta.ID)
	if err != nil {
		internalError(w, r, "could not read the roster", err)
		return
	}
	out := inviteLookup{Party: partyView{ID: meta.ID, Name: meta.Name, AmGM: meta.GMSub == sub}, Characters: []characterView{}}
	for _, c := range cs {
		if c.OwnerSub == sub || (c.OwnerSub == "" && !c.NPC) {
			out.Characters = append(out.Characters, viewCharacter(c, sub))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// claimInvite joins the link's party as a player: it claims character_id, or
// makes a new character named name (id client_ulid, so a retry is a 200).
func (h *handler) claimInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token       string `json:"token"`
		CharacterID string `json:"character_id"`
		Name        string `json:"name"`
		ClientULID  string `json:"client_ulid"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	sub := auth.Subject(r.Context())
	if sub == "" {
		writeJSON(w, http.StatusUnauthorized, errBody("token has no subject"))
		return
	}
	var c model.Character
	created := false
	if in.CharacterID != "" {
		if in.Name != "" || in.ClientULID != "" {
			writeJSON(w, http.StatusBadRequest, errBody("give character_id, or name and client_ulid, not both"))
			return
		}
		if !model.ValidID(in.CharacterID) {
			writeJSON(w, http.StatusBadRequest, errBody("character_id must be 1–64 of 0-9 A-Z a-z _ -"))
			return
		}
	} else {
		ci := createInput{Name: in.Name, ClientULID: in.ClientULID}
		if err := ci.validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
			return
		}
		c = model.Character{ID: ci.ClientULID, Name: ci.Name, OwnerSub: sub}
	}
	meta, ok := h.inviteParty(w, r, in.Token)
	if !ok {
		return
	}
	// Only someone the app is closed to needs the invite call, before the claim:
	// if it fails, the link and the character are still there to try again with.
	if !hasApp(r.Context()) {
		if in.CharacterID != "" {
			if _, _, err := h.cfg.Store.Claimable(r.Context(), meta.ID, in.CharacterID, sub); writeClaimError(w, r, err) {
				return
			}
		}
		if !h.letIn(w, r, meta.GMSub) {
			return
		}
	}
	var err error
	if in.CharacterID != "" {
		c, err = h.cfg.Store.ClaimCharacter(r.Context(), meta.ID, in.CharacterID, sub)
	} else {
		c, created, err = h.cfg.Store.AddOwnCharacter(r.Context(), meta.ID, c)
	}
	if writeClaimError(w, r, err) {
		return
	}
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, struct {
		Party     partyView     `json:"party"`
		Character characterView `json:"character"`
	}{partyView{ID: meta.ID, Name: meta.Name, AmGM: meta.GMSub == sub}, viewCharacter(c, sub)})
}

// unclaimCharacter frees a character: its player leaves it, or the GM takes
// it back. Its items stay with it.
func (h *handler) unclaimCharacter(w http.ResponseWriter, r *http.Request) {
	if !stubOnly(w, r) {
		return
	}
	a, id := accessFrom(r.Context()), chi.URLParam(r, "charID")
	owner := "" // the GM may free anyone's
	if !a.gm {
		if !a.owned[model.Character{ID: id}.Owner()] {
			writeJSON(w, http.StatusForbidden, errBody("only the GM or this character's player can unclaim it"))
			return
		}
		owner = auth.Subject(r.Context())
	}
	c, err := h.cfg.Store.UnclaimCharacter(r.Context(), chi.URLParam(r, "gameID"), id, owner)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("no such character"))
		return
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("the character changed; reload and retry"))
		return
	case err != nil:
		internalError(w, r, "could not unclaim the character", err)
		return
	}
	writeJSON(w, http.StatusOK, viewCharacter(c, auth.Subject(r.Context())))
}
