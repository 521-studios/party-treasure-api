package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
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

// raceDynamo runs before once, just ahead of the first conditional write, to
// stand in for a request landing between a handler's check and its write.
type raceDynamo struct {
	*memDynamo
	before func()
}

func (d *raceDynamo) fire() {
	if f := d.before; f != nil {
		d.before = nil
		f()
	}
}

func (d *raceDynamo) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	d.fire()
	return d.memDynamo.TransactWriteItems(ctx, in, opts...)
}

func (d *raceDynamo) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if in.ConditionExpression != nil {
		d.fire()
	}
	return d.memDynamo.PutItem(ctx, in, opts...)
}

// newRaceHandler returns a GM handler over a raceDynamo, plus a store that
// writes to the same table without triggering the race.
func newRaceHandler(t *testing.T) (*handler, *raceDynamo, *store.Store) {
	t.Helper()
	srv := gmServer(t, true, 0)
	t.Cleanup(srv.Close)
	race := &raceDynamo{memDynamo: newMem()}
	return &handler{cfg: Config{Env: "test", Store: store.New(race, "t"), LetsRoll: letsroll.New(srv.URL)}},
		race, store.New(race.memDynamo, "t")
}

func TestSell_SameIDOnAnotherItemIs409(t *testing.T) {
	gm, _ := newHandler(t, true, 0)
	first := seedItem(t, gm)
	rec := do(t, partyRoutes(gm), http.MethodPost, relPath,
		`{"client_ulid":"SEED2","items":[{"ref":{"game_id":"Weapons:2"},"name":"Mace","qty":1}]}`)
	var res releaseResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	second := res.Items[0].ID

	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(first), `{"client_ulid":"SALE1","coins":{"gp":2}}`); rec.Code != http.StatusCreated {
		t.Fatalf("sell = %d; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(second), `{"client_ulid":"SALE1","coins":{"gp":2}}`); rec.Code != http.StatusConflict {
		t.Fatalf("same id, other item = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if got := poolGP(t, gm); got != 2 {
		t.Fatalf("pool gp = %d, want 2", got)
	}
}

func TestSell_LostRaceToSameIDReplays(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	id := seedItem(t, gm)
	race.before = func() { // the same sale, committed by a parallel request
		_, _, err := st.SellItem(context.Background(), "g1", id, func(it model.Item) (model.Item, *model.Item, model.LedgerEntry, error) {
			return model.ApplyPartialSale(it, model.SellInput{ClientULID: "SALE1", Coins: model.Currency{GP: 6}}, time.Now().UTC(), it.Owner)
		})
		if err != nil {
			t.Errorf("parallel sale: %v", err)
		}
	}
	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(id), `{"client_ulid":"SALE1","coins":{"gp":6}}`); rec.Code != http.StatusOK {
		t.Fatalf("sell that lost a same-id race = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	if got := poolGP(t, gm); got != 6 {
		t.Fatalf("pool gp = %d, want 6 (credited once)", got)
	}
}

func TestSell_ItemChangedMidSaleIs409(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	id := seedItem(t, gm)
	race.before = func() { // a GM edit lands between the read and the write
		_, _ = st.UpdateItem(context.Background(), "g1", id, func(it model.Item) (model.Item, error) {
			it.Name = "renamed meanwhile"
			return it, nil
		})
	}
	if rec := do(t, partyRoutes(gm), http.MethodPost, sellPath(id), `{"client_ulid":"SALE1","coins":{"gp":6}}`); rec.Code != http.StatusConflict {
		t.Fatalf("sell over a concurrent edit = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if got := poolGP(t, gm); got != 0 {
		t.Fatalf("pool gp = %d, want 0", got)
	}
}

func TestLedger_MoveLosingRaceToSaleIs409AndKeepsTheSale(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	race.before = func() {
		_ = st.PutLedger(context.Background(), "g1", model.LedgerEntry{ID: "M1", Kind: model.LedgerSale, Coins: model.Currency{GP: 9}})
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, "/api/party/parties/g1/ledger",
		`{"kind":"adjust","client_ulid":"M1","owner":"CHARACTER#1","coins":{"gp":1}}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("move losing a race to a sale = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if e, _, _ := st.GetLedgerEntry(context.Background(), "g1", "M1"); e.Kind != model.LedgerSale || e.Coins.GP != 9 {
		t.Fatalf("sale entry was overwritten: %+v", e)
	}
}

func TestRelease_LosingRaceForItsIDIs409(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	race.before = func() {
		_ = st.PutLedger(context.Background(), "g1", model.LedgerEntry{ID: "R1", Kind: model.LedgerSale, Coins: model.Currency{GP: 9}})
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, relPath, `{"client_ulid":"R1","coins":{"gp":1}}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("release losing a race for its id = %d, want 409; body=%s", rec.Code, rec.Body)
	}
}

// itemCount is how many items the table holds for the party.
func itemCount(t *testing.T, st *store.Store) int {
	t.Helper()
	items, err := st.ListItems(context.Background(), "g1")
	if err != nil {
		t.Fatal(err)
	}
	return len(items)
}

func TestRelease_LosingRaceWritesNoItems(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	race.before = func() { // a non-release entry takes the id between check and write
		_ = st.PutLedger(context.Background(), "g1", model.LedgerEntry{ID: "R1", Kind: model.LedgerSale, Coins: model.Currency{GP: 9}})
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, relPath,
		`{"client_ulid":"R1","items":[{"ref":{"game_id":"Weapons:1"},"name":"Sword","qty":1}]}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("release losing a race for its id = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if n := itemCount(t, st); n != 0 {
		t.Fatalf("losing release left %d orphan item(s), want 0", n)
	}
}

func TestRelease_LosingRaceToSameReleaseReplays(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	race.before = func() { // the same release, committed by a parallel request
		it := model.Item{ID: "WINNER", Name: "Sword", Qty: 1, Owner: model.OwnerPool, Status: model.StatusHeld}
		err := st.CreateRelease(context.Background(), "g1", []model.Item{it},
			model.LedgerEntry{ID: "R1", Kind: model.LedgerRelease, ItemIDs: []string{"WINNER"}})
		if err != nil {
			t.Errorf("parallel release: %v", err)
		}
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, relPath,
		`{"client_ulid":"R1","items":[{"ref":{"game_id":"Weapons:1"},"name":"Sword","qty":1}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("release losing a same-id race = %d, want 200 replay; body=%s", rec.Code, rec.Body)
	}
	var res releaseResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if len(res.Items) != 1 || res.Items[0].ID != "WINNER" {
		t.Fatalf("replay items = %+v, want the winner's", res.Items)
	}
	if n := itemCount(t, st); n != 1 {
		t.Fatalf("items = %d, want 1 (no duplicate from the loser)", n)
	}
}
