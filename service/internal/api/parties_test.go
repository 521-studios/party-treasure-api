package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// stubRouter serves the party routes over mem with a lets-roll that fails the
// test if it's asked anything: a stub party never needs it.
func stubRouter(t *testing.T, mem *memDynamo) http.Handler {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("lets-roll was called for %s", r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	return partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New(srv.URL)}})
}

func decodeAs[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return v
}

func want(t *testing.T, rec *httptest.ResponseRecorder, code int, what string) {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("%s = %d, want %d; body=%s", what, rec.Code, code, rec.Body)
	}
}

func TestStubParty_CreateIsIdempotentAndListed(t *testing.T) {
	mem := newMem()
	r := stubRouter(t, mem)
	var p partyView
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		rec := do(t, r, http.MethodPost, "/api/party/parties", `{"name":"  The Crew  ","client_ulid":"C1"}`)
		want(t, rec, http.StatusCreated, "create")
		p = decodeAs[partyView](t, rec)
		if p.ID == "" || p.ID == "C1" || p.Name != "The Crew" || !p.AmGM || p.LetsRollGameID != "" {
			t.Fatalf("created %+v", p)
		}
		again := do(t, r, http.MethodPost, "/api/party/parties", `{"name":"The Crew","client_ulid":"C1"}`)
		want(t, again, http.StatusOK, "retry")
		if got := decodeAs[partyView](t, again); got.ID != p.ID {
			t.Fatalf("retry made another party: %s vs %s", got.ID, p.ID)
		}
		list := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", ""))
		if len(list) != 1 || list[0].ID != p.ID {
			t.Fatalf("GM's list = %+v", list)
		}
		got := decodeAs[partyView](t, do(t, r, http.MethodGet, "/api/party/parties/"+p.ID, ""))
		if got.Name != "The Crew" || !got.AmGM {
			t.Fatalf("GET party = %+v", got)
		}
	})
	asUser(t, "stranger", nil, func(t *testing.T) {
		if list := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(list) != 0 {
			t.Fatalf("stranger's list = %+v", list)
		}
		want(t, do(t, r, http.MethodGet, "/api/party/parties/"+p.ID, ""), http.StatusForbidden, "stranger GET party")
		// The same client_ulid from another user is their own, separate create.
		rec := do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Mine","client_ulid":"C1"}`)
		want(t, rec, http.StatusCreated, "stranger create")
		if decodeAs[partyView](t, rec).ID == p.ID {
			t.Fatal("another user's create returned the first user's party")
		}
	})
}

func TestStubParty_CreateValidates(t *testing.T) {
	r := stubRouter(t, newMem())
	for _, body := range []string{`{"name":"","client_ulid":"C1"}`, `{"name":"x","client_ulid":""}`, `{"name":"x","client_ulid":"a b"}`, `{"name":"x"}`} {
		want(t, do(t, r, http.MethodPost, "/api/party/parties", body), http.StatusBadRequest, body)
	}
}

// A stub's roster drives membership and controls: the GM runs it, a player who
// plays a character is a member and acts only for that character, and treasure
// works as on any party, without lets-roll.
func TestStubParty_RosterTreasureAndTrades(t *testing.T) {
	mem := newMem()
	r := stubRouter(t, mem)
	var id string
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		id = decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"C1"}`)).ID
		for _, c := range []string{`{"name":"Valeros","client_ulid":"V"}`, `{"name":"Old Tom","client_ulid":"T"}`} {
			want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/characters", c), http.StatusCreated, "add "+c)
		}
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/characters", `{"name":"Valeros","client_ulid":"V"}`), http.StatusOK, "retry add")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/characters", `{"name":"Other","client_ulid":"V"}`), http.StatusConflict, "reuse id")
		rec := do(t, r, http.MethodPatch, "/api/party/parties/"+id+"/characters/T", `{"name":"Tom the Elder"}`)
		want(t, rec, http.StatusOK, "rename")
		if c := decodeAs[characterView](t, rec); c.Name != "Tom the Elder" || c.Owner != "CHARACTER#T" || c.Claimed {
			t.Fatalf("renamed %+v", c)
		}
		want(t, do(t, r, http.MethodPatch, "/api/party/parties/"+id+"/characters/nope", `{"name":"x"}`), http.StatusNotFound, "rename missing")
		// Release to the stub and pay Valeros 30gp.
		rec = do(t, r, http.MethodPost, "/api/party/parties/"+id+"/releases", `{"client_ulid":"R1","coins":{"gp":100},"items":[{"ref":{"game_id":"g"},"name":"Sword","qty":1}]}`)
		want(t, rec, http.StatusCreated, "release")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/ledger", `{"kind":"assign","to":"CHARACTER#V","coins":{"gp":30}}`), http.StatusCreated, "assign")
	})
	// The player who plays Valeros (a claim arrives with invites; set it directly here).
	if _, err := store.New(mem, "t").UpdateCharacter(context.Background(), id, "V", func(c model.Character) (model.Character, error) {
		c.OwnerSub = "player-sub"
		return c, nil
	}); err != nil {
		t.Fatal(err)
	}
	asUser(t, "player-sub", nil, func(t *testing.T) {
		roster := decodeAs[[]characterView](t, do(t, r, http.MethodGet, "/api/party/parties/"+id+"/characters", ""))
		by := map[string]characterView{}
		for _, c := range roster {
			by[c.ID] = c
		}
		if len(roster) != 2 || !by["V"].Mine || !by["V"].Claimed || by["T"].Mine || by["T"].Claimed {
			t.Fatalf("player's roster = %+v", roster)
		}
		if p := decodeAs[partyView](t, do(t, r, http.MethodGet, "/api/party/parties/"+id, "")); p.AmGM {
			t.Fatal("player is GM")
		}
		want(t, do(t, r, http.MethodGet, "/api/party/parties/"+id+"/treasure", ""), http.StatusOK, "player treasure")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/characters", `{"name":"x","client_ulid":"X"}`), http.StatusForbidden, "player adds character")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/trades", `{"from":"CHARACTER#T","to":"CHARACTER#V","coins":{"gp":1}}`), http.StatusForbidden, "player trades from an NPC")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/trades", `{"from":"CHARACTER#V","to":"CHARACTER#T","coins":{"gp":1}}`), http.StatusCreated, "player trades from own character")
	})
	asUser(t, "stranger", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodGet, "/api/party/parties/"+id+"/treasure", ""), http.StatusForbidden, "stranger treasure")
	})
}

// A legacy party (no META: its id is the lets-roll game id) keeps asking
// lets-roll, and its roster routes say the roster lives there.
func TestLegacyParty_RosterLivesInLetsRoll(t *testing.T) {
	h, _ := newHandler(t, true, 0)
	r := partyRoutes(h)
	got := decodeAs[partyView](t, do(t, r, http.MethodGet, "/api/party/parties/g1", ""))
	if got.ID != "g1" || got.LetsRollGameID != "g1" || !got.AmGM {
		t.Fatalf("legacy party = %+v", got)
	}
	want(t, do(t, r, http.MethodGet, "/api/party/parties/g1/characters", ""), http.StatusConflict, "legacy roster")
	want(t, do(t, r, http.MethodPost, "/api/party/parties/g1/characters", `{"name":"x","client_ulid":"X"}`), http.StatusConflict, "legacy add character")
}

// A party whose META names a lets-roll game (an adopted stub) asks lets-roll
// about that game, not the party id, and keeps its own name. Its USER# rows
// don't list it: lets-roll lists linked parties.
func TestLinkedParty_AsksLetsRollAboutItsGame(t *testing.T) {
	mem := newMem()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		_ = json.NewEncoder(w).Encode(letsroll.Game{ID: 77, Name: "LR name", AmGM: true})
	}))
	t.Cleanup(srv.Close)
	r := partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New(srv.URL)}})
	st := store.New(mem, "t")
	if _, _, err := st.CreateParty(context.Background(), model.PartyMeta{ID: "S1", Name: "Crew", GMSub: testSub}, "C1"); err != nil {
		t.Fatal(err)
	}
	k := map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "PARTY#S1"}, "sk": &types.AttributeValueMemberS{Value: "META"}}
	k["payload"] = &types.AttributeValueMemberS{Value: `{"id":"S1","name":"Crew","gm_sub":"` + testSub + `","lets_roll_game_id":"77"}`}
	mem.items[ck(k)] = k

	got := decodeAs[partyView](t, do(t, r, http.MethodGet, "/api/party/parties/S1", ""))
	if got.Name != "Crew" || got.LetsRollGameID != "77" || !got.AmGM {
		t.Fatalf("linked party = %+v", got)
	}
	if len(asked) != 1 || asked[0] != "/api/v1/games/77" {
		t.Fatalf("lets-roll asked %v, want /api/v1/games/77", asked)
	}
	// A linked (adopted) party lists its local rows: leftover NPCs and old names.
	want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/characters", ""), http.StatusOK, "linked party's local rows")
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/characters", `{"name":"X","client_ulid":"x"}`), http.StatusConflict, "add to a linked roster")
	if list := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(list) != 0 {
		t.Fatalf("linked party listed as a stub: %+v", list)
	}
}

// queryFails is memDynamo with every Query failing: GetMeta works, the roster read doesn't.
type queryFails struct{ *memDynamo }

func (queryFails) Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return nil, errors.New("boom")
}

// resolveParty fails closed: a store error is a 500, never a pass or a lets-roll fallback.
func TestResolveParty_StoreErrorsFailClosed(t *testing.T) {
	mem := newMem()
	if _, _, err := store.New(mem, "t").CreateParty(context.Background(), model.PartyMeta{ID: "S1", Name: "Crew", GMSub: testSub}, "C1"); err != nil {
		t.Fatal(err)
	}
	for name, db := range map[string]store.DynamoAPI{"GetMeta fails": errDynamo{}, "roster read fails": queryFails{mem}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("%s: lets-roll was called", name)
		}))
		r := partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(db, "t"), LetsRoll: letsroll.New(srv.URL)}})
		want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/treasure", ""), http.StatusInternalServerError, name)
		srv.Close()
	}
}

func TestCharacterRoutes_Validate(t *testing.T) {
	r := stubRouter(t, newMem())
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		id := decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"C1"}`)).ID
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/characters", `{"name":"Tom","client_ulid":"T"}`), http.StatusCreated, "add")
		for _, body := range []string{`{"name":"","client_ulid":"X"}`, `{"name":"x","client_ulid":"a#b"}`} {
			want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/characters", body), http.StatusBadRequest, "add "+body)
		}
		want(t, do(t, r, http.MethodPatch, "/api/party/parties/"+id+"/characters/T", `{"name":"  "}`), http.StatusBadRequest, "rename blank")
	})
}

// UpdateCharacter writes only over the row it read: an edit that landed in
// between makes it a conflict, not a silent overwrite.
func TestUpdateCharacter_LostRaceIsConflict(t *testing.T) {
	st := store.New(newMem(), "t")
	ctx := context.Background()
	if _, _, err := st.CreateCharacter(ctx, "S1", model.Character{ID: "T", Name: "Tom"}); err != nil {
		t.Fatal(err)
	}
	_, err := st.UpdateCharacter(ctx, "S1", "T", func(c model.Character) (model.Character, error) {
		if _, err := st.UpdateCharacter(ctx, "S1", "T", func(c model.Character) (model.Character, error) { c.Name = "Theirs"; return c, nil }); err != nil {
			t.Fatal(err)
		}
		c.Name = "Mine"
		return c, nil
	})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("lost race = %v, want ErrConflict", err)
	}
}

func TestCreateParty_RefusesTokenWithNoSubject(t *testing.T) {
	r := stubRouter(t, newMem())
	asUser(t, "", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"C1"}`), http.StatusUnauthorized, "no-sub create")
	})
}

// createRace makes every create lose its condition, then answers the read of
// the client_ulid row with getErr (nil = the row isn't there).
type createRace struct {
	*memDynamo
	getErr error
}

func (createRace) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, conditionFailed()
}

func (c createRace) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}
	return c.memDynamo.GetItem(ctx, in, o...)
}

// A create that lost to a write that isn't its own retry is a 409 to retry; a
// failed read while finding out is a 500, never a misleading 409.
func TestCreateParty_LostRaceAndReadErrors(t *testing.T) {
	for name, c := range map[string]struct {
		db   createRace
		code int
	}{
		"lost to another write": {createRace{memDynamo: newMem()}, http.StatusConflict},
		"read fails":            {createRace{memDynamo: newMem(), getErr: errors.New("boom")}, http.StatusInternalServerError},
	} {
		r := partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(c.db, "t"), LetsRoll: letsroll.New("http://127.0.0.1:1")}})
		want(t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"C1"}`), c.code, name)
	}
}

// Past PartyCap unlinked parties a new create is a 429, a retry of one that went
// through still answers 200, and another's party or a linked one doesn't count. (ivnf)
func TestCreateParty_CapPerUser(t *testing.T) {
	mem := newMem()
	st := store.New(mem, "t")
	r := partyRoutes(&handler{cfg: Config{Env: "test", Store: st, LetsRoll: letsroll.New("http://127.0.0.1:1"), PartyCap: 2}})
	create := func(ulid string) *httptest.ResponseRecorder {
		return do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"`+ulid+`"}`)
	}
	var first string
	// A party gm-sub only plays in doesn't count against them.
	var other, tok string
	asUser(t, "other", nil, func(t *testing.T) {
		other = decodeAs[partyView](t, create("O1")).ID
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+other+"/characters", `{"name":"Pip","client_ulid":"P"}`), http.StatusCreated, "add P")
		tok = decodeAs[inviteView](t, do(t, r, http.MethodPut, "/api/party/parties/"+other+"/invite", `{}`)).Token
	})
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`), http.StatusOK, "play in another's party")
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 1 || l[0].ID != other {
			t.Fatalf("gm-sub's parties = %+v", l)
		}
	})
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		rec := create("C1")
		want(t, rec, http.StatusCreated, "first")
		first = decodeAs[partyView](t, rec).ID
		want(t, create("C2"), http.StatusCreated, "second")
		rec = create("C3")
		want(t, rec, http.StatusTooManyRequests, "third, over the cap")
		if !strings.Contains(rec.Body.String(), "you already run 2 parties") {
			t.Fatalf("429 body = %s", rec.Body)
		}
		want(t, create("C2"), http.StatusOK, "retry of the second at the cap")
	})
	if _, err := st.UpdateMeta(context.Background(), first, func(m model.PartyMeta) model.PartyMeta { m.LetsRollGameID = "77"; return m }); err != nil {
		t.Fatal(err)
	}
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, create("C4"), http.StatusCreated, "after linking one")
	})
}

func TestPartyCapConfig(t *testing.T) {
	if (Config{}).partyCap() != DefaultPartyCap || (Config{PartyCap: 7}).partyCap() != 7 {
		t.Fatal("partyCap: unset must be the default, a set cap itself")
	}
	for v, wantN := range map[string]int{"": 0, "1": 1, "200": 200} {
		if n, err := parsePartyCap(v); err != nil || n != wantN {
			t.Errorf("parsePartyCap(%q) = %d, %v", v, n, err)
		}
	}
	for _, v := range []string{"0", "-3", "fifty", "5x"} {
		if _, err := parsePartyCap(v); err == nil {
			t.Errorf("parsePartyCap(%q) accepted", v)
		}
	}
}
