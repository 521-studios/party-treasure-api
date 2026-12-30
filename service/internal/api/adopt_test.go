package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// adoptFixture: GM "7" runs stub S1 with Ezren (played by "8", who plays Ezren in
// game 1 too), Valeros (claimed by "9", not in the game) and an NPC. Ezren holds a
// sword and 5 gp; there's a live invite. lets-roll game 1: "7" GMs it.
func adoptFixture(t *testing.T) (http.Handler, *memDynamo, *store.Store) {
	t.Helper()
	h, mem := newHandler(t, true, 0)
	st := h.cfg.Store
	ctx := context.Background()
	if _, _, err := st.CreateParty(ctx, model.PartyMeta{ID: "S1", Name: "Crew", GMSub: "7"}, "C1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Character{{ID: "ez", Name: "Ezren", OwnerSub: "8"}, {ID: "va", Name: "Valeros", OwnerSub: "9"}, {ID: "hn", Name: "Hench", NPC: true}} {
		if _, _, err := st.CreateCharacter(ctx, "S1", c); err != nil {
			t.Fatal(err)
		}
	}
	r := partyRoutes(h)
	testRoster = []letsroll.Member{{PrincipalID: "7", CharacterID: 1, CharacterName: "Seelah"}, {PrincipalID: "8", CharacterID: 2, CharacterName: " ezren "}}
	t.Cleanup(func() {
		testRoster = []letsroll.Member{{PrincipalID: "7", CharacterID: 1}, {PrincipalID: "8", CharacterID: 2}}
	})
	rec := do(t, r, http.MethodPost, "/api/party/parties/S1/releases", `{"client_ulid":"R1","coins":{"gp":10},"items":[{"ref":{"game_id":"g"},"name":"Sword","qty":1}]}`)
	want(t, rec, http.StatusCreated, "release")
	item := decodeAs[struct{ Items []model.Item }](t, rec).Items[0].ID
	want(t, do(t, r, http.MethodPatch, "/api/party/parties/S1/items/"+item, `{"owner":"CHARACTER#ez"}`), http.StatusOK, "assign sword")
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/ledger", `{"kind":"assign","to":"CHARACTER#ez","coins":{"gp":5},"client_ulid":"L1"}`), http.StatusCreated, "give 5 gp")
	want(t, do(t, r, http.MethodPut, "/api/party/parties/S1/invite", `{}`), http.StatusCreated, "invite")
	return r, mem, st
}

func TestAdopt_ProposesThenLinksAndMovesHoldings(t *testing.T) {
	r, _, st := adoptFixture(t)
	ctx := context.Background()
	inv, err := st.GetInvite(ctx, "S1")
	if err != nil {
		t.Fatal(err)
	}

	p := decodeAs[adoptionView](t, do(t, r, http.MethodGet, "/api/party/parties/S1/adoption?game_id=1", ""))
	sug := map[string]string{}
	for _, c := range p.Characters {
		sug[c.ID] = c.Suggested
	}
	if sug["ez"] != "2" || sug["va"] != "" || sug["hn"] != "" || len(p.LetsRoll) != 2 {
		t.Fatalf("proposal = %+v", p)
	}
	if len(p.LosingAccess) != 1 || p.LosingAccess[0] != "Valeros" {
		t.Fatalf("losing_access = %v", p.LosingAccess)
	}

	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/releases", `{"client_ulid":"R2","items":[{"ref":{"game_id":"g"},"name":"Shield","qty":1}]}`), http.StatusCreated, "pool item")
	rec := do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"2","va":""}}`)
	want(t, rec, http.StatusOK, "adopt")
	if got := decodeAs[partyView](t, rec); got.LetsRollGameID != "1" || got.ID != "S1" {
		t.Fatalf("adopted = %+v", got)
	}

	// The game id now finds the party; the sword and the coins moved, append-only.
	tr := decodeAs[struct {
		Items    []model.Item
		Ledger   []model.LedgerEntry
		Balances map[string]model.Currency
	}](t, do(t, r, http.MethodGet, "/api/party/parties/1/treasure", ""))
	for _, it := range tr.Items {
		last := it.History[len(it.History)-1].Kind
		if (it.Name == "Sword") != (it.Owner == "CHARACTER#2" && last == "relinked") || (it.Name == "Shield" && it.Owner != model.OwnerPool) {
			t.Fatalf("items via game id = %+v", tr.Items)
		}
	}
	if tr.Balances["CHARACTER#2"] != (model.Currency{GP: 5}) || !model.IsZeroCurrency(tr.Balances["CHARACTER#ez"]) {
		t.Fatalf("balances = %+v", tr.Balances)
	}
	relinks := 0
	for _, e := range tr.Ledger {
		if e.Kind == model.LedgerRelink {
			relinks++
		}
		if e.Kind == model.LedgerAssign && e.Allocations[len(e.Allocations)-1].Owner != "CHARACTER#ez" {
			t.Fatalf("an old entry was rewritten: %+v", e)
		}
	}
	if relinks != 1 {
		t.Fatalf("relink entries = %d", relinks)
	}

	chars := decodeAs[[]characterView](t, do(t, r, http.MethodGet, "/api/party/parties/S1/characters", ""))
	byID := map[string]characterView{}
	for _, c := range chars {
		byID[c.ID] = c
	}
	if byID["ez"].LinkedTo != "2" || byID["ez"].Claimed || !byID["va"].NPC || byID["va"].Claimed || !byID["hn"].NPC {
		t.Fatalf("local rows = %+v", chars)
	}
	if _, err := st.LookupInvite(ctx, inv.Hash); err == nil {
		t.Fatal("the invite still resolves after adoption")
	}
	if m, _ := st.GetMeta(ctx, "S1"); m.Relinking {
		t.Fatal("still relinking")
	}

	// A re-POST is a no-op 200; another game is refused; the proposal is closed.
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"2"}}`), http.StatusOK, "re-adopt")
	led, _ := st.ListLedger(ctx, "S1")
	if n := len(led); n != 4 { // two releases, the assign, one relink
		t.Fatalf("re-adopt changed the ledger: %d entries", n)
	}
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"5","map":{}}`), http.StatusConflict, "adopt into another game")
	want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/adoption?game_id=1", ""), http.StatusConflict, "propose after adoption")
}

func TestAdopt_Refusals(t *testing.T) {
	t.Run("open trades are named", func(t *testing.T) {
		r, _, _ := adoptFixture(t)
		rec := do(t, r, http.MethodPost, "/api/party/parties/S1/trades", `{"from":"POOL","to":"CHARACTER#ez","coins":{"gp":1},"client_ulid":"T1"}`)
		want(t, rec, http.StatusCreated, "offer")
		rec = do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"2"}}`)
		want(t, rec, http.StatusConflict, "adopt with an open trade")
		var body struct {
			OpenTrades []string `json:"open_trades"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if len(body.OpenTrades) != 1 || body.OpenTrades[0] != "T1" {
			t.Fatalf("body = %s", rec.Body)
		}
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/trades/T1/cancel", ""), http.StatusOK, "cancel")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"2"}}`), http.StatusOK, "adopt once no trade is open")
	})
	t.Run("a game with legacy data", func(t *testing.T) {
		r, _, _ := adoptFixture(t)
		want(t, do(t, r, http.MethodPost, "/api/party/parties/1/ledger", `{"kind":"adjust","owner":"POOL","coins":{"gp":1},"client_ulid":"LG"}`), http.StatusCreated, "legacy write")
		want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/adoption?game_id=1", ""), http.StatusConflict, "propose")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{}}`), http.StatusConflict, "adopt")
	})
	t.Run("a game another party adopted", func(t *testing.T) {
		r, _, st := adoptFixture(t)
		if _, _, err := st.CreateParty(context.Background(), model.PartyMeta{ID: "S2", Name: "Other", GMSub: "7"}, "C2"); err != nil {
			t.Fatal(err)
		}
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S2/adopt", `{"game_id":"1","map":{}}`), http.StatusOK, "first adoption")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{}}`), http.StatusConflict, "second party, same game")
	})
	t.Run("bad maps", func(t *testing.T) {
		r, _, _ := adoptFixture(t)
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"99"}}`), http.StatusBadRequest, "map to a character not in the game")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"zz":""}}`), http.StatusBadRequest, "map a character not in the party")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"2","va":"2"}}`), http.StatusBadRequest, "two characters onto one")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"abc"}`), http.StatusBadRequest, "non-numeric game")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1a"}`), http.StatusBadRequest, "game id with a tail")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"01"}`), http.StatusBadRequest, "leading zero (lets-roll would cast it to game 1)")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"0"}`), http.StatusBadRequest, "game zero")
	})
}

func TestAdopt_NotGMOfTheGame(t *testing.T) {
	h, _ := newHandler(t, false, 0)
	if _, _, err := h.cfg.Store.CreateParty(context.Background(), model.PartyMeta{ID: "S1", Name: "Crew", GMSub: testSub}, "C1"); err != nil {
		t.Fatal(err)
	}
	r := partyRoutes(h)
	want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/adoption?game_id=1", ""), http.StatusForbidden, "propose")
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1"}`), http.StatusForbidden, "adopt")
}

// While items are still moving, writes wait (409), reads work, and re-POSTing adopt finishes.
func TestAdopt_FreezesWritesUntilRelinkFinishes(t *testing.T) {
	r, _, st := adoptFixture(t)
	ctx := context.Background()
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"2"}}`), http.StatusOK, "adopt")
	// Simulate an interrupted relink: the sword back on the old owner, a coin that
	// raced the link on it too, relinking set.
	items, _ := st.ListItems(ctx, "S1")
	if _, err := st.UpdateItem(ctx, "S1", items[0].ID, func(it model.Item) (model.Item, error) { it.Owner = "CHARACTER#ez"; return it, nil }); err != nil {
		t.Fatal(err)
	}
	stray := model.LedgerEntry{ID: "STRAY", Kind: model.LedgerAdjust, Allocations: []model.Allocation{{Owner: "CHARACTER#ez", Coins: model.Currency{GP: 2}}}}
	if err := st.PutLedger(ctx, "S1", stray); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateMeta(ctx, "S1", func(m model.PartyMeta) model.PartyMeta {
		m.Relinking, m.Relink = true, map[string]string{"CHARACTER#ez": "CHARACTER#2"}
		return m
	}); err != nil {
		t.Fatal(err)
	}
	rec := do(t, r, http.MethodPost, "/api/party/parties/1/ledger", `{"kind":"adjust","owner":"POOL","coins":{"gp":1},"client_ulid":"L9"}`)
	want(t, rec, http.StatusConflict, "write while relinking")
	if !strings.Contains(rec.Body.String(), "being linked") {
		t.Fatalf("body = %s", rec.Body)
	}
	want(t, do(t, r, http.MethodGet, "/api/party/parties/1/treasure", ""), http.StatusOK, "read while relinking")
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{"ez":"2"}}`), http.StatusOK, "finish")
	if items, _ = st.ListItems(ctx, "S1"); items[0].Owner != "CHARACTER#2" {
		t.Fatalf("sword owner after finish = %s", items[0].Owner)
	}
	led, _ := st.ListLedger(ctx, "S1")
	if bal := model.Balances(led); !model.IsZeroCurrency(bal["CHARACTER#ez"]) || bal["CHARACTER#2"] != (model.Currency{GP: 7}) {
		t.Fatalf("balances after finish = %+v", bal)
	}
	if m, _ := st.GetMeta(ctx, "S1"); m.Relinking || m.Relink != nil {
		t.Fatalf("meta after finish = %+v", m)
	}
	want(t, do(t, r, http.MethodPost, "/api/party/parties/1/ledger", `{"kind":"adjust","owner":"POOL","coins":{"gp":1},"client_ulid":"L9"}`), http.StatusCreated, "write after finish")
}

// Store.Adopt's conditions: one party per game, and META and roster unchanged since the read.
func TestStoreAdopt_Conditions(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*store.Store, store.Adoption) {
		st := store.New(newMem(), "t")
		old := model.PartyMeta{ID: "S1", Name: "Crew", GMSub: "7"}
		if _, _, err := st.CreateParty(ctx, old, "C1"); err != nil {
			t.Fatal(err)
		}
		c, _, err := st.CreateCharacter(ctx, "S1", model.Character{ID: "ez", Name: "Ezren"})
		if err != nil {
			t.Fatal(err)
		}
		old, _ = st.GetMeta(ctx, "S1")
		linked := old
		linked.LetsRollGameID, linked.Relinking = "1", true
		moved := c
		moved.NPC = true
		return st, store.Adoption{Old: old, Meta: linked, OldCharacters: []model.Character{c}, Characters: []model.Character{moved}}
	}
	t.Run("game already adopted", func(t *testing.T) {
		st, a := setup(t)
		if err := st.Adopt(ctx, a); err != nil {
			t.Fatal(err)
		}
		b := a
		b.Old, b.Meta.ID = model.PartyMeta{ID: "S2"}, "S2"
		if _, _, err := st.CreateParty(ctx, b.Old, "C2"); err != nil {
			t.Fatal(err)
		}
		b.Old, _ = st.GetMeta(ctx, "S2")
		b.OldCharacters, b.Characters = nil, nil
		if err := st.Adopt(ctx, b); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("second party for game 1: %v", err)
		}
	})
	t.Run("meta changed", func(t *testing.T) {
		st, a := setup(t)
		a.Old.Name = "Stale"
		if err := st.Adopt(ctx, a); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale meta: %v", err)
		}
	})
	t.Run("character changed", func(t *testing.T) {
		st, a := setup(t)
		a.OldCharacters[0].Name = "Stale"
		if err := st.Adopt(ctx, a); !errors.Is(err, store.ErrConflict) {
			t.Fatalf("stale character: %v", err)
		}
	})
	t.Run("too big", func(t *testing.T) {
		st, a := setup(t)
		a.Characters = make([]model.Character, 90)
		if err := st.Adopt(ctx, a); !errors.Is(err, store.ErrTooBig) {
			t.Fatalf("90 characters: %v", err)
		}
	})
}

// racingLedger lands the other finisher's entry right after this request reads
// the ledger, so both computed the same move from the same balances.
type racingLedger struct {
	*memDynamo
	land func()
}

func (d *racingLedger) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	out, err := d.memDynamo.Query(ctx, in, opts...)
	if v, ok := in.ExpressionAttributeValues[":sk"]; ok && av(v) == "LEDGER#" && d.land != nil {
		d.land()
		d.land = nil
	}
	return out, err
}

// Two finishers computing the same coin move: the second conflicts (409) instead
// of moving the coins again, and a retry then finds nothing left to move.
func TestAdopt_SecondFinisherCannotMoveCoinsTwice(t *testing.T) {
	_, mem, st := adoptFixture(t)
	ctx := context.Background()
	meta, err := st.UpdateMeta(ctx, "S1", func(m model.PartyMeta) model.PartyMeta {
		m.LetsRollGameID, m.Relinking, m.RelinkID = "1", true, "01RELINK"
		m.Relink = map[string]string{"CHARACTER#ez": "CHARACTER#2"}
		return m
	})
	if err != nil {
		t.Fatal(err)
	}
	led, _ := st.ListLedger(ctx, "S1")
	other, ok := relinkEntry(meta, led, time.Now())
	if !ok {
		t.Fatal("no coins to move")
	}
	race := &racingLedger{memDynamo: mem, land: func() {
		if err := st.PutLedger(ctx, "S1", other); err != nil {
			t.Fatal(err)
		}
	}}
	h := newHandlerMem(t, true, 0, mem)
	h.cfg.Store = store.New(race, "t")
	r := partyRoutes(h)
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1"}`), http.StatusConflict, "second finisher")
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1"}`), http.StatusOK, "retry")
	led, _ = st.ListLedger(ctx, "S1")
	if bal := model.Balances(led); bal["CHARACTER#2"] != (model.Currency{GP: 5}) || !model.IsZeroCurrency(bal["CHARACTER#ez"]) {
		t.Fatalf("balances = %+v", bal)
	}
}

// A later sweep that repeats an earlier move's amounts still gets its own key,
// or its write would conflict forever and the party would never unfreeze.
func TestRelinkEntry_LaterSweepGetsItsOwnID(t *testing.T) {
	meta := model.PartyMeta{RelinkID: "R", Relink: map[string]string{"CHARACTER#ez": "CHARACTER#2"}}
	five := model.LedgerEntry{ID: "A", Allocations: []model.Allocation{{Owner: "CHARACTER#ez", Coins: model.Currency{GP: 5}}}}
	first, _ := relinkEntry(meta, []model.LedgerEntry{five}, time.Now())
	stray := five
	stray.ID = "Z"
	again, ok := relinkEntry(meta, []model.LedgerEntry{five, first, stray}, time.Now())
	if !ok || again.ID == first.ID {
		t.Fatalf("sweep id %q, first %q", again.ID, first.ID)
	}
}
