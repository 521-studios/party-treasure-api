package model

import (
	"fmt"
	"testing"
	"time"
)

func TestTradeInputValidate(t *testing.T) {
	cases := map[string]struct {
		in      TradeInput
		wantErr bool
	}{
		"valid items + coins": {
			in: TradeInput{From: OwnerPool, To: "CHARACTER#1", ItemIDs: []string{"i1"}, Coins: Currency{GP: 5}},
		},
		"valid coins only": {
			in: TradeInput{From: "CHARACTER#1", To: "CHARACTER#2", Coins: Currency{GP: 5}},
		},
		"valid items only": {
			in: TradeInput{From: "CHARACTER#1", To: OwnerPool, ItemIDs: []string{"i1"}},
		},
		"from == to": {
			in:      TradeInput{From: "CHARACTER#1", To: "CHARACTER#1", ItemIDs: []string{"i1"}},
			wantErr: true,
		},
		"nothing to move": {
			in:      TradeInput{From: OwnerPool, To: "CHARACTER#1"},
			wantErr: true,
		},
		"bad from owner": {
			in:      TradeInput{From: "bogus", To: "CHARACTER#1", ItemIDs: []string{"i1"}},
			wantErr: true,
		},
		"empty character id": {
			in:      TradeInput{From: "CHARACTER#", To: OwnerPool, ItemIDs: []string{"i1"}},
			wantErr: true,
		},
		"negative coins": {
			in:      TradeInput{From: OwnerPool, To: "CHARACTER#1", Coins: Currency{GP: -1}},
			wantErr: true,
		},
		"empty item id": {
			in:      TradeInput{From: OwnerPool, To: "CHARACTER#1", ItemIDs: []string{""}},
			wantErr: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.in.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestTradeInputValidate_DedupsItemIDs(t *testing.T) {
	in := TradeInput{From: OwnerPool, To: "CHARACTER#1", ItemIDs: []string{"i1", "i2", "i1"}}
	if err := in.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(in.Items) != 2 || in.Items[0].ID != "i1" || in.Items[1].ID != "i2" || in.Items[0].Qty != nil {
		t.Fatalf("item_ids not deduped into whole-item lines (first-seen order): %+v", in.Items)
	}
}

func TestTradeInputValidate_Items(t *testing.T) {
	one, zero := 1, 0
	base := func(items []TradeItemInput, ids ...string) TradeInput {
		return TradeInput{From: OwnerPool, To: "CHARACTER#1", Items: items, ItemIDs: ids}
	}
	for name, tc := range map[string]struct {
		in      TradeInput
		wantErr bool
	}{
		"part":         {base([]TradeItemInput{{ID: "i1", Qty: &one}}), false},
		"whole":        {base([]TradeItemInput{{ID: "i1"}}), false},
		"both forms":   {base([]TradeItemInput{{ID: "i1"}}, "i2"), true},
		"duplicate id": {base([]TradeItemInput{{ID: "i1"}, {ID: "i1", Qty: &one}}), true},
		"qty zero":     {base([]TradeItemInput{{ID: "i1", Qty: &zero}}), true},
		"empty id":     {base([]TradeItemInput{{ID: " "}}), true},
	} {
		t.Run(name, func(t *testing.T) {
			if err := tc.in.Validate(); (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err=%v, wantErr=%v", err, tc.wantErr)
			}
		})
	}
	// A part counts twice toward the transaction limit.
	var many []TradeItemInput
	for i := 0; i < MaxTradeItems/2+1; i++ {
		many = append(many, TradeItemInput{ID: fmt.Sprintf("i%d", i), Qty: &one})
	}
	if in := base(many); in.Validate() == nil {
		t.Fatalf("%d partial lines passed the %d-action limit", len(many), MaxTradeItems)
	}
}

func TestSplitItem(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	it := Item{ID: "src", Name: "Dagger", Qty: 5, Owner: OwnerPool, Status: StatusHeld, ForSale: true, SaleClass: SaleNormal, SalePercent: 50, Masked: true, MaskLabel: "blade"}
	src, part, err := SplitItem(it, 2, "new", "CHARACTER#1", "trade t1", now)
	if err != nil {
		t.Fatal(err)
	}
	if src.Qty != 3 || !src.ForSale || src.History[len(src.History)-1].Note != "split 2 to new" {
		t.Fatalf("source = %+v", src)
	}
	if part.ID != "new" || part.Qty != 2 || part.Owner != "CHARACTER#1" || part.ForSale || !part.Masked || part.MaskLabel != "blade" || part.Name != "Dagger" {
		t.Fatalf("part = %+v", part)
	}
	if part.History[0].Note != "split from src" {
		t.Fatalf("part history = %+v", part.History)
	}
	if it.Qty != 5 || len(it.History) != 0 {
		t.Fatalf("input mutated: %+v", it)
	}
	for _, n := range []int{0, 5, 6} {
		if _, _, err := SplitItem(it, n, "x", "CHARACTER#1", "", now); err == nil {
			t.Fatalf("split %d of 5 should fail", n)
		}
	}
}

func TestCanCover(t *testing.T) {
	bal := Currency{CP: 10, SP: 10, GP: 10, PP: 10}
	cases := map[string]struct {
		coins Currency
		want  bool
	}{
		"exact":                {coins: Currency{CP: 10, SP: 10, GP: 10, PP: 10}, want: true},
		"under in all":         {coins: Currency{CP: 1, SP: 1, GP: 1, PP: 1}, want: true},
		"zero":                 {coins: Currency{}, want: true},
		"over in cp":           {coins: Currency{CP: 11}, want: false},
		"over in pp only":      {coins: Currency{CP: 1, PP: 11}, want: false},
		"no cross-denom cover": {coins: Currency{GP: 11}, want: false}, // 10gp + plenty elsewhere still can't cover 11gp
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := CanCover(bal, tc.coins); got != tc.want {
				t.Fatalf("CanCover(%+v, %+v) = %v, want %v", bal, tc.coins, got, tc.want)
			}
		})
	}
	// A denomination not being paid isn't checked: owing sp doesn't block paying gp.
	owes := Currency{GP: 18, SP: -10}
	if !CanCover(owes, Currency{GP: 18}) || CanCover(owes, Currency{SP: 1}) {
		t.Fatal("CanCover with a negative unpaid denomination")
	}
}
