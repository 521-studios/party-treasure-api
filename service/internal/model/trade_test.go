package model

import "testing"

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
	if len(in.ItemIDs) != 2 || in.ItemIDs[0] != "i1" || in.ItemIDs[1] != "i2" {
		t.Fatalf("item_ids not deduped (first-seen order): %v", in.ItemIDs)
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
