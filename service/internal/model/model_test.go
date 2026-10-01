package model

import (
	"encoding/json"
	"testing"
)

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
