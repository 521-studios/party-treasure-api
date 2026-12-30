package api

// Stub parties (modules-and-parties.md, "The stub"): a party PT owns, for a
// group with no Let's Roll game. Linked and legacy parties keep their roster
// in lets-roll; everything else in PT works the same on both kinds.

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/ulid"
	"github.com/go-chi/chi/v5"
)

type partyView struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	AmGM           bool   `json:"am_gm"`
	LetsRollGameID string `json:"lets_roll_game_id,omitempty"` // absent on a stub
	Relinking      bool   `json:"relinking,omitempty"`         // a link that hasn't finished: the GM re-POSTs /adopt
	// A deleted party, in ?deleted=true lists only (5c66).
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	PurgeAt   *time.Time `json:"purge_at,omitempty"`
}

type characterView struct {
	ID      string `json:"id"`
	Owner   string `json:"owner"` // the holder string items and coins use
	Name    string `json:"name"`
	Claimed bool   `json:"claimed"` // a player plays it; false = an NPC or unclaimed
	Mine    bool   `json:"mine"`
	NPC     bool   `json:"npc"`
	// LinkedTo: the lets-roll character this one became when the party was adopted.
	LinkedTo string `json:"linked_to,omitempty"`
}

func viewCharacter(c model.Character, sub string) characterView {
	return characterView{ID: c.ID, Owner: c.Owner(), Name: c.Name, Claimed: c.OwnerSub != "", Mine: sub != "" && c.OwnerSub == sub, NPC: c.NPC, LinkedTo: c.LinkedTo}
}

type createInput struct {
	Name       string `json:"name"`
	ClientULID string `json:"client_ulid"`
}

func (in *createInput) validate() error {
	name, err := model.CleanName(in.Name)
	if err != nil {
		return err
	}
	in.Name = name
	if !model.ValidID(in.ClientULID) {
		return errors.New("client_ulid must be 1–64 of 0-9 A-Z a-z _ -")
	}
	return nil
}

// createParty makes a stub with the caller as GM. Idempotent by client_ulid:
// a retry returns the party the first call made, with 200.
func (h *handler) createParty(w http.ResponseWriter, r *http.Request) {
	var in createInput
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	sub := auth.Subject(r.Context())
	if sub == "" { // a token with no subject can't own a party
		writeJSON(w, http.StatusUnauthorized, errBody("token has no subject"))
		return
	}
	if full, ok := h.atPartyCap(w, r, sub, in.ClientULID); !ok || full {
		return
	}
	p := model.PartyMeta{ID: ulid.New(), Name: in.Name, GMSub: sub, CreatedAt: time.Now().UTC()}
	p, created, err := h.cfg.Store.CreateParty(r.Context(), p, in.ClientULID)
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, errBody("a concurrent request used this client_ulid; retry"))
		return
	}
	if errors.Is(err, store.ErrDeleted) {
		writeDeletedCreate(w)
		return
	}
	if err != nil {
		internalError(w, r, "could not create the party", err)
		return
	}
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, partyView{ID: p.ID, Name: p.Name, AmGM: p.GMSub == sub})
}

// atPartyCap answers the create itself when sub already runs PartyCap unlinked
// stubs: a retry of a create that went through replays it (200), anything else
// is a 429. ok=false means it wrote an error. (ivnf)
// ponytail: count-then-create isn't atomic, so racing creates can pass the cap by
// a few; a counter row in CreateParty's transaction if that ever matters.
func (h *handler) atPartyCap(w http.ResponseWriter, r *http.Request, sub, clientULID string) (full, ok bool) {
	n, err := h.runningStubs(r, sub)
	if err != nil {
		internalError(w, r, "could not count your parties", err)
		return false, false
	}
	if n < h.cfg.partyCap() {
		return false, true
	}
	p, err := h.cfg.Store.PriorCreate(r.Context(), sub, clientULID)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, partyView{ID: p.ID, Name: p.Name, AmGM: p.GMSub == sub})
	case errors.Is(err, store.ErrDeleted):
		writeDeletedCreate(w)
	case errors.Is(err, store.ErrNotFound):
		writeAtCap(w, n)
	default:
		internalError(w, r, "could not read your earlier create", err)
		return false, false
	}
	return true, true
}

// runningStubs counts the unlinked parties sub GMs; deleted ones don't count.
func (h *handler) runningStubs(r *http.Request, sub string) (int, error) {
	ps, err := h.cfg.Store.ListUserParties(r.Context(), sub)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range ps {
		if p.GMSub == sub && p.LetsRollGameID == "" {
			n++
		}
	}
	return n, nil
}

func writeAtCap(w http.ResponseWriter, n int) {
	writeJSON(w, http.StatusTooManyRequests, errBody(fmt.Sprintf("you already run %d parties, the most one person can; delete one or link one to a Let's Roll game to make room", n)))
}

// listParties returns the stub parties the caller is GM or a player of. Parties
// linked to a Let's Roll game are listed by lets-roll's /api/v1/games.
func (h *handler) listParties(w http.ResponseWriter, r *http.Request) {
	sub := auth.Subject(r.Context())
	if r.URL.Query().Get("deleted") == "true" {
		h.listDeletedParties(w, r, sub)
		return
	}
	ps, err := h.cfg.Store.ListUserParties(r.Context(), sub)
	if err != nil {
		internalError(w, r, "could not list your parties", err)
		return
	}
	out := make([]partyView, 0, len(ps))
	for _, p := range ps {
		if p.LetsRollGameID == "" {
			out = append(out, partyView{ID: p.ID, Name: p.Name, AmGM: p.GMSub == sub})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// getParty describes one party to a member: its name and whether they're GM.
func (h *handler) getParty(w http.ResponseWriter, r *http.Request) {
	a := accessFrom(r.Context())
	writeJSON(w, http.StatusOK, partyView{ID: chi.URLParam(r, "gameID"), Name: a.name, AmGM: a.gm, LetsRollGameID: a.gameID, Relinking: a.relinking})
}

// stubOnly refuses roster routes on a party whose roster lives in lets-roll.
func stubOnly(w http.ResponseWriter, r *http.Request) bool {
	if !accessFrom(r.Context()).stub {
		writeJSON(w, http.StatusConflict, errBody("this party's characters are managed in Let's Roll"))
		return false
	}
	return true
}

// listCharacters is a stub's roster, or an adopted party's local rows: its NPCs
// and, by linked_to, the old characters history still names.
func (h *handler) listCharacters(w http.ResponseWriter, r *http.Request) {
	if !accessFrom(r.Context()).adopted && !stubOnly(w, r) {
		return
	}
	cs, err := h.cfg.Store.ListCharacters(r.Context(), chi.URLParam(r, "gameID"))
	if err != nil {
		internalError(w, r, "could not read the roster", err)
		return
	}
	sub := auth.Subject(r.Context())
	out := make([]characterView, 0, len(cs))
	for _, c := range cs {
		out = append(out, viewCharacter(c, sub))
	}
	writeJSON(w, http.StatusOK, out)
}

// createCharacter adds a placeholder for a player to claim, or an NPC (GM only).
// The character's id is its client_ulid, so a retry returns it with 200.
func (h *handler) createCharacter(w http.ResponseWriter, r *http.Request) {
	if !stubOnly(w, r) {
		return
	}
	var in struct {
		createInput
		NPC bool `json:"npc"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if err := in.validate(); err != nil {
		writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
		return
	}
	c, created, err := h.cfg.Store.CreateCharacter(r.Context(), chi.URLParam(r, "gameID"), model.Character{ID: in.ClientULID, Name: in.Name, NPC: in.NPC})
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, errBody("client_ulid is already another character"))
		return
	}
	if err != nil {
		internalError(w, r, "could not add the character", err)
		return
	}
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, viewCharacter(c, auth.Subject(r.Context())))
}

// renameCharacter changes a character's name and/or npc flag (GM only).
func (h *handler) renameCharacter(w http.ResponseWriter, r *http.Request) {
	if !stubOnly(w, r) {
		return
	}
	var in struct {
		Name *string `json:"name"`
		NPC  *bool   `json:"npc"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.Name == nil && in.NPC == nil {
		writeJSON(w, http.StatusBadRequest, errBody("give name, npc or both"))
		return
	}
	var name string
	if in.Name != nil {
		var err error
		if name, err = model.CleanName(*in.Name); err != nil {
			writeJSON(w, http.StatusBadRequest, errBody(err.Error()))
			return
		}
	}
	c, err := h.cfg.Store.UpdateCharacter(r.Context(), chi.URLParam(r, "gameID"), chi.URLParam(r, "charID"),
		func(c model.Character) (model.Character, error) {
			if in.Name != nil {
				c.Name = name
			}
			if in.NPC != nil {
				c.NPC = *in.NPC
			}
			return c, nil
		})
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errBody("no such character"))
		return
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("the character changed; reload and retry"))
		return
	case err != nil:
		internalError(w, r, "could not rename the character", err)
		return
	}
	writeJSON(w, http.StatusOK, viewCharacter(c, auth.Subject(r.Context())))
}

// serviceGM answers encounter-builder-api, which links a run to a party only for
// that party's GM and then releases into it as a trusted service (so this check
// is what keeps one GM's loot out of another's party). SigV4 from the release
// role only; the user is ?sub=. A stub answers {am_gm}; a linked party answers
// {lets_roll_game_id} (Let's Roll is its GM authority, and PT holds no user token
// to ask it with); an id with no party here is a 404 (a legacy party's id is its
// Let's Roll game id: ask Let's Roll). (oxgu, option A)
func (h *handler) serviceGM(w http.ResponseWriter, r *http.Request) {
	if !IsServiceReleaseCaller(callerUserARN(r.Context()), h.cfg.ServiceReleaseRoleARN) {
		writeJSON(w, http.StatusForbidden, errBody("service callers only"))
		return
	}
	sub := r.URL.Query().Get("sub")
	if sub == "" {
		writeJSON(w, http.StatusBadRequest, errBody("sub is required"))
		return
	}
	meta, err := h.cfg.Store.GetMeta(r.Context(), chi.URLParam(r, "gameID"))
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, errBody("no party-treasure party with this id; check it as a Let's Roll game"))
		return
	}
	if err != nil {
		internalError(w, r, "could not read the party", err)
		return
	}
	var out struct {
		AmGM           *bool  `json:"am_gm,omitempty"`
		LetsRollGameID string `json:"lets_roll_game_id,omitempty"`
	}
	if meta.LetsRollGameID != "" {
		out.LetsRollGameID = meta.LetsRollGameID
	} else {
		gm := meta.GMSub == sub
		out.AmGM = &gm
	}
	writeJSON(w, http.StatusOK, out)
}

// writeDeletedCreate answers a create replay whose party was deleted since.
func writeDeletedCreate(w http.ResponseWriter) {
	writeJSON(w, http.StatusGone, errBody("the party this client_ulid made was deleted; restore it, or create with a new client_ulid"))
}

// listDeletedParties lists the caller's deleted parties that can still be
// restored, each with when the purge erases it (5c66).
func (h *handler) listDeletedParties(w http.ResponseWriter, r *http.Request, sub string) {
	ps, err := h.cfg.Store.ListDeletedParties(r.Context(), sub, time.Now())
	if err != nil {
		internalError(w, r, "could not list your deleted parties", err)
		return
	}
	out := make([]partyView, 0, len(ps))
	for _, p := range ps {
		purge := p.DeletedAt.Add(store.PurgeAfter)
		out = append(out, partyView{ID: p.ID, Name: p.Name, AmGM: true, DeletedAt: p.DeletedAt, PurgeAt: &purge})
	}
	writeJSON(w, http.StatusOK, out)
}

var (
	errNotPartyGM   = errors.New("only the party's GM can delete or restore it")
	errAlreadyGone  = errors.New("already deleted")
	errLinkedParty  = errors.New("linked")
	errNotRestoring = errors.New("not restorable")
	errAtCap        = errors.New("at the party cap")
)

// deleteParty hides an unlinked stub (5c66): it leaves every list and the cap
// count and answers 404 everywhere, and the GM can restore it for
// store.PurgeAfter. Deleting it again is a 204.
func (h *handler) deleteParty(w http.ResponseWriter, r *http.Request) {
	sub := auth.Subject(r.Context())
	now := time.Now()
	_, err := h.cfg.Store.SetDeleted(r.Context(), chi.URLParam(r, "gameID"), &now, func(m model.PartyMeta) error {
		switch {
		case sub == "" || m.GMSub != sub:
			if m.DeletedAt != nil { // hidden: nobody but its GM learns it exists
				return store.ErrNotFound
			}
			return errNotPartyGM
		case m.DeletedAt != nil:
			return errAlreadyGone
		case m.LetsRollGameID != "" || m.Relinking:
			return errLinkedParty
		}
		return nil
	})
	switch {
	case err == nil, errors.Is(err, errAlreadyGone):
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, store.ErrNotFound): // a lets-roll game, or no party at all
		writeJSON(w, http.StatusNotFound, errBody("no such party"))
	case errors.Is(err, errNotPartyGM):
		writeJSON(w, http.StatusForbidden, errBody(errNotPartyGM.Error()))
	case errors.Is(err, errLinkedParty):
		writeJSON(w, http.StatusConflict, errBody("this party is linked to a Let's Roll game; delete it there"))
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("the party changed while deleting it; retry"))
	default:
		internalError(w, r, "could not delete the party", err)
	}
}

// restoreParty undoes deleteParty within store.PurgeAfter. Anyone but the GM,
// and any party that isn't deleted or is past it, gets 404. A GM at the party
// cap gets 429, or delete-create-restore would get round it.
func (h *handler) restoreParty(w http.ResponseWriter, r *http.Request) {
	sub := auth.Subject(r.Context())
	now := time.Now()
	// ponytail: count-then-restore isn't atomic, like atPartyCap's count-then-create.
	n, err := h.runningStubs(r, sub)
	if err != nil {
		internalError(w, r, "could not count your parties", err)
		return
	}
	m, err := h.cfg.Store.SetDeleted(r.Context(), chi.URLParam(r, "gameID"), nil, func(m model.PartyMeta) error {
		if sub == "" || m.GMSub != sub || m.LetsRollGameID != "" || m.DeletedAt == nil || !now.Before(m.DeletedAt.Add(store.PurgeAfter)) {
			return errNotRestoring
		}
		if n >= h.cfg.partyCap() {
			return errAtCap
		}
		return nil
	})
	switch {
	case errors.Is(err, errAtCap):
		writeAtCap(w, n)
	case err == nil:
		writeJSON(w, http.StatusOK, partyView{ID: m.ID, Name: m.Name, AmGM: true})
	case errors.Is(err, store.ErrNotFound), errors.Is(err, errNotRestoring):
		writeJSON(w, http.StatusNotFound, errBody("no deleted party with this id to restore"))
	case errors.Is(err, store.ErrConflict):
		writeJSON(w, http.StatusConflict, errBody("the party changed while restoring it; retry"))
	default:
		internalError(w, r, "could not restore the party", err)
	}
}
