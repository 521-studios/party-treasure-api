package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/model"
)

// Partial-quantity trades (nwfu): items[{id, qty}] moves part of a lot, split on accept.

// releaseQty releases one pool item with qty and returns its id.
func releaseQty(t *testing.T, router http.Handler, clientULID string, qty int) string {
	t.Helper()
	body := `{"client_ulid":"` + clientULID + `","items":[{"ref":{"game_id":"g"},"name":"Dagger","qty":` + strconv.Itoa(qty) + `}]}`
	rec := do(t, router, http.MethodPost, relPath, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("release = %d; body=%s", rec.Code, rec.Body)
	}
	var res releaseResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode release: %v", err)
	}
	return res.Items[0].ID
}

func partOffer(itemID string, qty int) string {
	return `{"from":"POOL","to":"CHARACTER#1","items":[{"id":"` + itemID + `","qty":` + strconv.Itoa(qty) + `}]}`
}

// itemsOf returns g1's items owned by owner.
func itemsOf(t *testing.T, h *handler, owner string) []model.Item {
	t.Helper()
	all, err := h.cfg.Store.ListItems(context.Background(), "g1")
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Item
	for _, it := range all {
		if it.Owner == owner {
			out = append(out, it)
		}
	}
	return out
}

func TestTrade_PartialAcceptSplitsTheLot(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	id := releaseQty(t, router, "R1", 5)
	// The sender had it listed; the receiver's part must not arrive listed.
	if rec := do(t, router, http.MethodPatch, "/api/party/parties/g1/items/"+id, `{"for_sale":true}`); rec.Code != http.StatusOK {
		t.Fatalf("list for sale = %d %s", rec.Code, rec.Body)
	}
	rec, tr := postTrade(t, router, partOffer(id, 2))
	if rec.Code != http.StatusCreated || len(tr.Items) != 1 || tr.Items[0].Qty != 2 || len(tr.ItemIDs) != 1 {
		t.Fatalf("offer = %d %+v", rec.Code, tr)
	}
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", ""); rec.Code != http.StatusOK {
		t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	src, _ := h.cfg.Store.GetItem(context.Background(), "g1", id)
	if src.Owner != model.OwnerPool || src.Qty != 3 || !src.ForSale {
		t.Fatalf("source = %+v, want 3 left in the pool, still for sale", src)
	}
	got := itemsOf(t, h, "CHARACTER#1")
	if len(got) != 1 || got[0].ID == id || got[0].Qty != 2 || got[0].ForSale || got[0].Name != "Dagger" {
		t.Fatalf("received = %+v, want one new 2-qty Dagger lot, not for sale", got)
	}
}

func TestTrade_PartialOfWholeQtyMovesTheItem(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	id := releaseQty(t, router, "R1", 4)
	_, tr := postTrade(t, router, partOffer(id, 4))
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", ""); rec.Code != http.StatusOK {
		t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	if got := itemsOf(t, h, "CHARACTER#1"); len(got) != 1 || got[0].ID != id || got[0].Qty != 4 {
		t.Fatalf("received = %+v, want the same item, unsplit", got)
	}
	if left := itemsOf(t, h, model.OwnerPool); len(left) != 0 {
		t.Fatalf("pool still holds %+v", left)
	}
}

func TestTrade_PartialOfferValidation(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	id := releaseQty(t, router, "R1", 3)
	for name, body := range map[string]string{
		"more than the lot": partOffer(id, 4),
		"both forms":        `{"from":"POOL","to":"CHARACTER#1","item_ids":["` + id + `"],"items":[{"id":"` + id + `"}]}`,
		"qty zero":          partOffer(id, 0),
	} {
		if rec, _ := postTrade(t, router, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: offer = %d %s, want 400", name, rec.Code, rec.Body)
		}
	}
}

// Two open offers of parts of one lot: the accept that loses the race is retried
// and succeeds while enough remain, else fails 409 saying how many are left.
func TestTrade_RacingPartialsOfOneLot(t *testing.T) {
	for _, tc := range []struct {
		name           string
		first, second  int
		wantCode, left int
	}{
		{"both fit", 2, 2, http.StatusOK, 1},
		{"second no longer fits", 3, 3, http.StatusConflict, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gm, race, st := newRaceHandler(t)
			router := partyRoutes(gm)
			id := releaseQty(t, router, "R1", 5)
			_, a := postTrade(t, router, partOffer(id, tc.first))
			_, b := postTrade(t, router, partOffer(id, tc.second))
			plain := &handler{cfg: gm.cfg}
			plain.cfg.Store = st
			race.before = func() {
				if rec := do(t, partyRoutes(plain), http.MethodPost, tradesPath+"/"+a.ID+"/accept", ""); rec.Code != http.StatusOK {
					t.Errorf("first accept = %d %s", rec.Code, rec.Body)
				}
			}
			rec := do(t, router, http.MethodPost, tradesPath+"/"+b.ID+"/accept", "")
			if rec.Code != tc.wantCode {
				t.Fatalf("second accept = %d %s, want %d", rec.Code, rec.Body, tc.wantCode)
			}
			if tc.wantCode == http.StatusConflict && !strings.Contains(rec.Body.String(), "has only 2, not 3") {
				t.Fatalf("409 body %s should say how many are left", rec.Body)
			}
			src, _ := st.GetItem(context.Background(), "g1", id)
			if src.Qty != tc.left {
				t.Fatalf("lot has %d left, want %d", src.Qty, tc.left)
			}
		})
	}
}

// Partial sales (nwfu): qty sells part of a lot, split off as item <client_ulid>.
func TestSell_PartialSplitsAndSellsThePart(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	id := releaseQty(t, router, "R1", 5)
	body := `{"client_ulid":"SALE1","coins":{"gp":4},"qty":2}`
	rec := do(t, router, http.MethodPost, sellPath(id), body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("sell = %d %s", rec.Code, rec.Body)
	}
	var res sellResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.Item.ID != "SALE1" || res.Item.Qty != 2 || res.Item.Status != model.StatusSold || len(res.Ledger.ItemIDs) != 1 || res.Ledger.ItemIDs[0] != "SALE1" {
		t.Fatalf("sold = %+v, ledger items %v; want the 2-qty part SALE1", res.Item, res.Ledger.ItemIDs)
	}
	src, _ := h.cfg.Store.GetItem(context.Background(), "g1", id)
	if src.Qty != 3 || src.Status != model.StatusHeld {
		t.Fatalf("source = %+v, want 3 still held", src)
	}
	// A replay returns the same sale; it neither pays nor splits again.
	if rec := do(t, router, http.MethodPost, sellPath(id), body); rec.Code != http.StatusOK {
		t.Fatalf("replay = %d %s, want 200", rec.Code, rec.Body)
	}
	if src, _ := h.cfg.Store.GetItem(context.Background(), "g1", id); src.Qty != 3 {
		t.Fatalf("replay split again: %d left", src.Qty)
	}
	// The same client_ulid on another item is a collision, not a replay.
	other := releaseQty(t, router, "R2", 5)
	if rec := do(t, router, http.MethodPost, sellPath(other), body); rec.Code != http.StatusConflict {
		t.Fatalf("reused client_ulid on another item = %d %s, want 409", rec.Code, rec.Body)
	}
	// More than the lot holds is a 409 that says how many there are.
	if rec := do(t, router, http.MethodPost, sellPath(id), `{"client_ulid":"SALE3","coins":{},"qty":4}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "only 3") {
		t.Fatalf("oversell = %d %s, want 400 only 3", rec.Code, rec.Body)
	}
}

// A whole-item offer is pinned to the lot's qty at offer time: if a partial sale
// shrinks the lot first, accepting it is a 409, not a quiet delivery of fewer.
func TestTrade_WholeOfferOfAShrunkLotIs409(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	id := releaseQty(t, router, "R1", 5)
	rec, whole := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","items":[{"id":"`+id+`"}]}`)
	if rec.Code != http.StatusCreated || whole.Items[0].Qty != 5 {
		t.Fatalf("offer = %d %+v, want the whole line pinned to 5", rec.Code, whole.Items)
	}
	if rec := do(t, router, http.MethodPost, sellPath(id), `{"client_ulid":"SALE1","coins":{},"qty":2}`); rec.Code != http.StatusCreated {
		t.Fatalf("partial sale = %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+whole.ID+"/accept", ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "has only 3, not 5") {
		t.Fatalf("accept = %d %s, want 409 has only 3, not 5", rec.Code, rec.Body)
	}
}

// A trade stored before nwfu (item_ids only, no items) still accepts as whole items.
func TestTrade_LegacyStoredTradeAccepts(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	id := releaseQty(t, router, "R1", 3)
	legacy := model.Trade{ID: "01LEGACYTRADE0000000000000", From: model.OwnerPool, To: "CHARACTER#1", ItemIDs: []string{id}, Status: model.TradeOffered}
	if err := h.cfg.Store.PutTrade(context.Background(), "g1", legacy); err != nil {
		t.Fatal(err)
	}
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+legacy.ID+"/accept", ""); rec.Code != http.StatusOK {
		t.Fatalf("accept legacy = %d %s", rec.Code, rec.Body)
	}
	if got := itemsOf(t, h, "CHARACTER#1"); len(got) != 1 || got[0].ID != id || got[0].Qty != 3 {
		t.Fatalf("received = %+v, want the whole item", got)
	}
}

func TestSell_PartialClientULIDGuards(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	id := releaseQty(t, router, "R1", 5)
	other := releaseQty(t, router, "R2", 5)
	if rec := do(t, router, http.MethodPost, sellPath(id), `{"client_ulid":"`+id+`","coins":{},"qty":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("client_ulid = own id: %d %s, want 400", rec.Code, rec.Body)
	}
	if rec := do(t, router, http.MethodPost, sellPath(id), `{"client_ulid":"`+other+`","coins":{},"qty":1}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "existing item") {
		t.Fatalf("client_ulid = another item: %d %s, want 409 existing item", rec.Code, rec.Body)
	}
}
