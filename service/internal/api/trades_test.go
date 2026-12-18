package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

const tradesPath = "/api/party/parties/41/trades"

// releaseOne releases one pool-owned item plus coins and returns the item's id.
func releaseOne(t *testing.T, router http.Handler, clientULID, coinsJSON string) string {
	t.Helper()
	body := `{"client_ulid":"` + clientULID + `","coins":` + coinsJSON +
		`,"items":[{"ref":{"game_id":"g"},"name":"Sword","qty":1}]}`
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

func postTrade(t *testing.T, router http.Handler, body string) (*httptest.ResponseRecorder, model.Trade) {
	t.Helper()
	rec := do(t, router, http.MethodPost, tradesPath, body)
	var tr model.Trade
	if rec.Code == http.StatusOK || rec.Code == http.StatusCreated {
		if err := json.Unmarshal(rec.Body.Bytes(), &tr); err != nil {
			t.Fatalf("decode trade: %v", err)
		}
	}
	return rec, tr
}

func TestTrade_OfferHappy(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":100}`)

	rec, tr := postTrade(t, router,
		`{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"],"coins":{"gp":50}}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("offer = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	if tr.ID == "" || tr.Status != model.TradeOffered {
		t.Fatalf("trade scalar fields wrong: %+v", tr)
	}
	if tr.ResolvedAt != nil {
		t.Fatalf("fresh offer should have no resolved_at: %+v", tr.ResolvedAt)
	}
}

// playerAndGM returns GM and player (lets-roll user testSub, who plays
// CHARACTER#1) routers over one store, with 50gp moved to CHARACTER#1 and
// CHARACTER#2 each so either can offer coins.
func playerAndGM(t *testing.T, rosterStatus int) (gm, player http.Handler) {
	t.Helper()
	mem := newMem()
	gm = partyRoutes(newHandlerMem(t, true, 0, mem))
	srv := rosterServer(t, false, 0, rosterStatus)
	t.Cleanup(srv.Close)
	player = partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New(srv.URL)}})
	releaseOne(t, gm, "R1", `{"gp":100}`)
	for _, c := range []string{"CHARACTER#1", "CHARACTER#2"} {
		_, tr := postTrade(t, gm, `{"from":"POOL","to":"`+c+`","coins":{"gp":50}}`)
		if rec := do(t, gm, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", ""); rec.Code != http.StatusOK {
			t.Fatalf("seed %s = %d; body=%s", c, rec.Code, rec.Body)
		}
	}
	return gm, player
}

// asUser runs f with the verified sub and lets-roll roster swapped, restoring both.
func asUser(t *testing.T, sub string, roster []letsroll.Member, f func(t *testing.T)) {
	t.Helper()
	oldSub, oldRoster := testSub, testRoster
	testSub, testRoster = sub, roster
	t.Cleanup(func() { testSub, testRoster = oldSub, oldRoster })
	f(t)
}

// Every identity form reaches controls via letsroll.Member.Is (cy73.29): a
// lets-roll id, an auth-service sign-up's ULID, and that sign-up's Doorkeeper id.
func TestTrade_PlayerActsOnlyForOwnCharacters(t *testing.T) {
	const ulid, otherULID = "01JF0000000000000000000000", "01JF0000000000000000000001"
	signups := []letsroll.Member{{UserID: 9, PrincipalID: ulid, CharacterID: 1}, {UserID: 8, PrincipalID: otherULID, CharacterID: 2}}
	for _, c := range []struct {
		name, sub string
		roster    []letsroll.Member
	}{
		{"lets-roll id", testSub, testRoster},
		{"auth-service ULID", ulid, signups},
		{"sign-up via Doorkeeper id", "9", signups},
	} {
		t.Run(c.name, func(t *testing.T) { asUser(t, c.sub, c.roster, playerActsOnlyForOwnCharacters) })
	}
}

func playerActsOnlyForOwnCharacters(t *testing.T) {
	gm, player := playerAndGM(t, 0)
	offer := func(r http.Handler, from, to string) (int, string) {
		rec, tr := postTrade(t, r, `{"from":"`+from+`","to":"`+to+`","coins":{"gp":1}}`)
		return rec.Code, tr.ID
	}
	act := func(r http.Handler, id, verb string) int {
		return do(t, r, http.MethodPost, tradesPath+"/"+id+"/"+verb, "").Code
	}

	if code, _ := offer(player, "CHARACTER#2", "CHARACTER#1"); code != http.StatusForbidden {
		t.Errorf("player offers from another's character = %d, want 403", code)
	}
	if code, _ := offer(player, model.OwnerPool, "CHARACTER#1"); code != http.StatusForbidden {
		t.Errorf("player offers from POOL = %d, want 403", code)
	}
	code, own := offer(player, "CHARACTER#1", "CHARACTER#2")
	if code != http.StatusCreated {
		t.Fatalf("player offers from own character = %d, want 201", code)
	}
	_, toOther := offer(gm, "CHARACTER#1", "CHARACTER#2")
	_, toMe := offer(gm, "CHARACTER#2", "CHARACTER#1")
	_, toPool := offer(gm, "CHARACTER#1", model.OwnerPool)
	_, toMeToo := offer(gm, "CHARACTER#2", "CHARACTER#1")

	for _, c := range []struct {
		id, verb string
		want     int
	}{
		{toOther, "accept", http.StatusForbidden},  // to someone else
		{toOther, "decline", http.StatusForbidden}, // to someone else
		{toMe, "cancel", http.StatusForbidden},     // offered by someone else
		{toPool, "accept", http.StatusForbidden},   // to POOL: GM only
		{toMe, "accept", http.StatusOK},            // to my character
		{own, "cancel", http.StatusOK},             // my own offer
		{toMeToo, "decline", http.StatusOK},        // to my character
	} {
		if got := act(player, c.id, c.verb); got != c.want {
			t.Errorf("player %s trade %s = %d, want %d", c.verb, c.id, got, c.want)
		}
	}
	// The GM acts for anyone, POOL included.
	if got := act(gm, toPool, "accept"); got != http.StatusOK {
		t.Errorf("GM accept to POOL = %d, want 200", got)
	}
	if got := act(gm, toOther, "cancel"); got != http.StatusOK {
		t.Errorf("GM cancel for a player = %d, want 200", got)
	}
}

// A roster lets-roll can't produce fails closed: nothing is offered or resolved.
func TestTrade_RosterFailureFailsClosed(t *testing.T) {
	for _, c := range []struct{ roster, want int }{
		{http.StatusInternalServerError, http.StatusBadGateway},
		{http.StatusNotFound, http.StatusForbidden},
	} {
		gm, player := playerAndGM(t, c.roster)
		if rec, _ := postTrade(t, player, `{"from":"CHARACTER#1","to":"CHARACTER#2","coins":{"gp":1}}`); rec.Code != c.want {
			t.Errorf("roster %d: offer = %d, want %d", c.roster, rec.Code, c.want)
		}
		_, toMe := postTrade(t, gm, `{"from":"CHARACTER#2","to":"CHARACTER#1","coins":{"gp":1}}`)
		_, fromMe := postTrade(t, gm, `{"from":"CHARACTER#1","to":"CHARACTER#2","coins":{"gp":1}}`)
		for _, a := range []struct{ id, verb string }{{toMe.ID, "accept"}, {toMe.ID, "decline"}, {fromMe.ID, "cancel"}} {
			if rec := do(t, player, http.MethodPost, tradesPath+"/"+a.id+"/"+a.verb, ""); rec.Code != c.want {
				t.Errorf("roster %d: %s = %d, want %d", c.roster, a.verb, rec.Code, c.want)
			}
		}
	}
}

func TestTrade_OfferUnownedItemRejected(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`) // item is POOL-owned

	// Claim it's owned by CHARACTER#1 → not owned by from → 400.
	rec, _ := postTrade(t, router,
		`{"from":"CHARACTER#1","to":"CHARACTER#2","item_ids":["`+itemID+`"]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unowned item offer = %d, want 400; body=%s", rec.Code, rec.Body)
	}

	// A missing item → 404.
	rec2, _ := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["NOPE"]}`)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("missing item offer = %d, want 404; body=%s", rec2.Code, rec2.Body)
	}
}

func TestTrade_OfferCoinsExceedingBalanceRejected(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	releaseOne(t, router, "R1", `{"gp":100}`) // POOL has 100gp

	rec, _ := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","coins":{"gp":200}}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("over-balance offer = %d, want 400; body=%s", rec.Code, rec.Body)
	}
}

func TestTrade_OfferIdempotentReplay(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`)
	body := `{"from":"POOL","to":"CHARACTER#1","item_ids":["` + itemID + `"],"client_ulid":"CU1"}`

	rec1, tr1 := postTrade(t, router, body)
	if rec1.Code != http.StatusCreated || tr1.ID != "CU1" {
		t.Fatalf("first offer = %d id=%q, want 201 id=CU1; body=%s", rec1.Code, tr1.ID, rec1.Body)
	}
	rec2, tr2 := postTrade(t, router, body)
	if rec2.Code != http.StatusOK || tr2.ID != "CU1" {
		t.Fatalf("replay = %d id=%q, want 200 id=CU1; body=%s", rec2.Code, tr2.ID, rec2.Body)
	}

	trades, err := h.cfg.Store.ListTrades(context.Background(), "41")
	if err != nil {
		t.Fatalf("ListTrades: %v", err)
	}
	if len(trades) != 1 {
		t.Fatalf("replay duplicated the trade: %d, want 1", len(trades))
	}
}

func TestTrade_AcceptHappy(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":100}`)

	_, tr := postTrade(t, router,
		`{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"],"coins":{"gp":30}}`)

	rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("accept = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var accepted model.Trade
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if accepted.Status != model.TradeAccepted || accepted.ResolvedAt == nil {
		t.Fatalf("accepted trade wrong: %+v", accepted)
	}

	// Item reassigned From→To, with an "assigned" history event.
	it, err := h.cfg.Store.GetItem(context.Background(), "41", itemID)
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}
	if it.Owner != "CHARACTER#1" {
		t.Fatalf("item owner = %q, want CHARACTER#1", it.Owner)
	}
	if last := it.History[len(it.History)-1]; last.Kind != "assigned" {
		t.Fatalf("expected an assigned history event, got %q", last.Kind)
	}

	// Coins moved via a trade ledger entry; balances reflect it.
	ledger, _ := h.cfg.Store.ListLedger(context.Background(), "41")
	var sawTrade bool
	for _, e := range ledger {
		if e.Kind == model.LedgerTrade {
			sawTrade = true
		}
	}
	if !sawTrade {
		t.Fatalf("no %q ledger entry created for the coin leg", model.LedgerTrade)
	}
	bal := model.Balances(ledger)
	if bal[model.OwnerPool] != (model.Currency{GP: 70}) {
		t.Fatalf("POOL balance = %+v, want 70gp", bal[model.OwnerPool])
	}
	if bal["CHARACTER#1"] != (model.Currency{GP: 30}) {
		t.Fatalf("char1 balance = %+v, want 30gp", bal["CHARACTER#1"])
	}
}

func TestTrade_AcceptNonOfferedIs409(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`)
	_, tr := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"]}`)

	if rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", ""); rec.Code != http.StatusOK {
		t.Fatalf("first accept = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	// Second accept: already resolved → 409.
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", ""); rec.Code != http.StatusConflict {
		t.Fatalf("re-accept = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	// Missing trade → 404.
	if rec := do(t, router, http.MethodPost, tradesPath+"/NOPE/accept", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("accept missing = %d, want 404; body=%s", rec.Code, rec.Body)
	}
}

// The coin rule: fungible (default) covers by total value, so 18 gp pays 5 sp;
// exact change needs the sp themselves.
func TestTrade_CoinRuleDecidesCoverage(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	releaseOne(t, router, "R1", `{"gp":18}`)
	offer := `{"from":"POOL","to":"CHARACTER#1","coins":{"sp":5}}`
	if rec := do(t, router, http.MethodPost, tradesPath, offer); rec.Code != http.StatusCreated {
		t.Fatalf("fungible offer of 5 sp from 18 gp = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, router, http.MethodPatch, settingsPath, `{"coin_rule":"exact"}`); rec.Code != http.StatusOK {
		t.Fatalf("set exact = %d; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, router, http.MethodPost, tradesPath, offer); rec.Code != http.StatusBadRequest {
		t.Fatalf("exact-change offer of 5 sp from 18 gp = %d, want 400; body=%s", rec.Code, rec.Body)
	}
	// The fungible-era offer can't be accepted under exact change either.
	trades, _ := h.cfg.Store.ListTrades(context.Background(), "41")
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+trades[0].ID+"/accept", ""); rec.Code != http.StatusConflict {
		t.Fatalf("accept under exact = %d, want 409; body=%s", rec.Code, rec.Body)
	}
}

func TestTrade_AcceptFundsDriftIs409(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	item := releaseOne(t, router, "R1", `{"gp":100}`) // POOL: 100gp + one item
	// Offer 80gp (+ the item) POOL→char1 — covered at offer time.
	_, tr := postTrade(t, router,
		`{"from":"POOL","to":"CHARACTER#1","item_ids":["`+item+`"],"coins":{"gp":80}}`)
	// Drain POOL below 80 before accept (adjust -50 → POOL 50).
	if rec := do(t, router, http.MethodPost, ledgerPath, `{"kind":"adjust","owner":"POOL","coins":{"gp":-50}}`); rec.Code != http.StatusCreated {
		t.Fatalf("drain adjust = %d; body=%s", rec.Code, rec.Body)
	}
	// Accept now fails: POOL (50gp) can't cover 80gp → 409, nothing transferred.
	rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("accept over-drifted funds = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	it, _ := h.cfg.Store.GetItem(context.Background(), "41", item)
	if it.Owner != model.OwnerPool {
		t.Fatalf("item moved despite failed accept: owner=%q", it.Owner)
	}
	got, _, _ := h.cfg.Store.GetTrade(context.Background(), "41", tr.ID)
	if got.Status != model.TradeOffered {
		t.Fatalf("trade status = %q, want still offered", got.Status)
	}
	ledger, _ := h.cfg.Store.ListLedger(context.Background(), "41")
	for _, e := range ledger {
		if e.Kind == model.LedgerTrade {
			t.Fatal("a trade ledger entry was created despite the failed accept")
		}
	}
}

func TestTrade_AcceptItemsOnlyNoLedgerEntry(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	item := releaseOne(t, router, "R1", `{}`) // no coins; one POOL item
	_, tr := postTrade(t, router,
		`{"from":"POOL","to":"CHARACTER#1","item_ids":["`+item+`"],"coins":{}}`)
	rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("items-only accept = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	it, _ := h.cfg.Store.GetItem(context.Background(), "41", item)
	if it.Owner != "CHARACTER#1" {
		t.Fatalf("item not reassigned: owner=%q", it.Owner)
	}
	ledger, _ := h.cfg.Store.ListLedger(context.Background(), "41")
	for _, e := range ledger {
		if e.Kind == model.LedgerTrade {
			t.Fatal("items-only accept must not create a trade ledger entry")
		}
	}
}

func TestTrade_AcceptItemNoLongerOwnedByFromIs409(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`)
	_, tr := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"]}`)

	// GM reassigns the item elsewhere, invalidating the offer.
	if rec := do(t, router, http.MethodPatch, "/api/party/parties/41/items/"+itemID,
		`{"owner":"CHARACTER#9"}`); rec.Code != http.StatusOK {
		t.Fatalf("patch reassign = %d; body=%s", rec.Code, rec.Body)
	}

	if rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", ""); rec.Code != http.StatusConflict {
		t.Fatalf("accept stale = %d, want 409; body=%s", rec.Code, rec.Body)
	}
}

func TestTrade_DeclineAndCancel(t *testing.T) {
	for _, op := range []struct {
		action string
		want   string
	}{
		{"decline", model.TradeDeclined},
		{"cancel", model.TradeCancelled},
	} {
		t.Run(op.action, func(t *testing.T) {
			h, _ := newHandler(t, true, 0)
			router := partyRoutes(h)
			itemID := releaseOne(t, router, "R1", `{"gp":0}`)
			_, tr := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"]}`)

			rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/"+op.action, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("%s = %d, want 200; body=%s", op.action, rec.Code, rec.Body)
			}
			var resolved model.Trade
			if err := json.Unmarshal(rec.Body.Bytes(), &resolved); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resolved.Status != op.want || resolved.ResolvedAt == nil {
				t.Fatalf("%s result wrong: %+v", op.action, resolved)
			}
			// Item was NOT transferred.
			it, _ := h.cfg.Store.GetItem(context.Background(), "41", itemID)
			if it.Owner != model.OwnerPool {
				t.Fatalf("%s moved the item: owner=%q", op.action, it.Owner)
			}
			// Already-resolved → 409.
			if rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/"+op.action, ""); rec.Code != http.StatusConflict {
				t.Fatalf("re-%s = %d, want 409; body=%s", op.action, rec.Code, rec.Body)
			}
		})
	}
}

func TestTrade_NonMemberIs403(t *testing.T) {
	h, _ := newHandler(t, false, http.StatusNotFound) // lets-roll: not a member
	rec := do(t, partyRoutes(h), http.MethodPost, tradesPath,
		`{"from":"POOL","to":"CHARACTER#1","coins":{"gp":1}}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-member offer = %d, want 403; body=%s", rec.Code, rec.Body)
	}
	if rec := do(t, partyRoutes(h), http.MethodGet, tradesPath, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("non-member list = %d, want 403; body=%s", rec.Code, rec.Body)
	}
}

func TestTrade_ListReturnsTrades(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`)
	postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"],"client_ulid":"T1"}`)
	postTrade(t, router, `{"from":"POOL","to":"CHARACTER#2","item_ids":["`+itemID+`"],"client_ulid":"T2"}`)

	rec := do(t, router, http.MethodGet, tradesPath, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var trades []model.Trade
	if err := json.Unmarshal(rec.Body.Bytes(), &trades); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(trades) != 2 {
		t.Fatalf("list = %d trades, want 2", len(trades))
	}
}

// raceTrade sets up a pool→CHARACTER#1 trade of one item + 30gp on a race
// handler, and returns a second handler over the same table that doesn't trigger
// the race, for the request that lands first.
func raceTrade(t *testing.T) (gm *handler, race *raceDynamo, other http.Handler, tradeID, itemID string) {
	t.Helper()
	gm, race, st := newRaceHandler(t)
	router := partyRoutes(gm)
	itemID = releaseOne(t, router, "R1", `{"gp":100}`)
	_, tr := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"],"coins":{"gp":30}}`)
	plain := &handler{cfg: gm.cfg}
	plain.cfg.Store = st
	return gm, race, partyRoutes(plain), tr.ID, itemID
}

func tradeLedger(t *testing.T, h *handler) (entries int, bal map[string]model.Currency) {
	t.Helper()
	ledger, err := h.cfg.Store.ListLedger(context.Background(), "41")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ledger {
		if e.Kind == model.LedgerTrade {
			entries++
		}
	}
	return entries, model.Balances(ledger)
}

func TestTrade_ConcurrentAcceptsTransferOnce(t *testing.T) {
	gm, race, other, id, _ := raceTrade(t)
	race.before = func() {
		if rec := do(t, other, http.MethodPost, tradesPath+"/"+id+"/accept", ""); rec.Code != http.StatusOK {
			t.Errorf("first accept = %d; body=%s", rec.Code, rec.Body)
		}
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, tradesPath+"/"+id+"/accept", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("second accept = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	n, bal := tradeLedger(t, gm)
	if n != 1 || bal["CHARACTER#1"] != (model.Currency{GP: 30}) || bal[model.OwnerPool] != (model.Currency{GP: 70}) {
		t.Fatalf("trade entries = %d, balances = %+v; want one 30gp transfer", n, bal)
	}
}

// Two different trades from one owner, each coverable alone but not together:
// the accept that loses the race gets a 409 and the owner is not overdrawn (zd14).
// Runs with no version row yet and with one already bumped by an earlier trade.
func TestTrade_RacingTradesFromOneOwnerCannotOverdraw(t *testing.T) {
	for _, priorTrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("priorTrade=%v", priorTrade), func(t *testing.T) { racingTradesFromOneOwner(t, priorTrade) })
	}
}

func racingTradesFromOneOwner(t *testing.T, priorTrade bool) {
	gm, race, st := newRaceHandler(t)
	router := partyRoutes(gm)
	releaseOne(t, router, "R1", `{"gp":100}`)
	pool, trades := model.Currency{GP: 40}, 1
	if priorTrade { // 1gp out first, so the version row exists before the race
		_, c := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#3","coins":{"gp":1}}`)
		if rec := do(t, router, http.MethodPost, tradesPath+"/"+c.ID+"/accept", ""); rec.Code != http.StatusOK {
			t.Fatalf("prior accept = %d; body=%s", rec.Code, rec.Body)
		}
		pool, trades = model.Currency{GP: 39}, 2
	}
	_, a := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","coins":{"gp":60}}`)
	_, b := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#2","coins":{"gp":60}}`)
	plain := &handler{cfg: gm.cfg}
	plain.cfg.Store = st
	race.before = func() {
		if rec := do(t, partyRoutes(plain), http.MethodPost, tradesPath+"/"+a.ID+"/accept", ""); rec.Code != http.StatusOK {
			t.Errorf("first accept = %d; body=%s", rec.Code, rec.Body)
		}
	}
	rec := do(t, router, http.MethodPost, tradesPath+"/"+b.ID+"/accept", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("racing accept = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	n, bal := tradeLedger(t, gm)
	if n != trades || bal[model.OwnerPool] != pool || bal["CHARACTER#2"] != (model.Currency{}) {
		t.Fatalf("trade entries = %d, balances = %+v; want only trade A applied", n, bal)
	}
	// The loser was only beaten by the race: with the version settled, a retry
	// gets the honest answer (pool can't cover it), still a 409, nothing moved.
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+b.ID+"/accept", ""); rec.Code != http.StatusConflict {
		t.Fatalf("retry = %d, want 409; body=%s", rec.Code, rec.Body)
	}
}

func TestTrade_CancelDuringAcceptMovesNothing(t *testing.T) {
	gm, race, other, id, itemID := raceTrade(t)
	race.before = func() {
		if rec := do(t, other, http.MethodPost, tradesPath+"/"+id+"/cancel", ""); rec.Code != http.StatusOK {
			t.Errorf("cancel = %d; body=%s", rec.Code, rec.Body)
		}
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, tradesPath+"/"+id+"/accept", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("accept over a cancel = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if n, _ := tradeLedger(t, gm); n != 0 {
		t.Fatalf("cancelled trade still wrote %d ledger entries", n)
	}
	if it, _ := gm.cfg.Store.GetItem(context.Background(), "41", itemID); it.Owner != model.OwnerPool {
		t.Fatalf("cancelled trade moved the item to %q", it.Owner)
	}
}

func TestTrade_CancelLosingToAcceptStaysAccepted(t *testing.T) {
	gm, race, other, id, _ := raceTrade(t)
	race.before = func() {
		if rec := do(t, other, http.MethodPost, tradesPath+"/"+id+"/accept", ""); rec.Code != http.StatusOK {
			t.Errorf("accept = %d; body=%s", rec.Code, rec.Body)
		}
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, tradesPath+"/"+id+"/cancel", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel over an accept = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	tr, _, _ := gm.cfg.Store.GetTrade(context.Background(), "41", id)
	if tr.Status != model.TradeAccepted {
		t.Fatalf("trade status = %q after money moved, want accepted", tr.Status)
	}
}

func TestTrade_ItemEditedDuringAcceptIs409(t *testing.T) {
	gm, race, _, id, itemID := raceTrade(t)
	st := gm.cfg.Store
	race.before = func() { // a GM edit to the traded item lands between read and write
		_, _ = st.UpdateItem(context.Background(), "41", itemID, func(it model.Item) (model.Item, error) {
			it.Name = "renamed meanwhile"
			return it, nil
		})
	}
	rec := do(t, partyRoutes(gm), http.MethodPost, tradesPath+"/"+id+"/accept", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "changed while resolving") {
		t.Fatalf("accept over an item edit = %d %s, want 409 changed while resolving", rec.Code, rec.Body)
	}
	it, _ := st.GetItem(context.Background(), "41", itemID)
	if it.Owner != model.OwnerPool || it.Name != "renamed meanwhile" {
		t.Fatalf("item = %q owned by %q; want the edit kept and no transfer", it.Name, it.Owner)
	}
	if n, _ := tradeLedger(t, gm); n != 0 {
		t.Fatalf("trade wrote %d ledger entries over a conflict", n)
	}
}

// itemReadFails fails item reads once armed, leaving every other call alone.
type itemReadFails struct {
	*memDynamo
	armed bool
}

func (d *itemReadFails) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if d.armed && strings.HasPrefix(av(in.Key["sk"]), "ITEM#") {
		return nil, errBoom
	}
	return d.memDynamo.GetItem(ctx, in, opts...)
}

func TestTrade_AcceptItemReadFailureIs500(t *testing.T) {
	base, _ := newHandler(t, true, 0)
	db := &itemReadFails{memDynamo: newMem()}
	h := &handler{cfg: base.cfg}
	h.cfg.Store = store.New(db, "t")
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`)
	_, tr := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"]}`)
	db.armed = true
	// A store blip must not read as "stale offer" (409), or a client could abandon a valid trade.
	if rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("accept with a failing item read = %d, want 500; body=%s", rec.Code, rec.Body)
	}
}

func TestTrade_AcceptItemGoneIs409(t *testing.T) {
	base, _ := newHandler(t, true, 0)
	db := newMem()
	h := &handler{cfg: base.cfg}
	h.cfg.Store = store.New(db, "t")
	router := partyRoutes(h)
	itemID := releaseOne(t, router, "R1", `{"gp":0}`)
	_, tr := postTrade(t, router, `{"from":"POOL","to":"CHARACTER#1","item_ids":["`+itemID+`"]}`)
	for k, it := range db.items { // no API path deletes items; simulate out-of-band drift
		if av(it["sk"]) == "ITEM#"+itemID {
			delete(db.items, k)
		}
	}
	rec := do(t, router, http.MethodPost, tradesPath+"/"+tr.ID+"/accept", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not found") {
		t.Fatalf("accept with the item gone = %d, want 409 naming it; body=%s", rec.Code, rec.Body)
	}
}

// ledgerQueryFails fails ledger list reads once armed, leaving every other call alone.
type ledgerQueryFails struct {
	*memDynamo
	armed bool
}

func (d *ledgerQueryFails) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if d.armed && strings.HasPrefix(av(in.ExpressionAttributeValues[":sk"]), "LEDGER#") {
		return nil, errBoom
	}
	return d.memDynamo.Query(ctx, in, opts...)
}

func TestTrade_OfferLedgerReadFailureIs500(t *testing.T) {
	base, _ := newHandler(t, true, 0)
	db := &ledgerQueryFails{memDynamo: newMem()}
	h := &handler{cfg: base.cfg}
	h.cfg.Store = store.New(db, "t")
	router := partyRoutes(h)
	releaseOne(t, router, "R1", `{"gp":100}`)
	db.armed = true
	// A store blip must not read as "can't cover" (400) or a conflict (409).
	rec := do(t, router, http.MethodPost, tradesPath, `{"client_ulid":"T1","from":"POOL","to":"CHARACTER#1","coins":{"gp":10}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("offer with a failing ledger read = %d, want 500; body=%s", rec.Code, rec.Body)
	}
}

func TestItemPatch_StaleEditCantUndoATrade(t *testing.T) {
	gm, race, other, id, itemID := raceTrade(t)
	race.before = func() { // the trade is accepted between the PATCH's read and write
		if rec := do(t, other, http.MethodPost, tradesPath+"/"+id+"/accept", ""); rec.Code != http.StatusOK {
			t.Errorf("accept = %d; body=%s", rec.Code, rec.Body)
		}
	}
	rec := do(t, partyRoutes(gm), http.MethodPatch, "/api/party/parties/41/items/"+itemID, `{"name":"Renamed"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale PATCH = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if it, _ := gm.cfg.Store.GetItem(context.Background(), "41", itemID); it.Owner != "CHARACTER#1" || it.Name == "Renamed" {
		t.Fatalf("item = %q owned by %q; want the trade's transfer kept and the stale edit dropped", it.Name, it.Owner)
	}
}

func TestItemPatch_StaleEditCantUnsell(t *testing.T) {
	gm, race, st := newRaceHandler(t)
	id := seedItem(t, gm)
	race.before = func() { // the item is sold between the PATCH's read and write
		_, _, err := st.SellItem(context.Background(), "41", id, func(it model.Item) (model.Item, *model.Item, model.LedgerEntry, error) {
			return model.ApplyPartialSale(it, model.SellInput{ClientULID: "SALE1", Coins: model.Currency{GP: 6}}, time.Now().UTC(), it.Owner)
		})
		if err != nil {
			t.Errorf("parallel sale: %v", err)
		}
	}
	rec := do(t, partyRoutes(gm), http.MethodPatch, "/api/party/parties/41/items/"+id, `{"for_sale":true}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale PATCH = %d, want 409; body=%s", rec.Code, rec.Body)
	}
	if it, _ := st.GetItem(context.Background(), "41", id); it.Status != model.StatusSold {
		t.Fatalf("item status = %q, want sold (the stale edit must not un-sell it)", it.Status)
	}
}
