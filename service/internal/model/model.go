// Package model holds the party-treasure aggregates: the per-campaign Party
// settings, the Items a party holds, and the coin Ledger. It shares the
// ContentRef convention with encounter-builder-api so item refs are
// cross-service-compatible (an encounter's released treasure arrives here as the
// same ref shape). The API stores and passes refs opaquely.
package model

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ContentRef references an item in one of three shapes (identical to
// encounter-builder-api's — copied verbatim so a released treasure ref round-trips
// across the two services):
//   - pristine:  {game_id, version?}
//   - derived:   {base:{game_id,version?}, modifications:[…], json:{…resolved}}
//   - custom:    {json:{…}}
type ContentRef struct {
	GameID        string            `json:"game_id,omitempty"`
	Version       string            `json:"version,omitempty"`
	Base          *ContentRef       `json:"base,omitempty"`
	Modifications []json.RawMessage `json:"modifications,omitempty"`
	JSON          json.RawMessage   `json:"json,omitempty"`
	// PriceCp is the composed copper price of a derived item (base + runes). Opaque
	// to this service — stored and round-tripped, not interpreted.
	PriceCp *int `json:"price_cp,omitempty"`
}

// isEmpty reports whether a ref names nothing — no pristine game_id, no custom
// json, and no derived base that itself references content. Recurses through base.
func (r ContentRef) isEmpty() bool {
	baseEmpty := r.Base == nil || r.Base.isEmpty()
	return r.GameID == "" && baseEmpty && len(r.Modifications) == 0 && len(r.JSON) == 0
}

// SaleClass governs an item's sale value: pure treasure (coins, gems, art) sells
// at full price; everything else at the party's default percent.
type SaleClass string

const (
	SaleNormal       SaleClass = "normal"
	SalePureTreasure SaleClass = "pure_treasure"
)

var validSaleClasses = map[SaleClass]bool{SaleNormal: true, SalePureTreasure: true}

// Item status lifecycle: held (in the party's possession) → sold or assigned.
const (
	StatusHeld     = "held"
	StatusSold     = "sold"
	StatusAssigned = "assigned"
)

var validItemStatuses = map[string]bool{StatusHeld: true, StatusSold: true, StatusAssigned: true}

// OwnerPool is the sentinel owner for loot held by the party at large (not yet
// assigned to a character). A character owner is "CHARACTER#<id>".
const OwnerPool = "POOL"

// DefaultSalePercentFallback is the sale percent applied to normal items when a
// party has saved no settings. 50% mirrors PF2e's standard "sell at half".
// ponytail: a flat constant until a settings endpoint (later slice) makes it configurable.
const DefaultSalePercentFallback = 50

// Party is the per-campaign settings singleton (PK PARTY#<game_id>, SK SETTINGS).
type Party struct {
	GameID             string `json:"game_id"`
	DefaultSalePercent int    `json:"default_sale_percent"`
}

// ItemEvent is one append-only entry in an Item's History: when it happened, what
// kind of change (released/identified/sold/assigned/…), and an optional note.
type ItemEvent struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"`
	Note string    `json:"note,omitempty"`
}

// Item is one piece of loot a party holds (PK PARTY#<game_id>, SK ITEM#<ulid>).
// Masked+unidentified items hide their identity from non-GM viewers (see
// MaskItemFor). Owner is OwnerPool or "CHARACTER#<id>".
type Item struct {
	ID          string      `json:"id"`
	Ref         ContentRef  `json:"ref"`
	Name        string      `json:"name"`
	Qty         int         `json:"qty"`
	Masked      bool        `json:"masked"`
	MaskLabel   string      `json:"mask_label,omitempty"`
	IdentifyDC  int         `json:"identify_dc,omitempty"`
	Identified  bool        `json:"identified"`
	Owner       string      `json:"owner"`
	ForSale     bool        `json:"for_sale"`
	SalePercent int         `json:"sale_percent"`
	SaleClass   SaleClass   `json:"sale_class,omitempty"`
	Status      string      `json:"status"`
	History     []ItemEvent `json:"history,omitempty"`
}

// Validate normalizes and checks an item in place. Pure treasure always sells at
// 100% — that invariant is enforced here so it can never persist otherwise.
func (it *Item) Validate() error {
	if it.Qty < 1 {
		return fmt.Errorf("qty must be >= 1")
	}
	if it.SaleClass == "" {
		it.SaleClass = SaleNormal
	} else if !validSaleClasses[it.SaleClass] {
		return fmt.Errorf("invalid sale_class %q", it.SaleClass)
	}
	if it.SalePercent < 0 {
		return fmt.Errorf("sale_percent must be >= 0")
	}
	if it.SaleClass == SalePureTreasure {
		it.SalePercent = 100 // pure treasure always sells at full price
	}
	if it.IdentifyDC < 0 {
		return fmt.Errorf("identify_dc must be >= 0")
	}
	if it.Owner == "" {
		it.Owner = OwnerPool
	} else if it.Owner != OwnerPool && !strings.HasPrefix(it.Owner, "CHARACTER#") {
		return fmt.Errorf("owner must be %q or CHARACTER#<id>", OwnerPool)
	}
	if it.Status == "" {
		it.Status = StatusHeld
	} else if !validItemStatuses[it.Status] {
		return fmt.Errorf("invalid status %q", it.Status)
	}
	return nil
}

// MaskItemFor returns the view of an item a given caller may see. A GM sees
// everything. A non-GM viewing a masked, unidentified item gets its identity
// stripped: the ref is blanked and the name becomes the mask label (or
// "Unidentified Item"). Identified or unmasked items are returned unchanged.
// Pure function — it copies, never mutates the input.
func MaskItemFor(item Item, isGM bool) Item {
	if isGM || !item.Masked || item.Identified {
		return item
	}
	item.Ref = ContentRef{}
	label := strings.TrimSpace(item.MaskLabel)
	if label == "" {
		label = "Unidentified Item"
	}
	item.Name = label
	return item
}

// Currency is a coin amount in the four PF2e denominations.
type Currency struct {
	CP int `json:"cp"`
	SP int `json:"sp"`
	GP int `json:"gp"`
	PP int `json:"pp"`
}

// Allocation is one party member's share of a ledger entry's coins.
type Allocation struct {
	Owner string   `json:"owner"`
	Coins Currency `json:"coins"`
}

// LedgerEntry records a coin event (PK PARTY#<game_id>, SK LEDGER#<ulid>). Kind
// is release/sale/split/assign/adjust. For a "release" the entry ID is the
// client-supplied ULID (idempotency key) and ItemIDs links the items it created.
type LedgerEntry struct {
	ID          string       `json:"id"`
	Kind        string       `json:"kind"`
	Coins       Currency     `json:"coins"`
	Allocations []Allocation `json:"allocations,omitempty"`
	Note        string       `json:"note,omitempty"`
	At          time.Time    `json:"at"`
	// ItemIDs are the items a "release" entry created, so an idempotent replay can
	// rebuild the same {items, ledger} result. Empty for non-release kinds.
	ItemIDs []string `json:"item_ids,omitempty"`
}

// Ledger kinds.
const (
	LedgerRelease = "release"
	LedgerSale    = "sale"
	LedgerSplit   = "split"
	LedgerAssign  = "assign"
	LedgerAdjust  = "adjust"
)

// ItemInput is the client-writable shape for one released item. Server-owned
// fields (id, owner, status, identified, history) are not here — the handler maps
// a validated input onto a server-owned Item.
type ItemInput struct {
	Ref        ContentRef `json:"ref"`
	Name       string     `json:"name"`
	Qty        int        `json:"qty"`
	Masked     bool       `json:"masked"`
	MaskLabel  string     `json:"mask_label,omitempty"`
	IdentifyDC int        `json:"identify_dc,omitempty"`
	SaleClass  SaleClass  `json:"sale_class,omitempty"`
}

// ItemUpdate is the PATCH body for an item's lifecycle. Every field is a pointer
// so an omitted field (nil) is distinguishable from one set to its zero value.
// Note is an optional free-form note the GM attaches to the resulting history
// event; it is not a field on Item.
type ItemUpdate struct {
	Owner       *string `json:"owner,omitempty"`
	ForSale     *bool   `json:"for_sale,omitempty"`
	SalePercent *int    `json:"sale_percent,omitempty"`
	Status      *string `json:"status,omitempty"`
	Identified  *bool   `json:"identified,omitempty"`
	Masked      *bool   `json:"masked,omitempty"`
	MaskLabel   *string `json:"mask_label,omitempty"`
	IdentifyDC  *int    `json:"identify_dc,omitempty"`
	Name        *string `json:"name,omitempty"`
	Note        *string `json:"note,omitempty"`
}

// ApplyItemUpdate returns a copy of it with up applied, validated, and any
// meaningful change recorded as an append-only ItemEvent at now. It is pure: the
// input (including its History slice) is never mutated. A bad value fails
// Validate and the error is returned with no partial result. A no-op update
// appends no history and returns the item unchanged (still valid).
func ApplyItemUpdate(it Item, up ItemUpdate, now time.Time) (Item, error) {
	before := it // original scalar fields, for net-change comparison below

	// Copy History so appending below never mutates the caller's slice.
	out := it
	out.History = append([]ItemEvent(nil), it.History...)

	// Apply the provided fields verbatim, then validate.
	if up.Owner != nil {
		out.Owner = *up.Owner
	}
	if up.Status != nil {
		out.Status = *up.Status
	}
	if up.ForSale != nil {
		out.ForSale = *up.ForSale
	}
	if up.Identified != nil {
		out.Identified = *up.Identified
	}
	if up.SalePercent != nil {
		out.SalePercent = *up.SalePercent
	}
	if up.MaskLabel != nil {
		out.MaskLabel = *up.MaskLabel
	}
	if up.IdentifyDC != nil {
		out.IdentifyDC = *up.IdentifyDC
	}
	if up.Masked != nil {
		out.Masked = *up.Masked
	}
	if up.Name != nil {
		out.Name = *up.Name
	}

	// Validate normalizes empty sentinels (owner ""→POOL, status ""→held) and
	// snaps pure_treasure sale_percent to 100, so history MUST be derived from the
	// net change (normalized `out` vs `before`) — comparing the raw PATCH would log
	// a spurious "assigned" for owner:"" or a malformed "status:" for status:"".
	if err := out.Validate(); err != nil {
		return Item{}, err
	}

	var events []ItemEvent // owner/status/for_sale/identified, in order
	if out.Owner != before.Owner {
		events = append(events, ItemEvent{At: now, Kind: "assigned", Note: out.Owner})
	}
	if out.Status != before.Status {
		events = append(events, ItemEvent{At: now, Kind: "status:" + out.Status})
	}
	if out.ForSale != before.ForSale {
		kind := "unlisted"
		if out.ForSale {
			kind = "listed"
		}
		events = append(events, ItemEvent{At: now, Kind: kind})
	}
	if out.Identified != before.Identified {
		kind := "unidentified"
		if out.Identified {
			kind = "identified"
		}
		events = append(events, ItemEvent{At: now, Kind: kind})
	}
	if out.SalePercent != before.SalePercent || out.MaskLabel != before.MaskLabel ||
		out.IdentifyDC != before.IdentifyDC || out.Masked != before.Masked || out.Name != before.Name {
		events = append(events, ItemEvent{At: now, Kind: "updated"})
	}

	// Attach the note to the primary event (first = owner/status/for_sale/
	// identified if any, else the "updated" event), else a standalone "note".
	if up.Note != nil && *up.Note != "" {
		if len(events) > 0 {
			events[0].Note = *up.Note
		} else {
			events = append(events, ItemEvent{At: now, Kind: "note", Note: *up.Note})
		}
	}

	out.History = append(out.History, events...)
	return out, nil
}

// ReleaseInput is the POST /releases body: the idempotency key, the items to add
// to the pool, and the coins dropped with them.
type ReleaseInput struct {
	ClientULID string      `json:"client_ulid"`
	Items      []ItemInput `json:"items,omitempty"`
	Coins      Currency    `json:"coins"`
}

// Validate checks the release request. Item-level normalization happens when the
// handler builds each Item (Item.Validate); this covers the request envelope.
func (in *ReleaseInput) Validate() error {
	if strings.TrimSpace(in.ClientULID) == "" {
		return fmt.Errorf("client_ulid is required")
	}
	for i := range in.Items {
		if in.Items[i].Ref.isEmpty() {
			return fmt.Errorf("item[%d]: ref must reference content (game_id, base, or json)", i)
		}
		if in.Items[i].Qty < 1 {
			return fmt.Errorf("item[%d]: qty must be >= 1", i)
		}
		if sc := in.Items[i].SaleClass; sc != "" && !validSaleClasses[sc] {
			return fmt.Errorf("item[%d]: invalid sale_class %q", i, sc)
		}
	}
	for _, c := range []int{in.Coins.CP, in.Coins.SP, in.Coins.GP, in.Coins.PP} {
		if c < 0 {
			return fmt.Errorf("coin amounts must be >= 0")
		}
	}
	return nil
}
