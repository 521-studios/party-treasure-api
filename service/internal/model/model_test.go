package model

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func heldItem() Item {
	return Item{
		ID:          "i1",
		Ref:         ContentRef{GameID: "Weapons:1"},
		Name:        "Longsword",
		Qty:         1,
		Owner:       OwnerPool,
		SalePercent: 50,
		SaleClass:   SaleNormal,
		Status:      StatusHeld,
		History:     []ItemEvent{{At: time.Unix(0, 0).UTC(), Kind: "released"}},
	}
}

func kinds(evs []ItemEvent) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Kind
	}
	return out
}

func TestApplyItemUpdate_OwnerChangeAppendsAssigned(t *testing.T) {
	now := time.Now().UTC()
	got, err := ApplyItemUpdate(heldItem(), ItemUpdate{Owner: ptr("CHARACTER#7")}, now)
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if got.Owner != "CHARACTER#7" {
		t.Fatalf("owner = %q, want CHARACTER#7", got.Owner)
	}
	if len(got.History) != 2 {
		t.Fatalf("history = %v, want one appended event", kinds(got.History))
	}
	last := got.History[1]
	if last.Kind != "assigned" || last.Note != "CHARACTER#7" || !last.At.Equal(now) {
		t.Fatalf("assigned event wrong: %+v", last)
	}
}

func TestApplyItemUpdate_StatusChange(t *testing.T) {
	got, err := ApplyItemUpdate(heldItem(), ItemUpdate{Status: ptr(StatusAssigned)}, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if got.Status != StatusAssigned || got.History[len(got.History)-1].Kind != "status:assigned" {
		t.Fatalf("status change not recorded: %+v", got.History)
	}
}

func TestApplyItemUpdate_ForSaleAndIdentified(t *testing.T) {
	got, err := ApplyItemUpdate(heldItem(), ItemUpdate{ForSale: ptr(true), Identified: ptr(true)}, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if !got.ForSale || !got.Identified {
		t.Fatalf("fields not applied: %+v", got)
	}
	want := []string{"released", "listed", "identified"}
	if k := kinds(got.History); len(k) != 3 || k[1] != want[1] || k[2] != want[2] {
		t.Fatalf("history = %v, want %v", k, want)
	}
}

func TestApplyItemUpdate_UnlistAndUnidentify(t *testing.T) {
	it := heldItem()
	it.ForSale = true
	it.Identified = true
	got, err := ApplyItemUpdate(it, ItemUpdate{ForSale: ptr(false), Identified: ptr(false)}, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if got.ForSale || got.Identified {
		t.Fatalf("fields not cleared: %+v", got)
	}
	want := []string{"released", "unlisted", "unidentified"}
	if k := kinds(got.History); len(k) != 3 || k[1] != want[1] || k[2] != want[2] {
		t.Fatalf("history = %v, want %v", k, want)
	}
}

// Empty sentinels normalize (owner ""→POOL, status ""→held) in Validate, so they
// must not log spurious/malformed history — history is derived from the net change.
func TestApplyItemUpdate_EmptySentinelsNoSpuriousHistory(t *testing.T) {
	// owner:"" / status:"" on an already-POOL/held item → no net change, no events.
	got, err := ApplyItemUpdate(heldItem(), ItemUpdate{Owner: ptr(""), Status: ptr("")}, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if k := kinds(got.History); len(k) != 1 || k[0] != "released" {
		t.Fatalf("spurious history for empty sentinels: %v", k)
	}
	if got.Owner != OwnerPool || got.Status != StatusHeld {
		t.Fatalf("normalization wrong: owner=%q status=%q", got.Owner, got.Status)
	}
	// owner:"" on a CHARACTER-held item un-assigns to POOL → a correct "assigned" POOL event.
	assigned := heldItem()
	assigned.Owner = "CHARACTER#3"
	got2, err := ApplyItemUpdate(assigned, ItemUpdate{Owner: ptr("")}, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	last := got2.History[len(got2.History)-1]
	if got2.Owner != OwnerPool || last.Kind != "assigned" || last.Note != OwnerPool {
		t.Fatalf("un-assign to pool wrong: owner=%q event=%+v", got2.Owner, last)
	}
}

func TestApplyItemUpdate_PureTreasureKeeps100(t *testing.T) {
	it := heldItem()
	it.SaleClass = SalePureTreasure
	it.SalePercent = 100
	// An unrelated change (name) must not let sale_percent drift off 100.
	got, err := ApplyItemUpdate(it, ItemUpdate{Name: ptr("Gold Bar")}, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if got.SalePercent != 100 {
		t.Fatalf("pure_treasure sale_percent = %d, want 100", got.SalePercent)
	}
}

func TestApplyItemUpdate_InvalidStatusErrorsNoMutation(t *testing.T) {
	in := heldItem()
	origLen := len(in.History)
	_, err := ApplyItemUpdate(in, ItemUpdate{Status: ptr("lost")}, time.Now().UTC())
	if err == nil {
		t.Fatal("invalid status: expected error")
	}
	if len(in.History) != origLen || in.Status != StatusHeld {
		t.Fatalf("input mutated on error: %+v", in)
	}
}

func TestApplyItemUpdate_DoesNotMutateInput(t *testing.T) {
	in := heldItem()
	origLen := len(in.History)
	got, err := ApplyItemUpdate(in, ItemUpdate{Owner: ptr("CHARACTER#9")}, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if len(in.History) != origLen || in.Owner != OwnerPool {
		t.Fatalf("input mutated: %+v", in)
	}
	if len(got.History) == origLen {
		t.Fatal("output did not gain an event")
	}
}

func TestApplyItemUpdate_NoOpAppendsNoHistory(t *testing.T) {
	in := heldItem()
	// Set every field to its current value → no change.
	up := ItemUpdate{Owner: ptr(in.Owner), ForSale: ptr(in.ForSale), SalePercent: ptr(in.SalePercent),
		Status: ptr(in.Status), Identified: ptr(in.Identified), Name: ptr(in.Name)}
	got, err := ApplyItemUpdate(in, up, time.Now().UTC())
	if err != nil {
		t.Fatalf("ApplyItemUpdate: %v", err)
	}
	if len(got.History) != len(in.History) {
		t.Fatalf("no-op appended history: %v", kinds(got.History))
	}
}

func TestApplyItemUpdate_NoteLandsOnEvent(t *testing.T) {
	// With a meaningful change, note rides the primary (owner) event.
	got, _ := ApplyItemUpdate(heldItem(), ItemUpdate{Owner: ptr("CHARACTER#3"), Note: ptr("to the fighter")}, time.Now().UTC())
	ev := got.History[len(got.History)-1]
	if ev.Kind != "assigned" || ev.Note != "to the fighter" {
		t.Fatalf("note did not land on the assigned event: %+v", ev)
	}

	// With no other change, a note alone appends a standalone "note" event.
	got, _ = ApplyItemUpdate(heldItem(), ItemUpdate{Note: ptr("just a reminder")}, time.Now().UTC())
	ev = got.History[len(got.History)-1]
	if ev.Kind != "note" || ev.Note != "just a reminder" {
		t.Fatalf("standalone note event wrong: %+v", ev)
	}
}

func maskedUnidentified() Item {
	return Item{
		ID:         "i1",
		Ref:        ContentRef{GameID: "Weapons:flaming-longsword"},
		Variant:    "Striking (Greater)",
		Name:       "Flaming Longsword",
		Qty:        1,
		Masked:     true,
		MaskLabel:  "a warm-to-the-touch sword",
		IdentifyDC: 20,
		Identified: false,
		Owner:      OwnerPool,
		Status:     StatusHeld,
	}
}

func TestMaskItemFor_GMSeesEverything(t *testing.T) {
	in := maskedUnidentified()
	got := MaskItemFor(in, true)
	if got.Name != in.Name || got.Ref.GameID != in.Ref.GameID {
		t.Fatalf("GM view was masked: %+v", got)
	}
}

func TestMaskItemFor_NonGMMaskedUnidentifiedIsStripped(t *testing.T) {
	in := maskedUnidentified()
	got := MaskItemFor(in, false)
	if !got.Ref.isEmpty() {
		t.Fatalf("ref not blanked for non-GM: %+v", got.Ref)
	}
	if got.Variant != "" {
		t.Fatalf("variant not blanked for non-GM: %q", got.Variant)
	}
	if got.Name != in.MaskLabel {
		t.Fatalf("name = %q, want mask label %q", got.Name, in.MaskLabel)
	}
	// The input must not be mutated — masking is a pure copy.
	if in.Ref.isEmpty() || in.Name != "Flaming Longsword" {
		t.Fatalf("MaskItemFor mutated its input: %+v", in)
	}
}

func TestMaskItemFor_NonGMBlankLabelGetsDefault(t *testing.T) {
	in := maskedUnidentified()
	in.MaskLabel = "   "
	got := MaskItemFor(in, false)
	if got.Name != "Unidentified Item" {
		t.Fatalf("blank mask label → name %q, want %q", got.Name, "Unidentified Item")
	}
}

func TestMaskItemFor_NonGMIdentifiedNotStripped(t *testing.T) {
	in := maskedUnidentified()
	in.Identified = true
	got := MaskItemFor(in, false)
	if got.Name != in.Name || got.Ref.GameID != in.Ref.GameID {
		t.Fatalf("identified item was masked for non-GM: %+v", got)
	}
}

func TestMaskItemFor_NonGMUnmaskedNotStripped(t *testing.T) {
	in := maskedUnidentified()
	in.Masked = false
	got := MaskItemFor(in, false)
	if got.Name != in.Name || got.Ref.GameID != in.Ref.GameID {
		t.Fatalf("unmasked item was masked for non-GM: %+v", got)
	}
}

func TestItemValidate_PureTreasureForces100(t *testing.T) {
	it := Item{Qty: 3, SaleClass: SalePureTreasure, SalePercent: 40, Owner: OwnerPool, Status: StatusHeld}
	if err := it.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if it.SalePercent != 100 {
		t.Fatalf("pure_treasure sale_percent = %d, want 100", it.SalePercent)
	}
}

func TestItemValidate_DefaultsAndRejects(t *testing.T) {
	// Defaults fill in on a bare valid item.
	it := Item{Qty: 1}
	if err := it.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if it.SaleClass != SaleNormal || it.Owner != OwnerPool || it.Status != StatusHeld {
		t.Fatalf("defaults not applied: %+v", it)
	}

	neg := -1
	bad := []Item{
		{Qty: 0},                    // qty < 1
		{Qty: 1, SaleClass: "junk"}, // invalid sale_class
		{Qty: 1, Owner: "GUILD#7"},  // bad owner prefix
		{Qty: 1, Status: "lost"},    // invalid status
		{Qty: 1, SalePercent: -5},   // negative percent
		{Qty: 1, IdentifyDC: -1},    // negative identify dc
		{Qty: 1, ValueCp: &neg},     // negative realized value
	}
	for i, it := range bad {
		if err := it.Validate(); err == nil {
			t.Fatalf("bad[%d] %+v: expected error", i, it)
		}
	}
}

// A character owner is accepted.
func TestItemValidate_CharacterOwner(t *testing.T) {
	it := Item{Qty: 1, Owner: "CHARACTER#42"}
	if err := it.Validate(); err != nil {
		t.Fatalf("character owner rejected: %v", err)
	}
}

// ReleaseInput validation covers the request envelope.
func TestReleaseInputValidate(t *testing.T) {
	ok := ReleaseInput{
		ClientULID: "01J000000000000000000000AB",
		Items:      []ItemInput{{Ref: ContentRef{GameID: "g"}, Qty: 1}},
		Coins:      Currency{GP: 10},
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid release rejected: %v", err)
	}

	// The cap is exactly MaxReleaseItems: 99 fits a transaction, 100 does not.
	items := func(n int) []ItemInput {
		out := make([]ItemInput, n)
		for i := range out {
			out[i] = ItemInput{Ref: ContentRef{GameID: "g"}, Qty: 1}
		}
		return out
	}
	full := ReleaseInput{ClientULID: "x", Items: items(MaxReleaseItems)}
	if err := full.Validate(); err != nil {
		t.Fatalf("release of exactly %d items rejected: %v", MaxReleaseItems, err)
	}
	over := ReleaseInput{ClientULID: "x", Items: items(MaxReleaseItems + 1)}
	if err := over.Validate(); err == nil {
		t.Fatalf("release of %d items accepted", MaxReleaseItems+1)
	}

	bad := []ReleaseInput{
		{}, // no client_ulid
		{ClientULID: "x", Items: []ItemInput{{Qty: 1}}},                                                  // item ref empty
		{ClientULID: "x", Items: []ItemInput{{Ref: ContentRef{GameID: "g"}}}},                            // qty < 1
		{ClientULID: "x", Coins: Currency{GP: -1}},                                                       // negative coin
		{ClientULID: "x", Items: []ItemInput{{Ref: ContentRef{GameID: "g"}, Qty: 1, SaleClass: "junk"}}}, // bad sale_class
	}
	for i, in := range bad {
		if err := in.Validate(); err == nil {
			t.Fatalf("bad release[%d] %+v: expected error", i, in)
		}
	}
}

// --- slice 3: currency + ledger ---

func TestCurrencyHelpers(t *testing.T) {
	a := Currency{CP: 1, SP: 2, GP: 3, PP: 4}
	b := Currency{CP: 10, SP: 20, GP: 30, PP: 40}
	if got := Add(a, b); got != (Currency{CP: 11, SP: 22, GP: 33, PP: 44}) {
		t.Fatalf("Add = %+v", got)
	}
	if got := Neg(a); got != (Currency{CP: -1, SP: -2, GP: -3, PP: -4}) {
		t.Fatalf("Neg = %+v", got)
	}
	if !IsZeroCurrency(Currency{}) || IsZeroCurrency(a) {
		t.Fatal("IsZeroCurrency wrong")
	}
}

// netOf sums a slice of allocations into a single currency, for net-zero checks.
func netOf(allocs []Allocation) Currency {
	var sum Currency
	for _, a := range allocs {
		sum = Add(sum, a.Coins)
	}
	return sum
}

func TestEvenSplit_EvenDivide(t *testing.T) {
	got := EvenSplit(Currency{GP: 90}, []string{"CHARACTER#1", "CHARACTER#2", "CHARACTER#3"})
	// one POOL debit + 3 credits, net zero, each char gets 30gp.
	if len(got) != 4 {
		t.Fatalf("allocs = %+v, want 4", got)
	}
	if got[0].Owner != OwnerPool || got[0].Coins != (Currency{GP: -90}) {
		t.Fatalf("pool debit wrong: %+v", got[0])
	}
	for _, a := range got[1:] {
		if a.Coins != (Currency{GP: 30}) {
			t.Fatalf("share wrong for %s: %+v", a.Owner, a.Coins)
		}
	}
	if netOf(got) != (Currency{}) {
		t.Fatalf("net per denomination not zero: %+v", netOf(got))
	}
}

func TestEvenSplit_MixedDenominations(t *testing.T) {
	// 2gp + 90cp among 3: gp share 0 (remainder 2gp stays POOL), cp share 30
	// (debit 90cp, no remainder). Each denomination nets to zero independently.
	got := EvenSplit(Currency{GP: 2, CP: 90}, []string{"CHARACTER#1", "CHARACTER#2", "CHARACTER#3"})
	if got[0].Coins != (Currency{CP: -90}) { // GP:0 (not debited — remainder stays), CP:-90
		t.Fatalf("pool debit = %+v, want {CP:-90} (2gp remainder stays in POOL)", got[0].Coins)
	}
	for _, a := range got[1:] {
		if a.Coins != (Currency{CP: 30}) {
			t.Fatalf("share = %+v, want {CP:30}", a.Coins)
		}
	}
	if netOf(got) != (Currency{}) {
		t.Fatalf("net not zero per denomination: %+v", netOf(got))
	}
}

func TestEvenSplit_RemainderStaysPool(t *testing.T) {
	// 100gp / 3 = 33 each, debit 99, remainder 1gp never leaves POOL.
	got := EvenSplit(Currency{GP: 100}, []string{"CHARACTER#1", "CHARACTER#2", "CHARACTER#3"})
	if got[0].Coins != (Currency{GP: -99}) {
		t.Fatalf("pool debit = %+v, want -99gp (remainder 1 stays)", got[0].Coins)
	}
	for _, a := range got[1:] {
		if a.Coins != (Currency{GP: 33}) {
			t.Fatalf("share = %+v, want 33gp", a.Coins)
		}
	}
	if netOf(got) != (Currency{}) {
		t.Fatalf("net not zero: %+v", netOf(got))
	}
}

func TestEvenSplit_SingleOwnerAndEmpty(t *testing.T) {
	single := EvenSplit(Currency{GP: 10}, []string{"CHARACTER#1"})
	if len(single) != 2 || single[0].Coins != (Currency{GP: -10}) || single[1].Coins != (Currency{GP: 10}) {
		t.Fatalf("single-owner split wrong: %+v", single)
	}
	if EvenSplit(Currency{GP: 10}, nil) != nil {
		t.Fatal("empty owners must return nil")
	}
}

func TestBalances(t *testing.T) {
	entries := []LedgerEntry{
		// release: no allocations → credits POOL.
		{ID: "a", Kind: LedgerRelease, Coins: Currency{GP: 100}},
		// sale: no allocations → credits POOL.
		{ID: "b", Kind: LedgerSale, Coins: Currency{GP: 50}},
		// assign 30gp POOL→char1.
		{ID: "c", Kind: LedgerAssign, Coins: Currency{GP: 30},
			Allocations: []Allocation{{Owner: OwnerPool, Coins: Currency{GP: -30}}, {Owner: "CHARACTER#1", Coins: Currency{GP: 30}}}},
		// split 90gp among two chars (debit 90, +45 each).
		{ID: "d", Kind: LedgerSplit, Coins: Currency{GP: 90},
			Allocations: EvenSplit(Currency{GP: 90}, []string{"CHARACTER#1", "CHARACTER#2"})},
		// adjust: -5gp correction on char1.
		{ID: "e", Kind: LedgerAdjust, Coins: Currency{GP: -5},
			Allocations: []Allocation{{Owner: "CHARACTER#1", Coins: Currency{GP: -5}}}},
	}
	bal := Balances(entries)
	// POOL: +100 +50 -30 -90 = 30
	if bal[OwnerPool] != (Currency{GP: 30}) {
		t.Fatalf("POOL = %+v, want 30gp", bal[OwnerPool])
	}
	// char1: +30 +45 -5 = 70
	if bal["CHARACTER#1"] != (Currency{GP: 70}) {
		t.Fatalf("char1 = %+v, want 70gp", bal["CHARACTER#1"])
	}
	// char2: +45
	if bal["CHARACTER#2"] != (Currency{GP: 45}) {
		t.Fatalf("char2 = %+v, want 45gp", bal["CHARACTER#2"])
	}
}

// A split too small to divide into whole coins yields nil allocations (via
// BuildLedgerEntry→EvenSplit). Balances must NOT credit its Coins to POOL — the
// money was only ever redistributed, so an indivisible split is a no-op, not a
// 2gp injection.
func TestBalances_IndivisibleSplitDoesNotInflatePool(t *testing.T) {
	split := BuildLedgerEntry(LedgerInput{Kind: LedgerSplit, Among: []string{"CHARACTER#1", "CHARACTER#2", "CHARACTER#3"}, Coins: Currency{GP: 2}}, "L", time.Now().UTC())
	if len(split.Allocations) != 0 {
		t.Fatalf("expected nil allocations for an indivisible split, got %+v", split.Allocations)
	}
	entries := []LedgerEntry{
		{ID: "r", Kind: LedgerRelease, Coins: Currency{GP: 10}}, // POOL = 10
		split, // indivisible → no-op
	}
	bal := Balances(entries)
	if bal[OwnerPool] != (Currency{GP: 10}) {
		t.Fatalf("POOL = %+v, want 10gp (indivisible split must not inflate it)", bal[OwnerPool])
	}
}

func TestLedgerInputValidate(t *testing.T) {
	ok := []LedgerInput{
		{Kind: LedgerAssign, To: "CHARACTER#1", Coins: Currency{GP: 10}},
		{Kind: LedgerSplit, Among: []string{"CHARACTER#1", "CHARACTER#2"}, Coins: Currency{GP: 10}},
		{Kind: LedgerAdjust, Owner: OwnerPool, Coins: Currency{GP: 10}},
		{Kind: LedgerAdjust, Owner: "CHARACTER#1", Coins: Currency{GP: -5}}, // adjust allows negative
	}
	for i, in := range ok {
		if err := in.Validate(); err != nil {
			t.Fatalf("ok[%d] %+v rejected: %v", i, in, err)
		}
	}

	bad := []LedgerInput{
		{Kind: LedgerAssign, To: OwnerPool, Coins: Currency{GP: 10}},             // assign to POOL
		{Kind: LedgerAssign, To: "CHARACTER#1"},                                  // all-zero coins
		{Kind: LedgerAssign, To: "CHARACTER#1", Coins: Currency{GP: -1}},         // negative on assign
		{Kind: LedgerSplit, Coins: Currency{GP: 10}},                             // empty among
		{Kind: LedgerSplit, Among: []string{OwnerPool}, Coins: Currency{GP: 10}}, // POOL in among
		{Kind: LedgerSplit, Among: []string{"CHARACTER#1"}},                      // all-zero coins
		{Kind: LedgerAdjust, Owner: "GUILD#1", Coins: Currency{GP: 10}},          // bad owner
		{Kind: LedgerAdjust, Owner: OwnerPool},                                   // all-zero coins
		{Kind: "release", Coins: Currency{GP: 10}},                               // release not allowed here
		{Kind: "nonsense", Coins: Currency{GP: 10}},                              // unknown kind
	}
	for i, in := range bad {
		if err := in.Validate(); err == nil {
			t.Fatalf("bad[%d] %+v: expected error", i, in)
		}
	}
}

func TestBuildLedgerEntry(t *testing.T) {
	now := time.Now().UTC()

	assign := BuildLedgerEntry(LedgerInput{Kind: LedgerAssign, To: "CHARACTER#1", Coins: Currency{GP: 10}}, "L1", now)
	if assign.ID != "L1" || assign.Kind != LedgerAssign || assign.Coins != (Currency{GP: 10}) || !assign.At.Equal(now) {
		t.Fatalf("assign scalar fields wrong: %+v", assign)
	}
	want := []Allocation{{Owner: OwnerPool, Coins: Currency{GP: -10}}, {Owner: "CHARACTER#1", Coins: Currency{GP: 10}}}
	if len(assign.Allocations) != 2 || assign.Allocations[0] != want[0] || assign.Allocations[1] != want[1] {
		t.Fatalf("assign allocations = %+v, want %+v", assign.Allocations, want)
	}
	if netOf(assign.Allocations) != (Currency{}) {
		t.Fatalf("assign not net-zero: %+v", netOf(assign.Allocations))
	}

	// split dedups among before building.
	split := BuildLedgerEntry(LedgerInput{Kind: LedgerSplit, Among: []string{"CHARACTER#1", "CHARACTER#1", "CHARACTER#2"}, Coins: Currency{GP: 10}}, "L2", now)
	if len(split.Allocations) != 3 { // 1 pool debit + 2 unique chars
		t.Fatalf("split did not dedup: %+v", split.Allocations)
	}
	if netOf(split.Allocations) != (Currency{}) {
		t.Fatalf("split not net-zero: %+v", netOf(split.Allocations))
	}

	adjust := BuildLedgerEntry(LedgerInput{Kind: LedgerAdjust, Owner: "CHARACTER#1", Coins: Currency{GP: -5}}, "L3", now)
	if len(adjust.Allocations) != 1 || adjust.Allocations[0] != (Allocation{Owner: "CHARACTER#1", Coins: Currency{GP: -5}}) {
		t.Fatalf("adjust allocation wrong: %+v", adjust.Allocations)
	}
}

// ContentRef must round-trip a derived (composed) ref through the strict decoder,
// proving the shape is compatible with encounter-builder-api's released treasure.
func TestContentRef_DerivedRoundTrip(t *testing.T) {
	raw := `{"base":{"game_id":"Weapons:1"},"modifications":[{"rune":"flaming"}],"json":{"name":"Flaming Longsword"},"price_cp":6600}`
	var ref ContentRef
	if err := json.Unmarshal([]byte(raw), &ref); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if ref.Base == nil || ref.Base.GameID != "Weapons:1" || ref.PriceCp == nil || *ref.PriceCp != 6600 {
		t.Fatalf("derived ref not parsed: %+v", ref)
	}
	if ref.isEmpty() {
		t.Fatal("derived ref reported empty")
	}
}

func TestTradeInputCap(t *testing.T) {
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("I%d", i)
		}
		return out
	}
	full := TradeInput{From: OwnerPool, To: "CHARACTER#1", ItemIDs: ids(MaxTradeItems)}
	if err := full.Validate(); err != nil {
		t.Fatalf("trade of exactly %d items rejected: %v", MaxTradeItems, err)
	}
	over := TradeInput{From: OwnerPool, To: "CHARACTER#1", ItemIDs: ids(MaxTradeItems + 1)}
	if err := over.Validate(); err == nil {
		t.Fatalf("trade of %d items accepted", MaxTradeItems+1)
	}
}

func TestPartySaleCreditAndUpdate(t *testing.T) {
	if got := DefaultParty("g").SaleCredit("CHARACTER#1"); got != "CHARACTER#1" {
		t.Fatalf("default credit = %q, want the owner", got)
	}
	if got := (Party{}).Effective().SaleCredit("CHARACTER#1"); got != "CHARACTER#1" {
		t.Fatalf("a row saved before sale_proceeds existed credits %q, want the owner", got)
	}
	pool := ProceedsPool
	p, err := ApplyPartyUpdate(DefaultParty("g"), PartyUpdate{SaleProceeds: &pool})
	if err != nil || p.SaleCredit("CHARACTER#1") != OwnerPool || p.DefaultSalePercent != DefaultSalePercentFallback {
		t.Fatalf("pool update = %+v, %v", p, err)
	}
	for _, pct := range []int{0, 100} {
		v := pct
		if _, err := ApplyPartyUpdate(DefaultParty("g"), PartyUpdate{DefaultSalePercent: &v}); err != nil {
			t.Fatalf("%d%% rejected: %v", pct, err)
		}
	}
}

func TestPartyCovers(t *testing.T) {
	bal := Currency{GP: 18, SP: -10} // 17 gp of value, no sp on hand
	fungible, exact := DefaultParty("g"), DefaultParty("g")
	exact.CoinRule = CoinExact
	for _, c := range []struct {
		p     Party
		coins Currency
		want  bool
	}{
		{fungible, Currency{SP: 5}, true},
		{fungible, Currency{GP: 17}, true},
		{fungible, Currency{GP: 17, CP: 1}, false},
		{Party{}, Currency{SP: 5}, true}, // a row saved before coin_rule: fungible
		{exact, Currency{SP: 5}, false},
		{exact, Currency{GP: 18}, true},
		{fungible, Currency{PP: 1}, true},                 // 1 pp = 1000 cp ≤ 1700
		{fungible, Currency{PP: 1, GP: 7, CP: 1}, false},  // 1701 cp
		{fungible, Currency{PP: 9223372036854776}, false}, // 1000*pp would wrap negative
	} {
		if got := c.p.Covers(bal, c.coins); got != c.want {
			t.Errorf("%q covers %+v = %v, want %v", c.p.CoinRule, c.coins, got, c.want)
		}
	}
	if fungible.Covers(Currency{GP: -9223372036854775}, Currency{CP: 1}) {
		t.Error("an out-of-range balance wrapped to covered")
	}
	if _, err := ApplyPartyUpdate(fungible, PartyUpdate{CoinRule: ptr("barter")}); err == nil {
		t.Error("coin_rule barter accepted")
	}
}

func TestCleanNameAndValidID(t *testing.T) {
	if got, err := CleanName("  Crew  "); err != nil || got != "Crew" {
		t.Fatalf("CleanName trims: %q %v", got, err)
	}
	for _, bad := range []string{"", "   ", strings.Repeat("é", 101)} {
		if _, err := CleanName(bad); err == nil {
			t.Errorf("CleanName(%q) accepted", bad)
		}
	}
	if _, err := CleanName(strings.Repeat("é", 100)); err != nil {
		t.Errorf("100 runes refused: %v", err)
	}
	for id, want := range map[string]bool{"01JF0000000000000000000000": true, "a_b-C9": true, "": false, "a b": false, "a#b": false, strings.Repeat("x", 64): true, strings.Repeat("x", 65): false} {
		if ValidID(id) != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, !want, want)
		}
	}
}
