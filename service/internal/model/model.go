// Package model holds the party-treasure aggregates: the per-campaign Party
// settings, the Items a party holds, and the coin Ledger. It shares the
// ContentRef convention with encounter-builder-api so item refs are
// cross-service-compatible (an encounter's released treasure arrives here as the
// same ref shape). The API stores and passes refs opaquely.
package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// ContentRef references an item in one of three shapes (identical to
// encounter-builder-api's — copied verbatim so a released treasure ref round-trips
// across the two services):
//   - pristine:  {entry_id?, game_id, version?}
//   - derived:   {base:{entry_id?,game_id,version?}, modifications:[…], json:{…resolved}}
//   - custom:    {json:{…}}
type ContentRef struct {
	// EntryID is the entry's permanent id; two entries can share a GameID (quck).
	// Older refs have none.
	EntryID       string            `json:"entry_id,omitempty"`
	GameID        string            `json:"game_id,omitempty"`
	Version       string            `json:"version,omitempty"`
	Base          *ContentRef       `json:"base,omitempty"`
	Modifications []json.RawMessage `json:"modifications,omitempty"`
	JSON          json.RawMessage   `json:"json,omitempty"`
	// PriceCp is the composed copper price of a derived item (base + runes). Opaque
	// to this service — stored and round-tripped, not interpreted.
	PriceCp *int `json:"price_cp,omitempty"`
}

// isEmpty reports whether a ref names nothing — no pristine entry_id or game_id, no custom
// json, and no derived base that itself references content. Recurses through base.
func (r ContentRef) isEmpty() bool {
	baseEmpty := r.Base == nil || r.Base.isEmpty()
	return r.EntryID == "" && r.GameID == "" && baseEmpty && len(r.Modifications) == 0 && len(r.JSON) == 0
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
const DefaultSalePercentFallback = 50

// Who a sale credits: the sold item's owner (the default) or the party pool.
const (
	ProceedsOwner = "owner"
	ProceedsPool  = "pool"
)

// How a balance covers a payment (Party.CoinRule): by total copper value, making
// change as needed (fungible), or each denomination on its own (exact).
const (
	CoinFungible = "fungible"
	CoinExact    = "exact"
)

// Party is the per-campaign settings singleton (PK PARTY#<game_id>, SK SETTINGS).
type Party struct {
	GameID             string `json:"game_id"`
	DefaultSalePercent int    `json:"default_sale_percent"`
	SaleProceeds       string `json:"sale_proceeds,omitempty"` // "" (stored before 54w6.3) means owner
	CoinRule           string `json:"coin_rule,omitempty"`     // "" (stored before d1x2) means fungible
}

// DefaultParty is a party's settings before its GM saves any.
func DefaultParty(gameID string) Party {
	return Party{GameID: gameID, DefaultSalePercent: DefaultSalePercentFallback, SaleProceeds: ProceedsOwner, CoinRule: CoinFungible}
}

// Effective fills fields a stored row predates with their defaults.
func (p Party) Effective() Party {
	if p.SaleProceeds == "" {
		p.SaleProceeds = ProceedsOwner
	}
	if p.CoinRule == "" {
		p.CoinRule = CoinFungible
	}
	return p
}

// Covers reports whether balance can pay coins under the party's coin rule.
func (p Party) Covers(balance, coins Currency) bool {
	if p.Effective().CoinRule == CoinExact {
		return CanCover(balance, coins)
	}
	b, okB := copper(balance)
	c, okC := copper(coins)
	return okB && okC && b >= c
}

// coinCap bounds each denomination so copper's four terms can't overflow int64
// (each term ≤ MaxInt64/4). Coin amounts aren't capped on input, so a huge offer
// must not wrap negative and pass as covered.
const coinCap = math.MaxInt64 / 4000

// copper is c's total value in cp; ok is false when a denomination is out of range.
func copper(c Currency) (int, bool) {
	for _, v := range []int{c.CP, c.SP, c.GP, c.PP} {
		if v > coinCap || v < -coinCap {
			return 0, false
		}
	}
	return c.CP + 10*c.SP + 100*c.GP + 1000*c.PP, true
}

// SaleCredit is who a sale of an item held by owner credits.
func (p Party) SaleCredit(owner string) string {
	if p.SaleProceeds == ProceedsPool {
		return OwnerPool
	}
	return owner
}

// PartyUpdate is the PATCH /settings body: only the fields to change.
type PartyUpdate struct {
	DefaultSalePercent *int    `json:"default_sale_percent,omitempty"`
	SaleProceeds       *string `json:"sale_proceeds,omitempty"`
	CoinRule           *string `json:"coin_rule,omitempty"`
}

// ApplyPartyUpdate validates up and returns p with it applied. Pure.
func ApplyPartyUpdate(p Party, up PartyUpdate) (Party, error) {
	if up.DefaultSalePercent == nil && up.SaleProceeds == nil && up.CoinRule == nil {
		return Party{}, fmt.Errorf("nothing to update")
	}
	out := p.Effective()
	if v := up.DefaultSalePercent; v != nil {
		if *v < 0 || *v > 100 {
			return Party{}, fmt.Errorf("default_sale_percent must be 0..100")
		}
		out.DefaultSalePercent = *v
	}
	if v := up.SaleProceeds; v != nil {
		if *v != ProceedsOwner && *v != ProceedsPool {
			return Party{}, fmt.Errorf("sale_proceeds must be %q or %q", ProceedsOwner, ProceedsPool)
		}
		out.SaleProceeds = *v
	}
	if v := up.CoinRule; v != nil {
		if *v != CoinFungible && *v != CoinExact {
			return Party{}, fmt.Errorf("coin_rule must be %q or %q", CoinFungible, CoinExact)
		}
		out.CoinRule = *v
	}
	return out, nil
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
	ID  string     `json:"id"`
	Ref ContentRef `json:"ref"`
	// Variant is the chosen entry of the item's stat_block.variants, by name
	// (e.g. "Striking (Greater)"), as encounter-builder-api sends it. Empty
	// means the base item. Opaque here; the display side resolves it.
	Variant     string    `json:"variant,omitempty"`
	Name        string    `json:"name"`
	Qty         int       `json:"qty"`
	Masked      bool      `json:"masked"`
	MaskLabel   string    `json:"mask_label,omitempty"`
	IdentifyDC  int       `json:"identify_dc,omitempty"`
	Identified  bool      `json:"identified"`
	Owner       string    `json:"owner"`
	ForSale     bool      `json:"for_sale"`
	SalePercent int       `json:"sale_percent"`
	SaleClass   SaleClass `json:"sale_class,omitempty"`
	// ValueCp is the realized copper value of ONE unit, set at release when a skill
	// check decided it (5nf0). It overrides every other price; 0 is a real value,
	// nil means the item's normal price. Clients price sales with it, not this API.
	ValueCp *int        `json:"value_cp,omitempty"`
	Status  string      `json:"status"`
	History []ItemEvent `json:"history,omitempty"`
}

// Validate normalizes and checks an item in place. Pure treasure always sells at
// 100% — that invariant is enforced here so it can never persist otherwise.
func (it *Item) Validate() error {
	if err := it.checkAmounts(); err != nil {
		return err
	}
	if it.SaleClass == "" {
		it.SaleClass = SaleNormal
	} else if !validSaleClasses[it.SaleClass] {
		return fmt.Errorf("invalid sale_class %q", it.SaleClass)
	}
	if it.SaleClass == SalePureTreasure {
		it.SalePercent = 100 // pure treasure always sells at full price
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

// checkAmounts rejects out-of-range numbers.
func (it *Item) checkAmounts() error {
	if it.Qty < 1 {
		return fmt.Errorf("qty must be >= 1")
	}
	if it.SalePercent < 0 {
		return fmt.Errorf("sale_percent must be >= 0")
	}
	if it.IdentifyDC < 0 {
		return fmt.Errorf("identify_dc must be >= 0")
	}
	if it.ValueCp != nil && *it.ValueCp < 0 {
		return fmt.Errorf("value_cp must be >= 0")
	}
	return nil
}

// MaskItemFor returns the view of an item a given caller may see. A GM sees
// everything. A non-GM viewing a masked, unidentified item gets its identity
// stripped: the ref, variant and value are blanked and the name becomes the mask label (or
// "Unidentified Item"). Identified or unmasked items are returned unchanged.
// Pure function — it copies, never mutates the input.
func MaskItemFor(item Item, isGM bool) Item {
	if isGM || !item.Masked || item.Identified {
		return item
	}
	item.Ref = ContentRef{}
	item.Variant = ""
	item.ValueCp = nil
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
	// ItemIDs are the items a "release" entry created, or the one item a "sale"
	// sold, so an idempotent replay can rebuild the same result. Empty for other
	// kinds.
	ItemIDs []string `json:"item_ids,omitempty"`
}

// Ledger kinds.
const (
	LedgerRelease = "release"
	LedgerSale    = "sale"
	LedgerSplit   = "split"
	LedgerAssign  = "assign"
	LedgerAdjust  = "adjust"
	// LedgerTrade is the coin leg of an accepted trade. It is never accepted by the
	// POST /ledger endpoint — trades build their own entry internally (see trades.go).
	LedgerTrade = "trade"
	// LedgerRelink moves each mapped stub character's balance to its lets-roll
	// character when a party is adopted (32oq.3); old entries are never edited.
	LedgerRelink = "relink"
)

// RelinkEntry is the adoption's coin move: for each old owner in relink with a
// balance, minus that balance there and plus it on the new owner. ok=false when
// nobody mapped holds coins (no entry is needed).
func RelinkEntry(bal map[string]Currency, relink map[string]string, id string, now time.Time) (LedgerEntry, bool) {
	olds := make([]string, 0, len(relink))
	for o := range relink {
		olds = append(olds, o)
	}
	sort.Strings(olds) // stable entries for tests and replays
	var allocs []Allocation
	for _, o := range olds {
		b := bal[o]
		if IsZeroCurrency(b) {
			continue
		}
		allocs = append(allocs, Allocation{Owner: o, Coins: Neg(b)}, Allocation{Owner: relink[o], Coins: b})
	}
	if len(allocs) == 0 {
		return LedgerEntry{}, false
	}
	return LedgerEntry{ID: id, Kind: LedgerRelink, Allocations: allocs, Note: "party linked to a Let's Roll game", At: now}, true
}

// Add returns the per-denomination sum of two currencies.
func Add(a, b Currency) Currency {
	return Currency{CP: a.CP + b.CP, SP: a.SP + b.SP, GP: a.GP + b.GP, PP: a.PP + b.PP}
}

// Neg returns the per-denomination negation of a currency (a debit).
func Neg(c Currency) Currency {
	return Currency{CP: -c.CP, SP: -c.SP, GP: -c.GP, PP: -c.PP}
}

// IsZeroCurrency reports whether every denomination is zero.
func IsZeroCurrency(c Currency) bool {
	return c.CP == 0 && c.SP == 0 && c.GP == 0 && c.PP == 0
}

// EvenSplit distributes each denomination of total evenly among owners: each gets
// total/len(owners), and the remainder (total % n) stays in POOL (never debited).
// It returns, per denomination with a non-zero share, one {POOL, -(share*n)} debit
// plus one {owner, +share} credit per owner — so the net per denomination is zero.
// len(owners)==0 → nil.
func EvenSplit(total Currency, owners []string) []Allocation {
	n := len(owners)
	if n == 0 {
		return nil
	}
	share := Currency{CP: total.CP / n, SP: total.SP / n, GP: total.GP / n, PP: total.PP / n}
	if IsZeroCurrency(share) {
		return nil // nothing divides evenly; the whole amount stays in POOL
	}
	debit := Currency{CP: share.CP * n, SP: share.SP * n, GP: share.GP * n, PP: share.PP * n}
	out := make([]Allocation, 0, n+1)
	out = append(out, Allocation{Owner: OwnerPool, Coins: Neg(debit)})
	for _, o := range owners {
		out = append(out, Allocation{Owner: o, Coins: share})
	}
	return out
}

// Balances replays the ledger into per-owner running totals. An entry WITH
// Allocations applies each signed allocation to its owner; an entry with NO
// Allocations (a slice-1 release, or a sale) credits its Coins to POOL. The
// returned map is keyed by owner ("POOL", "CHARACTER#<id>").
func Balances(entries []LedgerEntry) map[string]Currency {
	bal := map[string]Currency{}
	for _, e := range entries {
		if len(e.Allocations) == 0 {
			// Only money-IN kinds credit their Coins to the pool. A split/assign/
			// adjust with no allocations moved nothing (e.g. a split too small to
			// divide into whole coins returns nil) — crediting Coins there would
			// inflate the pool with money that was only ever redistributed.
			if e.Kind == LedgerRelease || e.Kind == LedgerSale {
				bal[OwnerPool] = Add(bal[OwnerPool], e.Coins)
			}
			continue
		}
		for _, a := range e.Allocations {
			bal[a.Owner] = Add(bal[a.Owner], a.Coins)
		}
	}
	return bal
}

// LedgerInput is the POST /ledger body for a currency move. Exactly one of
// To/Among/Owner is meaningful, selected by Kind (assign/split/adjust). The server
// builds the signed Allocations from it, so the client never duplicates split math.
type LedgerInput struct {
	Kind string `json:"kind"`
	// ClientULID, when supplied, becomes the entry's id and makes the write
	// idempotent: a retried/double-submitted currency move with the same id
	// returns the prior entry instead of moving money twice (mirrors release).
	ClientULID string   `json:"client_ulid,omitempty"`
	To         string   `json:"to,omitempty"`    // assign: recipient owner
	Among      []string `json:"among,omitempty"` // split: recipient owners
	Owner      string   `json:"owner,omitempty"` // adjust: owner to correct
	Coins      Currency `json:"coins"`
	Note       string   `json:"note,omitempty"`
}

// validCharOwner reports whether o is a non-POOL character owner ("CHARACTER#<id>").
func validCharOwner(o string) bool {
	return strings.HasPrefix(o, "CHARACTER#") && len(o) > len("CHARACTER#")
}

// Validate checks a currency-move request. release/sale are NOT created here.
func (in *LedgerInput) Validate() error {
	nonNeg := func() error {
		for _, c := range []int{in.Coins.CP, in.Coins.SP, in.Coins.GP, in.Coins.PP} {
			if c < 0 {
				return fmt.Errorf("coin amounts must be >= 0")
			}
		}
		return nil
	}
	if IsZeroCurrency(in.Coins) {
		return fmt.Errorf("coins must not be all zero")
	}
	switch in.Kind {
	case LedgerAssign:
		if !validCharOwner(in.To) {
			return fmt.Errorf("assign: to must be a CHARACTER#<id> owner")
		}
		return nonNeg()
	case LedgerSplit:
		if len(in.Among) == 0 {
			return fmt.Errorf("split: among must list at least one owner")
		}
		for _, o := range in.Among {
			if !validCharOwner(o) {
				return fmt.Errorf("split: among must be CHARACTER#<id> owners (got %q)", o)
			}
		}
		return nonNeg()
	case LedgerAdjust:
		if in.Owner != OwnerPool && !validCharOwner(in.Owner) {
			return fmt.Errorf("adjust: owner must be %q or CHARACTER#<id>", OwnerPool)
		}
		return nil // adjust allows negative coins (a signed correction)
	default:
		return fmt.Errorf("invalid kind %q (want assign/split/adjust)", in.Kind)
	}
}

// BuildLedgerEntry constructs the ledger entry with server-built signed
// allocations for a validated LedgerInput. Pure. Assumes in.Validate passed.
func BuildLedgerEntry(in LedgerInput, id string, now time.Time) LedgerEntry {
	e := LedgerEntry{ID: id, Kind: in.Kind, Coins: in.Coins, Note: in.Note, At: now}
	switch in.Kind {
	case LedgerAssign:
		e.Allocations = []Allocation{{Owner: OwnerPool, Coins: Neg(in.Coins)}, {Owner: in.To, Coins: in.Coins}}
	case LedgerSplit:
		e.Allocations = EvenSplit(in.Coins, dedup(in.Among))
	case LedgerAdjust:
		e.Allocations = []Allocation{{Owner: in.Owner, Coins: in.Coins}}
	}
	return e
}

// dedup returns owners with duplicates removed, preserving first-seen order.
func dedup(owners []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(owners))
	for _, o := range owners {
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out
}

// ItemInput is the client-writable shape for one released item. Server-owned
// fields (id, owner, status, identified, history) are not here — the handler maps
// a validated input onto a server-owned Item.
type ItemInput struct {
	Ref        ContentRef `json:"ref"`
	Variant    string     `json:"variant,omitempty"`
	Name       string     `json:"name"`
	Qty        int        `json:"qty"`
	Masked     bool       `json:"masked"`
	MaskLabel  string     `json:"mask_label,omitempty"`
	IdentifyDC int        `json:"identify_dc,omitempty"`
	SaleClass  SaleClass  `json:"sale_class,omitempty"`
	ValueCp    *int       `json:"value_cp,omitempty"` // per unit; see Item.ValueCp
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

// MaxReleaseItems keeps a release (its items + one ledger entry) inside one
// DynamoDB transaction, which holds at most 100 actions.
const MaxReleaseItems = 99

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
	if len(in.Items) > MaxReleaseItems {
		return fmt.Errorf("a release holds at most %d items", MaxReleaseItems)
	}
	for i := range in.Items {
		if in.Items[i].Ref.isEmpty() {
			return fmt.Errorf("item[%d]: ref must reference content (entry_id, game_id, base, or json)", i)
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

// validOwner reports whether o is a trade/transfer-valid owner: the party pool or
// a non-empty CHARACTER#<id>.
func validOwner(o string) bool { return o == OwnerPool || validCharOwner(o) }

// CanCover reports whether balance covers coins in every denomination paid (no
// cross-denomination conversion — each must independently suffice). A denomination
// not being paid isn't checked, so a negative sp balance doesn't block paying gp.
// The exact-change coin rule; see Party.Covers.
func CanCover(balance, coins Currency) bool {
	ok := func(have, pay int) bool { return pay <= 0 || have >= pay }
	return ok(balance.CP, coins.CP) && ok(balance.SP, coins.SP) &&
		ok(balance.GP, coins.GP) && ok(balance.PP, coins.PP)
}

// Trade status lifecycle: offered → accepted | declined | cancelled (terminal).
const (
	TradeOffered   = "offered"
	TradeAccepted  = "accepted"
	TradeDeclined  = "declined"
	TradeCancelled = "cancelled"
)

var validTradeStatuses = map[string]bool{
	TradeOffered: true, TradeAccepted: true, TradeDeclined: true, TradeCancelled: true,
}

// Trade is a proposed move of items + coins from one owner to another
// (PK PARTY#<game_id>, SK TRADE#<ulid>). It is resolved by accept/decline/cancel;
// only an accept transfers anything. ResolvedAt is set when it leaves "offered".
type Trade struct {
	ID         string      `json:"id"`
	From       string      `json:"from"`
	To         string      `json:"to"`
	ItemIDs    []string    `json:"item_ids,omitempty"` // every traded item, whole or part (legacy readers)
	Items      []TradeItem `json:"items,omitempty"`    // with quantities; absent on trades from before nwfu
	Coins      Currency    `json:"coins"`
	Status     string      `json:"status"`
	Note       string      `json:"note,omitempty"`
	CreatedAt  time.Time   `json:"created_at"`
	ResolvedAt *time.Time  `json:"resolved_at,omitempty"`
}

// TradeItem is one line of a trade: an item and how many of its qty move. Qty 0
// (omitted) moves the whole item; 1..qty-1 splits it on accept (nwfu).
type TradeItem struct {
	ID  string `json:"id"`
	Qty int    `json:"qty,omitempty"`
}

// Lines is the trade's items with quantities, reading a pre-nwfu trade's
// item_ids as whole items.
func (t Trade) Lines() []TradeItem {
	if len(t.Items) > 0 {
		return t.Items
	}
	out := make([]TradeItem, len(t.ItemIDs))
	for i, id := range t.ItemIDs {
		out[i] = TradeItem{ID: id}
	}
	return out
}

// MaxTradeItems keeps an accepted trade inside one DynamoDB transaction (at most
// 100 actions): the trade, a ledger entry and the owner's trade-version row, plus
// one write per item and one more per item split. Items + partial lines count
// against it.
const MaxTradeItems = 97

// TradeInput is the POST /trades body: who's moving what to whom.
type TradeInput struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	ItemIDs []string `json:"item_ids,omitempty"` // legacy: whole items
	// Items moves part of an item: qty omitted is the whole item, else 1..its qty.
	// Send items or item_ids, not both.
	Items []TradeItemInput `json:"items,omitempty"`
	Coins Currency         `json:"coins"`
	Note  string           `json:"note,omitempty"`
	// ClientULID, when supplied, becomes the trade's id and makes the offer
	// idempotent: a replay returns the prior trade instead of creating a duplicate.
	ClientULID string `json:"client_ulid,omitempty"`
}

// TradeItemInput is one items[] entry of a trade offer.
type TradeItemInput struct {
	ID  string `json:"id"`
	Qty *int   `json:"qty,omitempty"`
}

// Validate normalizes and checks a trade offer in place: legacy item_ids
// (deduped) become whole-item Items. A trade must move something: at least one
// item or a non-zero coin amount.
func (in *TradeInput) Validate() error {
	if !validOwner(in.From) {
		return fmt.Errorf("from must be %q or CHARACTER#<id>", OwnerPool)
	}
	if !validOwner(in.To) {
		return fmt.Errorf("to must be %q or CHARACTER#<id>", OwnerPool)
	}
	if in.From == in.To {
		return fmt.Errorf("from and to must differ")
	}
	for _, c := range []int{in.Coins.CP, in.Coins.SP, in.Coins.GP, in.Coins.PP} {
		if c < 0 {
			return fmt.Errorf("coin amounts must be >= 0")
		}
	}
	for _, id := range in.ItemIDs {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("item_ids must not contain empty values")
		}
	}
	if len(in.ItemIDs) > 0 && len(in.Items) > 0 {
		return fmt.Errorf("send items or item_ids, not both")
	}
	if len(in.Items) == 0 {
		for _, id := range dedup(in.ItemIDs) {
			in.Items = append(in.Items, TradeItemInput{ID: id})
		}
	}
	in.ItemIDs = nil
	seen := map[string]bool{}
	actions := 0
	for _, l := range in.Items {
		if strings.TrimSpace(l.ID) == "" {
			return fmt.Errorf("items must not contain empty ids")
		}
		if seen[l.ID] {
			return fmt.Errorf("item %s appears more than once", l.ID)
		}
		seen[l.ID] = true
		actions++
		if l.Qty != nil {
			if *l.Qty < 1 {
				return fmt.Errorf("item %s: qty must be >= 1", l.ID)
			}
			actions++ // may split: one more write on accept
		}
	}
	if actions > MaxTradeItems {
		return fmt.Errorf("a trade moves at most %d items (a part of an item counts twice)", MaxTradeItems)
	}
	if len(in.Items) == 0 && IsZeroCurrency(in.Coins) {
		return fmt.Errorf("a trade must move at least one item or some coins")
	}
	return nil
}

// SplitItem takes n of it's qty (0 < n < it.Qty) into a new item partID owned by
// to: the same identity (ref, name, mask, identified, sale class and percent) but
// never listed for sale, since that was the sender's intent. Both lots record the
// split. Pure; the caller writes both in one transaction (nwfu).
func SplitItem(it Item, n int, partID, to, note string, now time.Time) (src, part Item, err error) {
	if n < 1 || n >= it.Qty {
		return Item{}, Item{}, fmt.Errorf("split %d of %d: must leave at least one", n, it.Qty)
	}
	src = it
	src.Qty = it.Qty - n
	src.History = append(append([]ItemEvent(nil), it.History...), ItemEvent{At: now, Kind: "split", Note: fmt.Sprintf("split %d to %s", n, partID)})
	part = it
	part.ID = partID
	part.Qty = n
	part.ForSale = false
	part.History = append(append([]ItemEvent(nil), it.History...), ItemEvent{At: now, Kind: "split", Note: "split from " + it.ID})
	if to != part.Owner {
		if part, err = ApplyItemUpdate(part, ItemUpdate{Owner: &to, Note: &note}, now); err != nil {
			return Item{}, Item{}, err
		}
	}
	return src, part, nil
}

// ErrAlreadySold is returned by ApplySale for an item whose status is already sold.
var ErrAlreadySold = errors.New("item is already sold")

// SellInput is the POST /items/{itemID}/sell body. The GM enters the coins the
// sale raised, because the API holds no prices. ClientULID becomes the sale
// ledger entry's id, which makes the sale idempotent.
type SellInput struct {
	ClientULID string   `json:"client_ulid"`
	Coins      Currency `json:"coins"`
	Note       string   `json:"note,omitempty"`
	// Qty sells part of the lot (1..its qty); omitted sells it all. A part is split
	// off as a new item whose id is ClientULID, and that item is the one sold (nwfu).
	Qty *int `json:"qty,omitempty"`
}

// Validate checks the sell request. A zero-coin sale is allowed: the GM may give
// away worthless loot.
func (in *SellInput) Validate() error {
	if strings.TrimSpace(in.ClientULID) == "" {
		return fmt.Errorf("client_ulid is required")
	}
	for _, c := range []int{in.Coins.CP, in.Coins.SP, in.Coins.GP, in.Coins.PP} {
		if c < 0 {
			return fmt.Errorf("coin amounts must be >= 0")
		}
	}
	if in.Qty != nil && *in.Qty < 1 {
		return fmt.Errorf("qty must be >= 1")
	}
	return nil
}

// ErrShort is returned for a partial trade or sale of more than an item holds.
type ErrShort struct {
	ID        string
	Has, Want int
}

func (e ErrShort) Error() string {
	return fmt.Sprintf("item %s has only %d, not %d", e.ID, e.Has, e.Want)
}

// ApplyPartialSale sells in.Qty of it: the whole lot via ApplySale when Qty is
// omitted or all of it, else a part split off as item in.ClientULID (it keeps the
// rest). Returns the lot as it should be written, the new part (nil when unsplit)
// and the sale entry, which names the item actually sold. Pure.
func ApplyPartialSale(it Item, in SellInput, now time.Time, creditTo string) (lot Item, part *Item, entry LedgerEntry, err error) {
	if in.Qty == nil || *in.Qty == it.Qty {
		lot, entry, err = ApplySale(it, in, now, creditTo)
		return lot, nil, entry, err
	}
	if it.Status == StatusSold {
		return Item{}, nil, LedgerEntry{}, ErrAlreadySold
	}
	if *in.Qty > it.Qty {
		return Item{}, nil, LedgerEntry{}, ErrShort{it.ID, it.Qty, *in.Qty}
	}
	src, p, err := SplitItem(it, *in.Qty, in.ClientULID, it.Owner, "", now)
	if err != nil {
		return Item{}, nil, LedgerEntry{}, err
	}
	sold, entry, err := ApplySale(p, in, now, creditTo)
	if err != nil {
		return Item{}, nil, LedgerEntry{}, err
	}
	return src, &sold, entry, nil
}

// ApplySale returns the sold item and the sale ledger entry for it. The coins go
// to creditTo: the item's owner by default, or the pool when the party says so
// (Party.SaleCredit). It is pure and never mutates it.
func ApplySale(it Item, in SellInput, now time.Time, creditTo string) (Item, LedgerEntry, error) {
	if it.Status == StatusSold {
		return Item{}, LedgerEntry{}, ErrAlreadySold
	}
	out := it
	out.History = append(append([]ItemEvent(nil), it.History...), ItemEvent{At: now, Kind: "sold", Note: in.Note})
	out.Status = StatusSold
	out.ForSale = false
	entry := LedgerEntry{
		ID:          in.ClientULID,
		Kind:        LedgerSale,
		Coins:       in.Coins,
		Allocations: []Allocation{{Owner: creditTo, Coins: in.Coins}},
		Note:        in.Note,
		At:          now,
		ItemIDs:     []string{it.ID},
	}
	return out, entry, nil
}
