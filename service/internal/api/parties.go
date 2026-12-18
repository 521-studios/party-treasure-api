package api

// Stub parties (modules-and-parties.md, "The stub"): a party PT owns, for a
// group with no Let's Roll game. Linked and legacy parties keep their roster
// in lets-roll; everything else in PT works the same on both kinds.

import (
	"errors"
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
	p := model.PartyMeta{ID: ulid.New(), Name: in.Name, GMSub: sub, CreatedAt: time.Now().UTC()}
	p, created, err := h.cfg.Store.CreateParty(r.Context(), p, in.ClientULID)
	if errors.Is(err, store.ErrConflict) {
		writeJSON(w, http.StatusConflict, errBody("a concurrent request used this client_ulid; retry"))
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

// listParties returns the stub parties the caller is GM or a player of. Parties
// linked to a Let's Roll game are listed by lets-roll's /api/v1/games.
func (h *handler) listParties(w http.ResponseWriter, r *http.Request) {
	sub := auth.Subject(r.Context())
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
