package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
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
