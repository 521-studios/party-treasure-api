package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
)

func names(cs []characterView) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.ID)
	}
	return strings.Join(out, ",")
}

// stubWithInvite makes a party (GM gm-sub) with an unclaimed placeholder P and
// returns its id and invite token.
func stubWithInvite(t *testing.T, r http.Handler) (string, string) {
	t.Helper()
	var id, tok string
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		id = decodeAs[partyView](t, do(t, r, http.MethodPost, "/api/party/parties", `{"name":"Crew","client_ulid":"C1"}`)).ID
		want(t, do(t, r, http.MethodPost, "/api/party/parties/"+id+"/characters", `{"name":"Pip","client_ulid":"P"}`), http.StatusCreated, "add P")
		rec := do(t, r, http.MethodPut, "/api/party/parties/"+id+"/invite", `{}`)
		want(t, rec, http.StatusCreated, "make invite")
		tok = decodeAs[inviteView](t, rec).Token
	})
	return id, tok
}

func TestInvite_JoinPlayAndLeave(t *testing.T) {
	mem := newMem()
	r := stubRouter(t, mem)
	id, tok := stubWithInvite(t, r)
	P := "/api/party/parties/" + id

	asUser(t, "p1", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodGet, P, ""), http.StatusForbidden, "outsider reads party")
		got := decodeAs[inviteLookup](t, do(t, r, http.MethodPost, "/api/party/invites/lookup", `{"token":"`+tok+`"}`))
		if got.Party.Name != "Crew" || got.Party.AmGM || names(got.Characters) != "P" {
			t.Fatalf("lookup = %+v", got)
		}
		rec := do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`)
		want(t, rec, http.StatusOK, "claim P")
		if c := decodeAs[struct{ Character characterView }](t, rec).Character; !c.Mine || !c.Claimed {
			t.Fatalf("claimed = %+v", c)
		}
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`), http.StatusOK, "claim P again")
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 1 || l[0].ID != id {
			t.Fatalf("p1's parties = %+v", l)
		}
		want(t, do(t, r, http.MethodGet, P+"/treasure", ""), http.StatusOK, "player reads treasure")
	})

	asUser(t, "p2", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`), http.StatusConflict, "claim someone else's")
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","name":"Quill","client_ulid":"Q"}`), http.StatusCreated, "make own")
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","name":"Quill","client_ulid":"Q"}`), http.StatusOK, "make own, retried")
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","name":"Other","client_ulid":"P"}`), http.StatusConflict, "reuse P's id")
		if got := decodeAs[inviteLookup](t, do(t, r, http.MethodPost, "/api/party/invites/lookup", `{"token":"`+tok+`"}`)); names(got.Characters) != "Q" {
			t.Fatalf("p2 sees %s, want only Q", names(got.Characters))
		}
		want(t, do(t, r, http.MethodPost, P+"/characters/P/unclaim", ""), http.StatusForbidden, "unclaim another player's")
	})

	asUser(t, "p1", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, P+"/characters/P/unclaim", ""), http.StatusOK, "leave P")
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 0 {
			t.Fatalf("p1 still lists %+v after leaving", l)
		}
		want(t, do(t, r, http.MethodGet, P, ""), http.StatusForbidden, "ex-player reads party")
	})

	// The GM takes Q back from p2, and unclaiming the GM's own character keeps
	// them in their party.
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPost, P+"/characters/Q/unclaim", ""), http.StatusOK, "GM frees Q")
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","character_id":"P"}`), http.StatusOK, "GM claims P")
		want(t, do(t, r, http.MethodPost, P+"/characters/P/unclaim", ""), http.StatusOK, "GM frees own P")
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 1 {
			t.Fatalf("GM's parties = %+v", l)
		}
	})
	asUser(t, "p2", nil, func(t *testing.T) {
		if l := decodeAs[[]partyView](t, do(t, r, http.MethodGet, "/api/party/parties", "")); len(l) != 0 {
			t.Fatalf("p2 still lists %+v after the GM freed Q", l)
		}
	})
}

func TestInvite_RevokeAndReplace(t *testing.T) {
	r := stubRouter(t, newMem())
	id, old := stubWithInvite(t, r)
	P := "/api/party/parties/" + id
	lookup := func(tok string) int {
		return do(t, r, http.MethodPost, "/api/party/invites/lookup", `{"token":"`+tok+`"}`).Code
	}
	asUser(t, "gm-sub", nil, func(t *testing.T) {
		rec := do(t, r, http.MethodGet, P+"/invite", "")
		want(t, rec, http.StatusOK, "read invite")
		if strings.Contains(rec.Body.String(), "token") {
			t.Fatalf("GET shows the token: %s", rec.Body)
		}
		rec = do(t, r, http.MethodPut, P+"/invite", `{"expires_in_days":7}`)
		want(t, rec, http.StatusCreated, "replace invite")
		inv := decodeAs[inviteView](t, rec)
		if inv.ExpiresAt == nil || inv.Token == old {
			t.Fatalf("replacement = %+v", inv)
		}
		if lookup(old) != http.StatusNotFound || lookup(inv.Token) != http.StatusOK {
			t.Fatalf("after replace: old %d, new %d", lookup(old), lookup(inv.Token))
		}
		want(t, do(t, r, http.MethodDelete, P+"/invite", ""), http.StatusNoContent, "revoke")
		if lookup(inv.Token) != http.StatusNotFound {
			t.Fatal("revoked token still works")
		}
		want(t, do(t, r, http.MethodGet, P+"/invite", ""), http.StatusNotFound, "read revoked invite")
		want(t, do(t, r, http.MethodDelete, P+"/invite", ""), http.StatusNotFound, "revoke twice")
		want(t, do(t, r, http.MethodPut, P+"/invite", `{"expires_in_days":366}`), http.StatusBadRequest, "too long")
	})
	asUser(t, "p1", nil, func(t *testing.T) {
		want(t, do(t, r, http.MethodPut, P+"/invite", `{}`), http.StatusForbidden, "non-GM makes invite")
	})
}

// Every way a token fails is the same 404, and none of them reach a claim.
func TestInvite_DeadTokensAre404(t *testing.T) {
	mem := newMem()
	st := store.New(mem, "t")
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)
	if _, _, err := st.CreateParty(ctx, model.PartyMeta{ID: "S1", Name: "Crew", GMSub: "gm-sub"}, "C1"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateParty(ctx, model.PartyMeta{ID: "S2", Name: "Adopted", GMSub: "gm-sub", LetsRollGameID: "77"}, "C2"); err != nil {
		t.Fatal(err)
	}
	expired, adopted := strings.Repeat("e", 43), strings.Repeat("a", 43)
	for _, inv := range []model.PartyInvite{
		{Hash: hashToken(expired), PartyID: "S1", ExpiresAt: &past},
		{Hash: hashToken(adopted), PartyID: "S2"},
	} {
		if err := st.PutInvite(ctx, inv); err != nil {
			t.Fatal(err)
		}
	}
	r := stubRouter(t, mem)
	asUser(t, "p1", nil, func(t *testing.T) {
		for what, tok := range map[string]string{"malformed": "short", "unknown": strings.Repeat("u", 43), "expired": expired, "adopted": adopted} {
			want(t, do(t, r, http.MethodPost, "/api/party/invites/lookup", `{"token":"`+tok+`"}`), http.StatusNotFound, what+" lookup")
			want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`","name":"X","client_ulid":"X"}`), http.StatusNotFound, what+" claim")
		}
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+expired+`","character_id":"P","name":"X"}`), http.StatusBadRequest, "both ways at once")
	})
	if l, _ := st.ListUserParties(ctx, "p1"); len(l) != 0 {
		t.Fatalf("a dead token joined p1 to %+v", l)
	}
}
