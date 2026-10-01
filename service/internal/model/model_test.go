package model

import (
	"encoding/json"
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

	bad := []Item{
		{Qty: 0},                    // qty < 1
		{Qty: 1, SaleClass: "junk"}, // invalid sale_class
		{Qty: 1, Owner: "GUILD#7"},  // bad owner prefix
		{Qty: 1, Status: "lost"},    // invalid status
		{Qty: 1, SalePercent: -5},   // negative percent
		{Qty: 1, IdentifyDC: -1},    // negative identify dc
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
