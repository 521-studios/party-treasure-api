package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/521studios/party-treasure-api/internal/model"
)

const ledgerPath = "/api/party/parties/g1/ledger"

func postLedger(t *testing.T, router http.Handler, body string) (*httptest.ResponseRecorder, model.LedgerEntry) {
	t.Helper()
	rec := do(t, router, http.MethodPost, ledgerPath, body)
	var e model.LedgerEntry
	if rec.Code == http.StatusCreated {
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	return rec, e
}

func TestLedger_IdempotentByClientULID(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	body := `{"kind":"assign","to":"CHARACTER#1","coins":{"gp":10},"client_ulid":"CU1"}`

	rec1, e1 := postLedger(t, router, body)
	if rec1.Code != http.StatusCreated || e1.ID != "CU1" {
		t.Fatalf("first = %d id=%q, want 201 id=CU1; body=%s", rec1.Code, e1.ID, rec1.Body)
	}

	// Replay with the same client_ulid → 200 with the prior entry, no second move.
	rec2 := do(t, router, http.MethodPost, ledgerPath, body)
	if rec2.Code != http.StatusOK {
		t.Fatalf("replay = %d, want 200; body=%s", rec2.Code, rec2.Body)
	}
	var e2 model.LedgerEntry
	if err := json.Unmarshal(rec2.Body.Bytes(), &e2); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if e2.ID != "CU1" {
		t.Fatalf("replay id = %q, want CU1", e2.ID)
	}

	entries, err := h.cfg.Store.ListLedger(context.Background(), "g1")
	if err != nil {
		t.Fatalf("ListLedger: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("ledger has %d entries, want 1 (replay must not duplicate the money move)", len(entries))
	}
}

func TestLedger_AssignHappy(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	rec, e := postLedger(t, partyRoutes(h), `{"kind":"assign","to":"CHARACTER#1","coins":{"gp":10}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("assign = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	if e.ID == "" || e.Kind != model.LedgerAssign {
		t.Fatalf("entry scalar fields wrong: %+v", e)
	}
	want := []model.Allocation{
		{Owner: model.OwnerPool, Coins: model.Currency{GP: -10}},
		{Owner: "CHARACTER#1", Coins: model.Currency{GP: 10}},
	}
	if len(e.Allocations) != 2 || e.Allocations[0] != want[0] || e.Allocations[1] != want[1] {
		t.Fatalf("assign allocations = %+v, want %+v", e.Allocations, want)
	}
}

func TestLedger_SplitHappyRemainderPool(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	// 100gp / 3 → 33 each, 1gp remainder stays in POOL.
	rec, e := postLedger(t, partyRoutes(h),
		`{"kind":"split","among":["CHARACTER#1","CHARACTER#2","CHARACTER#3"],"coins":{"gp":100}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("split = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	if e.Allocations[0].Owner != model.OwnerPool || e.Allocations[0].Coins != (model.Currency{GP: -99}) {
		t.Fatalf("pool debit wrong: %+v", e.Allocations[0])
	}
	for _, a := range e.Allocations[1:] {
		if a.Coins != (model.Currency{GP: 33}) {
			t.Fatalf("share wrong: %+v", a)
		}
	}
}

func TestLedger_AdjustAllowsNegative(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	rec, e := postLedger(t, partyRoutes(h), `{"kind":"adjust","owner":"CHARACTER#1","coins":{"gp":-5}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("adjust = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	if len(e.Allocations) != 1 || e.Allocations[0] != (model.Allocation{Owner: "CHARACTER#1", Coins: model.Currency{GP: -5}}) {
		t.Fatalf("adjust allocation wrong: %+v", e.Allocations)
	}
}

func TestLedger_NonGMIs403(t *testing.T) {
	h, _ := newHandler(t, false, 0)
	rec := do(t, partyRoutes(h), http.MethodPost, ledgerPath, `{"kind":"assign","to":"CHARACTER#1","coins":{"gp":10}}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-GM ledger = %d, want 403; body=%s", rec.Code, rec.Body)
	}
}

func TestLedger_InvalidKindAndBadBody(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	for name, body := range map[string]string{
		"invalid kind":      `{"kind":"release","coins":{"gp":10}}`,
		"all-zero coins":    `{"kind":"assign","to":"CHARACTER#1","coins":{}}`,
		"assign to pool":    `{"kind":"assign","to":"POOL","coins":{"gp":10}}`,
		"split empty among": `{"kind":"split","among":[],"coins":{"gp":10}}`,
		"unknown field":     `{"kind":"adjust","owner":"CHARACTER#1","coins":{"gp":1},"bogus":1}`,
		"malformed json":    `{`,
	} {
		if rec := do(t, router, http.MethodPost, ledgerPath, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: = %d, want 400; body=%s", name, rec.Code, rec.Body)
		}
	}
}

func TestLedger_TreasureIncludesBalances(t *testing.T) {
	mem := newMem()
	gm := newHandlerMem(t, true, 0, mem)
	player := newHandlerMem(t, false, 0, mem)

	// Release 100gp into the pool, then assign 30gp to char1.
	if rec := do(t, partyRoutes(gm), http.MethodPost, relPath,
		`{"client_ulid":"C1","coins":{"gp":100},"items":[{"ref":{"game_id":"g"},"name":"x","qty":1,"masked":true,"mask_label":"mystery"}]}`); rec.Code != http.StatusCreated {
		t.Fatalf("release = %d; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, partyRoutes(gm), http.MethodPost, ledgerPath, `{"kind":"assign","to":"CHARACTER#1","coins":{"gp":30}}`); rec.Code != http.StatusCreated {
		t.Fatalf("assign = %d; body=%s", rec.Code, rec.Body)
	}

	// Player GET treasure: balances present, item still masked.
	rec := do(t, partyRoutes(player), http.MethodGet, treasurePath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("treasure = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var tr treasureResult
	if err := json.Unmarshal(rec.Body.Bytes(), &tr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if tr.Balances[model.OwnerPool] != (model.Currency{GP: 70}) {
		t.Fatalf("POOL balance = %+v, want 70gp", tr.Balances[model.OwnerPool])
	}
	if tr.Balances["CHARACTER#1"] != (model.Currency{GP: 30}) {
		t.Fatalf("char1 balance = %+v, want 30gp", tr.Balances["CHARACTER#1"])
	}
	if len(tr.Items) != 1 || tr.Items[0].Name != "mystery" || tr.Items[0].Ref.GameID != "" {
		t.Fatalf("player item not masked: %+v", tr.Items)
	}
}
