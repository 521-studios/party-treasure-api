package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
)

// partyRoutesUnder lists every /parties/{id} route, so a deleted party can be
// checked against all of them.
var partyRoutesUnder = []struct{ method, path, body string }{
	{http.MethodGet, "", ""},
	{http.MethodGet, "/characters", ""},
	{http.MethodPost, "/characters", `{"name":"x","client_ulid":"X"}`},
	{http.MethodPatch, "/characters/P", `{"name":"x"}`},
	{http.MethodPost, "/characters/P/unclaim", ""},
	{http.MethodPut, "/invite", `{}`},
	{http.MethodGet, "/invite", ""},
	{http.MethodDelete, "/invite", ""},
	{http.MethodGet, "/adoption", ""},
	{http.MethodPost, "/adopt", `{}`},
	{http.MethodPost, "/lets-roll-game", `{}`},
	{http.MethodPatch, "/items/I", `{}`},
	{http.MethodPost, "/items/I/sell", `{}`},
	{http.MethodPost, "/ledger", `{"kind":"adjust","coins":{"gp":1}}`},
	{http.MethodGet, "/treasure", ""},
	{http.MethodGet, "/settings", ""},
	{http.MethodPatch, "/settings", `{}`},
	{http.MethodPost, "/trades", `{}`},
	{http.MethodGet, "/trades", ""},
	{http.MethodPost, "/trades/T/accept", ""},
	{http.MethodPost, "/trades/T/decline", ""},
	{http.MethodPost, "/trades/T/cancel", ""},
	{http.MethodPost, "/releases", `{"client_ulid":"R2","coins":{"gp":1}}`},
}

func purgeMarkers(mem *memDynamo) int {
	n := 0
	for _, it := range mem.items {
		if av(it["pk"]) == "PURGE" {
			n++
		}
	}
	return n
}

func TestDeleteParty_HidesFromEveryPathAndRestores(t *testing.T) {
	mem := newMem()
	r := stubRouter(t, mem)
	id, tok := stubWithInvite(t, r)
	base := "/api/party/parties/" + id
	asUser(t, "player-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`), http.StatusOK, "claim")
	})
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, base+"/releases", `{"client_ulid":"R1","coins":{"gp":7}}`), http.StatusCreated, "release")
	})
	asUser(t, "player-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodDelete, base, ""), http.StatusForbidden, "player deletes")
	})
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodDelete, base, ""), http.StatusNoContent, "delete")
		want(t, do(t, r, http.MethodDelete, base, ""), http.StatusNoContent, "delete again")
	})
	if n := purgeMarkers(mem); n != 1 {
		t.Fatalf("purge markers = %d, want 1", n)
	}

	for _, who := range []string{"gm-sub", "player-sub"} {
		asUser(t, who, nil, func(t *testing.T) {
			if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 0 {
				t.Errorf("%s's list = %+v, want none", who, l)
			}
			for _, c := range partyRoutesUnder {
				want(t, do(t, r, c.method, base+c.path, c.body), http.StatusNotFound, who+" "+c.method+" "+c.path)
			}
			want(t, do(t, r, http.MethodPost, "/api/party/invites/lookup", `{"token":"`+tok+`"}`), http.StatusNotFound, who+" invite lookup")
			want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`), http.StatusNotFound, who+" invite claim")
		})
	}
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"C1"}`), http.StatusGone, "create replay")
		l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties?deleted=true", ""))
		if len(l) != 1 || l[0].ID != id || l[0].DeletedAt == nil || l[0].PurgeAt == nil || !l[0].PurgeAt.Equal(l[0].DeletedAt.Add(store.PurgeAfter)) {
			t.Fatalf("deleted list = %+v", l)
		}
	})
	asUser(t, "player-sub", nil, func(t *testing.T) {
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties?deleted=true", "")); len(l) != 0 {
			t.Fatalf("player's deleted list = %+v", l)
		}
		want(t, do(t, r, http.MethodPost, base+"/restore", ""), http.StatusNotFound, "player restores")
		want(t, do(t, r, http.MethodDelete, base, ""), http.StatusNotFound, "player deletes a hidden party")
	})
	// EB's service release skips resolveParty; it must not reach a deleted party either.
	svc := partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), ServiceReleaseRoleARN: cfgRole}})
	if rec := doWithIAM(t, svc, http.MethodPost, base+"/releases", okCaller, `{"client_ulid":"S1","coins":{"gp":1}}`); rec.Code != http.StatusNotFound {
		t.Fatalf("service release into a deleted party = %d %s, want 404", rec.Code, rec.Body)
	}

	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, base+"/restore", ""), http.StatusOK, "restore")
		want(t, do(t, r, http.MethodPost, base+"/restore", ""), http.StatusNotFound, "restore a live party")
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 1 || l[0].ID != id {
			t.Fatalf("restored list = %+v", l)
		}
		if b := do(t, r, http.MethodGet, base+"/treasure", "").Body.String(); !strings.Contains(b, `"gp":7`) {
			t.Fatalf("restored treasure lost its coins: %s", b)
		}
		want(t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"C1"}`), http.StatusOK, "create replay after restore")
	})
	asUser(t, "player-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodGet, base+"/treasure", ""), http.StatusOK, "player after restore")
		want(t, do(t, r, http.MethodPost, "/api/party/invites/lookup", `{"token":"`+tok+`"}`), http.StatusOK, "invite after restore")
	})
	if n := purgeMarkers(mem); n != 0 {
		t.Fatalf("purge markers after restore = %d, want 0", n)
	}
	if rec := doWithIAM(t, svc, http.MethodPost, base+"/releases", okCaller, `{"client_ulid":"S1","coins":{"gp":1}}`); rec.Code != http.StatusCreated {
		t.Fatalf("service release after restore = %d %s", rec.Code, rec.Body)
	}
}

func TestDeleteParty_Refusals(t *testing.T) {
	mem := newMem()
	st := store.New(mem, "t")
	r := stubRouter(t, mem)
	ctx := context.Background()
	var linked, old string
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		linked = decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"L","client_ulid":"L"}`)).ID
		old = decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"O","client_ulid":"O"}`)).ID
	})
	if _, err := st.UpdateMeta(ctx, linked, func(m model.PartyMeta) model.PartyMeta { m.LetsRollGameID = "77"; return m }); err != nil {
		t.Fatal(err)
	}
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/"+linked, ""), http.StatusConflict, "delete a linked party")
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/41", ""), http.StatusNotFound, "delete a lets-roll game")
		want(t, do(t, r, http.MethodPost, "/api/party/parties/41/restore", ""), http.StatusNotFound, "restore a lets-roll game")
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/"+old, ""), http.StatusNoContent, "delete")
	})
	// Past PurgeAfter the party can't come back and isn't offered.
	m, err := st.GetMetaIncludingDeleted(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateMeta(ctx, old, func(m model.PartyMeta) model.PartyMeta {
		at := m.DeletedAt.Add(-store.PurgeAfter - time.Minute)
		m.DeletedAt = &at
		return m
	}); err != nil || m.DeletedAt == nil {
		t.Fatal(err, m.DeletedAt)
	}
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+old+"/restore", ""), http.StatusNotFound, "restore past 30 days")
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties?deleted=true", "")); len(l) != 0 {
			t.Fatalf("deleted list past 30 days = %+v", l)
		}
	})
}

func TestCreateParty_CapSkipsDeletedParties(t *testing.T) {
	mem := newMem()
	r := partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), PartyCap: 1}})
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		create := func(cu string) string { return `{"name":"Crew","client_ulid":"` + cu + `"}` }
		first := decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", create("C1"))).ID
		rec := do(t, r, http.MethodPost, "/api/party/parties", create("C2"))
		want(t, rec, http.StatusTooManyRequests, "over the cap")
		if !strings.Contains(rec.Body.String(), "delete one or link one") {
			t.Fatalf("429 body = %s", rec.Body)
		}
		want(t, do(t, r, http.MethodDelete, "/api/party/parties/"+first, ""), http.StatusNoContent, "delete")
		want(t, do(t, r, http.MethodPost, "/api/party/parties", create("C2")), http.StatusCreated, "after deleting one")
		want(t, do(t, r, http.MethodPost, "/api/party/parties", create("C1")), http.StatusGone, "replay of the deleted one at the cap")
	})
}
