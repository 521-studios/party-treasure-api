package model

import (
	"testing"
	"time"
)

func TestRelinkEntry_MovesEachMappedBalanceOnly(t *testing.T) {
	bal := map[string]Currency{"CHARACTER#a": {GP: 5, SP: 3}, "CHARACTER#b": {}, "CHARACTER#npc": {GP: 9}, OwnerPool: {GP: 100}}
	e, ok := RelinkEntry(bal, map[string]string{"CHARACTER#a": "CHARACTER#1", "CHARACTER#b": "CHARACTER#2"}, "E1", time.Unix(0, 0))
	if !ok || e.Kind != LedgerRelink || e.ID != "E1" {
		t.Fatalf("entry = %+v ok=%v", e, ok)
	}
	want := []Allocation{{Owner: "CHARACTER#a", Coins: Currency{GP: -5, SP: -3}}, {Owner: "CHARACTER#1", Coins: Currency{GP: 5, SP: 3}}}
	if len(e.Allocations) != 2 || e.Allocations[0] != want[0] || e.Allocations[1] != want[1] {
		t.Fatalf("allocations = %+v", e.Allocations)
	}
	after := Balances([]LedgerEntry{{Kind: LedgerAssign, Allocations: []Allocation{{Owner: "CHARACTER#a", Coins: Currency{GP: 5, SP: 3}}}}, e})
	if !IsZeroCurrency(after["CHARACTER#a"]) || after["CHARACTER#1"] != (Currency{GP: 5, SP: 3}) {
		t.Fatalf("balances after relink = %+v", after)
	}
	if _, ok := RelinkEntry(bal, map[string]string{"CHARACTER#b": "CHARACTER#2"}, "E2", time.Unix(0, 0)); ok {
		t.Fatal("an entry for nobody's coins")
	}
}
