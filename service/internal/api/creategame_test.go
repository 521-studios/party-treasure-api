package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
)

// lastCreate is what the lets-roll stub's POST /api/v1/games last received.
var lastCreate struct {
	calls                       int
	body                        letsroll.NewGame
	authz, svc, access, created string
}

// createGameServer answers POST /api/v1/games as lets-roll does: game 3, its own
// "GM" character first, then one character per requested one (ids 101…) echoing
// source_character_id, all held by the GM (testSub). testRoster becomes them.
func createGameServer(w http.ResponseWriter, r *http.Request) {
	lastCreate.calls++
	_ = json.NewDecoder(r.Body).Decode(&lastCreate.body)
	lastCreate.authz, lastCreate.svc, lastCreate.access = r.Header.Get("Authorization"), r.Header.Get("X-Service-Token"), r.Header.Get("X-Access-Token")
	type ch struct {
		ID  int     `json:"id"`
		Src *string `json:"source_character_id"`
	}
	out := []ch{{ID: 100}}
	testRoster = []letsroll.Member{{UserID: 7, CharacterID: 100, CharacterName: "GM"}}
	for i, c := range lastCreate.body.Characters {
		src := c.SourceCharacterID
		out = append(out, ch{ID: 101 + i, Src: &src})
		testRoster = append(testRoster, letsroll.Member{UserID: 7, CharacterID: 101 + i, CharacterName: c.Name})
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"game": map[string]any{"id": 3, "name": lastCreate.body.Name, "am_gm": true}, "characters": out})
}

func TestCreateGame_CreatesLinksAndMapsEveryCharacter(t *testing.T) {
	r, _, st := adoptFixture(t)
	lastCreate.calls = 0
	rec := do(t, r, http.MethodPost, "/api/party/parties/S1/lets-roll-game", "")
	want(t, rec, http.StatusOK, "create game")
	if got := decodeAs[partyView](t, rec); got.LetsRollGameID != "3" || got.ID != "S1" {
		t.Fatalf("created = %+v", got)
	}
	b := lastCreate.body
	if b.Name != "Crew" || b.SourcePartyID != "S1" || len(b.Characters) != 3 {
		t.Fatalf("create body = %+v", b)
	}
	owners := map[string]string{}
	for _, c := range b.Characters {
		owners[c.SourceCharacterID] = c.OwnerSub
	}
	if owners["ez"] != "8" || owners["va"] != "9" || owners["hn"] != "" {
		t.Fatalf("owner subs = %v", owners)
	}
	if lastCreate.authz != "Bearer user-bearer" || lastCreate.svc != "" {
		t.Fatalf("headers: authz %q svc %q", lastCreate.authz, lastCreate.svc)
	}

	// Every character is mapped to its copy (by echoed id, not position), and Ezren's sword and coins follow.
	chars := decodeAs[[]characterView](t, do(t, r, http.MethodGet, "/api/party/parties/S1/characters", ""))
	linked := map[string]string{}
	for _, c := range chars {
		linked[c.ID] = c.LinkedTo
	}
	ezTo := "CHARACTER#" + linked["ez"]
	if linked["ez"] == "" || linked["va"] == "" || linked["hn"] == "" || linked["ez"] == linked["va"] {
		t.Fatalf("linked = %v", linked)
	}
	tr := decodeAs[struct {
		Items    []model.Item
		Balances map[string]model.Currency
	}](t, do(t, r, http.MethodGet, "/api/party/parties/3/treasure", ""))
	if len(tr.Items) != 1 || tr.Items[0].Owner != ezTo || tr.Balances[ezTo] != (model.Currency{GP: 5}) {
		t.Fatalf("treasure = %+v", tr)
	}

	// A retry finishes nothing new and doesn't ask lets-roll again.
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/lets-roll-game", ""), http.StatusOK, "retry")
	if lastCreate.calls != 1 {
		t.Fatalf("lets-roll create calls = %d", lastCreate.calls)
	}
	if m, _ := st.GetMeta(context.Background(), "S1"); m.Relinking || m.LetsRollGameID != "3" {
		t.Fatalf("meta = %+v", m)
	}
}

func TestCreateGame_OpenTradesRefusedBeforeLetsRoll(t *testing.T) {
	r, _, _ := adoptFixture(t)
	lastCreate.calls = 0
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/trades", `{"from":"POOL","to":"CHARACTER#ez","coins":{"gp":1},"client_ulid":"T1"}`), http.StatusCreated, "offer")
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/lets-roll-game", ""), http.StatusConflict, "create with an open trade")
	if lastCreate.calls != 0 {
		t.Fatal("lets-roll was asked to create a game the link would refuse")
	}
}
