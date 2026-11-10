package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/521studios/party-treasure-api/internal/model"
)

func sellPath(id string) string { return itemPath(id) + "/sell" }

func poolGP(t *testing.T, h *handler) int {
	t.Helper()
	var tv treasureResult
	_ = json.Unmarshal(do(t, partyRoutes(h), http.MethodGet, treasurePath, "").Body.Bytes(), &tv)
	return tv.Balances[model.OwnerPool].GP
}

func TestSell_HappyPathCreditsPoolOnce(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	id := seedItem(t, gm)
	body := `{"client_ulid":"SALE1","coins":{"gp":7},"note":"to the smith"}`

	rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(id), body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("sell = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	var res sellResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.Item.Status != model.StatusSold || res.Item.ForSale {
		t.Fatalf("item not sold: %+v", res.Item)
	}
	if last := res.Item.History[len(res.Item.History)-1]; last.Kind != "sold" || last.Note != "to the smith" {
		t.Fatalf("last history = %+v, want sold event with the note", last)
	}
	if res.Ledger.ID != "SALE1" || res.Ledger.Kind != model.LedgerSale || res.Ledger.Coins.GP != 7 {
		t.Fatalf("ledger = %+v", res.Ledger)
	}
	if got := poolGP(t, gm); got != 7 {
		t.Fatalf("pool gp = %d, want 7", got)
	}

	// A replay with the same client_ulid returns the prior sale and pays nothing more.
	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(id), body); rec.Code != http.StatusOK {
		t.Fatalf("replay = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	// A second sale under a new id is refused: the item is already sold.
	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(id), `{"client_ulid":"SALE2","coins":{"gp":7}}`); rec.Code != http.StatusConflict {
		t.Fatalf("resell = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if got := poolGP(t, gm); got != 7 {
		t.Fatalf("pool gp after replay and resell = %d, want 7", got)
	}
}

func TestSell_AssignedItemPaysItsOwner(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	id := seedItem(t, gm)
	if rec := do(t, partyRoutes(gm), http.MethodPatch, itemPath(id), `{"owner":"CHARACTER#9"}`); rec.Code != http.StatusOK {
		t.Fatalf("assign = %d; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(id), `{"client_ulid":"SALE1","coins":{"sp":3}}`); rec.Code != http.StatusCreated {
		t.Fatalf("sell = %d; body=%s", rec.Code, rec.Body)
	}
	var tv treasureResult
	_ = json.Unmarshal(do(t, partyRoutes(gm), http.MethodGet, treasurePath, "").Body.Bytes(), &tv)
	if tv.Balances["CHARACTER#9"].SP != 3 || tv.Balances[model.OwnerPool].SP != 0 {
		t.Fatalf("balances = %+v, want 3 sp to CHARACTER#9 and none to the pool", tv.Balances)
	}
}

func TestSell_Rejections(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	id := seedItem(t, gm) // seeded by the release whose client_ulid is "SEED"
	for name, tc := range map[string]struct {
		path, body string
		want       int
	}{
		"unknown item":          {sellPath("NOPE"), `{"client_ulid":"S1","coins":{"gp":1}}`, http.StatusNotFound},
		"missing client_ulid":   {sellPath(id), `{"coins":{"gp":1}}`, http.StatusBadRequest},
		"negative coins":        {sellPath(id), `{"client_ulid":"S1","coins":{"gp":-1}}`, http.StatusBadRequest},
		"unknown field":         {sellPath(id), `{"client_ulid":"S1","price":1}`, http.StatusBadRequest},
		"id of a release entry": {sellPath(id), `{"client_ulid":"SEED","coins":{"gp":1}}`, http.StatusConflict},
	} {
		if rec := do(t, partyRoutes(gm), http.MethodPost, tc.path, tc.body); rec.Code != tc.want {
			t.Fatalf("%s: = %d, want %d; body=%s", name, rec.Code, tc.want, rec.Body)
		}
	}
	if got := poolGP(t, gm); got != 0 {
		t.Fatalf("pool gp after rejected sales = %d, want 0", got)
	}

	player, _ := newHandler(t, false, 0)
	if rec := do(t, partyRoutes(player), http.MethodPost, sellPath(id), `{"client_ulid":"S1","coins":{"gp":1}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("non-GM sell = %d, want 403", rec.Code)
	}
}

func TestLedger_MoveCollidingWithSaleIs409(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	id := seedItem(t, gm)
	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(id), `{"client_ulid":"SALE1","coins":{"gp":4}}`); rec.Code != http.StatusCreated {
		t.Fatalf("sell = %d; body=%s", rec.Code, rec.Body)
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, "/api/party/parties/g1/ledger",
		`{"kind":"assign","client_ulid":"SALE1","to":"CHARACTER#1","coins":{"gp":4}}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("move reusing a sale's id = %d, want 409; body=%s", rec.Code, rec.Body)
	}
}
