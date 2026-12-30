package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
)

// createFails, when set, is the status and body the stub answers POST /api/v1/games with.
var createFails struct {
	code int
	body string
}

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
	if createFails.code != 0 {
		w.WriteHeader(createFails.code)
		_, _ = w.Write([]byte(createFails.body))
		return
	}
	_ = json.NewDecoder(r.Body).Decode(&lastCreate.body)
	lastCreate.authz, lastCreate.svc, lastCreate.access = r.Header.Get("Authorization"), r.Header.Get("X-Service-Token"), r.Header.Get("X-Access-Token")
	type ch struct {
		ID  int     `json:"id"`
		Src *string `json:"source_character_id"`
	}
	out := []ch{{ID: 100}}
	testRoster = []letsroll.Member{{PrincipalID: "7", CharacterID: 100, CharacterName: "GM"}}
	for i, c := range lastCreate.body.Characters {
		src := c.SourceCharacterID
		out = append(out, ch{ID: 101 + i, Src: &src})
		testRoster = append(testRoster, letsroll.Member{PrincipalID: "7", CharacterID: 101 + i, CharacterName: c.Name})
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

func TestCreateGame_Refusals(t *testing.T) {
	t.Run("only the GM", func(t *testing.T) {
		r, _, _ := adoptFixture(t)
		lastCreate.calls = 0
		asUser(t, "8", testRoster, func(t *testing.T) {
			want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/lets-roll-game", ""), http.StatusForbidden, "player creates a game")
		})
		if lastCreate.calls != 0 {
			t.Fatal("lets-roll was called for a player")
		}
	})
	t.Run("a legacy party is already a game", func(t *testing.T) {
		r, _, _ := adoptFixture(t)
		want(t, do(t, r, http.MethodPost, "/api/party/parties/1/lets-roll-game", ""), http.StatusConflict, "create from a legacy party")
	})
	for _, c := range []struct {
		name       string
		code       int
		body, want string
		status     int
	}{
		{"lets-roll's 422 is a 400 with its reason", http.StatusUnprocessableEntity, `{"error":"at most 100 characters"}`, "at most 100 characters", http.StatusBadRequest},
		{"lets-roll's 403 is a 403", http.StatusForbidden, ``, "refused to create", http.StatusForbidden},
		{"lets-roll's 500 is a 502", http.StatusInternalServerError, ``, "could not reach", http.StatusBadGateway},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _, st := adoptFixture(t)
			createFails.code, createFails.body = c.code, c.body
			t.Cleanup(func() { createFails.code, createFails.body = 0, "" })
			rec := do(t, r, http.MethodPost, "/api/party/parties/S1/lets-roll-game", "")
			want(t, rec, c.status, c.name)
			if !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("body = %s", rec.Body)
			}
			if m, _ := st.GetMeta(context.Background(), "S1"); m.LetsRollGameID != "" {
				t.Fatalf("linked after a failed create: %+v", m)
			}
		})
	}
}

// A link interrupted mid-move finishes from POST /lets-roll-game too, without
// asking lets-roll again (followAdoption lets it through while relinking).
func TestCreateGame_FinishesAnInterruptedLink(t *testing.T) {
	r, _, st := adoptFixture(t)
	ctx := context.Background()
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/lets-roll-game", ""), http.StatusOK, "create game")
	items, _ := st.ListItems(ctx, "S1")
	if _, err := st.UpdateItem(ctx, "S1", items[0].ID, func(it model.Item) (model.Item, error) { it.Owner = "CHARACTER#ez"; return it, nil }); err != nil {
		t.Fatal(err)
	}
	to := lastCreateID(t, "ez")
	if _, err := st.UpdateMeta(ctx, "S1", func(m model.PartyMeta) model.PartyMeta {
		m.Relinking, m.Relink = true, map[string]string{"CHARACTER#ez": to}
		return m
	}); err != nil {
		t.Fatal(err)
	}
	lastCreate.calls = 0
	if got := do(t, r, http.MethodGet, "/api/party/parties/S1", "").Body.String(); !strings.Contains(got, `"relinking":true`) {
		t.Fatalf("party view mid-relink = %s, want relinking:true", got)
	}
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/lets-roll-game", ""), http.StatusOK, "finish via create")
	if got := do(t, r, http.MethodGet, "/api/party/parties/S1", "").Body.String(); strings.Contains(got, "relinking") {
		t.Fatalf("party view after finish = %s, want no relinking", got)
	}
	if items, _ = st.ListItems(ctx, "S1"); items[0].Owner != to {
		t.Fatalf("sword owner after finish = %s, want %s", items[0].Owner, to)
	}
	if m, _ := st.GetMeta(ctx, "S1"); m.Relinking || lastCreate.calls != 0 {
		t.Fatalf("relinking %v, lets-roll calls %d", m.Relinking, lastCreate.calls)
	}
}

// lastCreateID is the owner key of the game character the stub created for src.
func lastCreateID(t *testing.T, src string) string {
	t.Helper()
	for i, c := range lastCreate.body.Characters {
		if c.SourceCharacterID == src {
			return "CHARACTER#" + strconv.Itoa(101+i)
		}
	}
	t.Fatalf("no created character for %s", src)
	return ""
}
