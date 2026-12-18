package model

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// PartyMeta is a party PT owns (modules-and-parties.md, "The stub"). A party
// with no META row is a legacy link: its id is the lets-roll game id and
// lets-roll is its roster authority.
type PartyMeta struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	GMSub          string    `json:"gm_sub"`
	LetsRollGameID string    `json:"lets_roll_game_id,omitempty"` // "" = a stub: PT holds the roster
	CreatedAt      time.Time `json:"created_at"`
	// DeletedAt hides the party (5c66): every read treats it as gone until the GM
	// restores it, and the purge erases it PurgeAfter later.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	// Adoption (32oq.3): Relink maps each mapped stub owner to its lets-roll
	// owner. Relinking stays true until every item has moved; until then the
	// party refuses other writes, and re-POSTing adopt finishes the job.
	Relink    map[string]string `json:"relink,omitempty"`
	Relinking bool              `json:"relinking,omitempty"`
	RelinkID  string            `json:"relink_id,omitempty"`
}

// Character is one entry of a stub party's local roster. Its holdings are
// owned by "CHARACTER#<ID>", like a lets-roll character's. No OwnerSub =
// nobody plays it: an NPC, or a placeholder a player hasn't claimed.
type Character struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	OwnerSub string `json:"owner_sub,omitempty"`
	NPC      bool   `json:"npc,omitempty"` // the GM's: an invite link never offers it
	// LinkedTo is the lets-roll character id this one became at adoption. The
	// row stays so history can still name the old owner.
	LinkedTo string `json:"linked_to,omitempty"`
}

// Owner is the holder string items and ledger entries use for this character.
func (c Character) Owner() string { return "CHARACTER#" + c.ID }

const maxNameLen = 100

// CleanName trims a party or character name and checks it's 1–100 characters.
func CleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxNameLen {
		return "", fmt.Errorf("name must be 1–%d characters", maxNameLen)
	}
	return name, nil
}

var idRE = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)

// ValidID bounds a client-supplied id (client_ulid, character id): 1–64 of
// [0-9A-Za-z_-]. Ids are opaque; nothing else about their shape is checked.
func ValidID(id string) bool { return idRE.MatchString(id) }

// PartyInvite is a stub's invite link. Only the token's sha256 is stored: the
// token itself is shown once, to the GM who made it.
type PartyInvite struct {
	Hash      string     `json:"hash"`
	PartyID   string     `json:"party_id"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// Live reports whether the link still works at now.
func (i PartyInvite) Live(now time.Time) bool { return i.ExpiresAt == nil || now.Before(*i.ExpiresAt) }
