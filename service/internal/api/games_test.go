package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
)

// fakeGames is membership-service: the caller GMs game 1, and lets-roll must not be asked.
type fakeGames struct {
	gm        bool
	err       error // every call
	rosterErr error // FetchMembers only
	asked     []string
}

func (f *fakeGames) note(u letsroll.User, what string) { f.asked = append(f.asked, u.Subject+" "+what) }

func (f *fakeGames) FetchGame(_ context.Context, u letsroll.User, id string) (letsroll.Game, error) {
	f.note(u, "game "+id)
	return letsroll.Game{ID: 1, Name: "Camp", AmGM: f.gm}, f.err
}

func (f *fakeGames) FetchMembers(_ context.Context, u letsroll.User, id string) ([]letsroll.Member, error) {
	f.note(u, "members "+id)
	return []letsroll.Member{
		{PrincipalID: "7", CharacterID: 1, CharacterName: "Ezren", Username: "ann"},
		{PrincipalID: "secret-sub", CharacterID: 2, CharacterName: "Kyra", Username: "bo"},
		{PrincipalID: "secret-sub"}, // no character: nothing it could hold
	}, errors.Join(f.err, f.rosterErr)
}

func (f *fakeGames) ListGames(_ context.Context, u letsroll.User) ([]letsroll.Game, error) {
	f.note(u, "list")
	return []letsroll.Game{{ID: 1, Name: "Camp", AmGM: true}, {ID: 2, Name: "Other"}}, f.err
}

// gamesRouter answers from f; its lets-roll client reaches nothing.
func gamesRouter(f *fakeGames, mem *memDynamo) http.Handler {
	return partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), Games: f}})
}

func TestListGames(t *testing.T) {
	f := &fakeGames{}
	r := gamesRouter(f, newMem())
	rec := do(t, r, http.MethodGet, "/api/party/games", "")
	want(t, rec, http.StatusOK, "games")
	if got := strings.TrimSpace(rec.Body.String()); got != `[{"id":"1","name":"Camp","am_gm":true},{"id":"2","name":"Other","am_gm":false}]` {
		t.Fatalf("games = %s", got)
	}
	if len(f.asked) != 1 || f.asked[0] != "7 list" {
		t.Fatalf("asked %v, want the caller's list", f.asked)
	}
	f.err = errors.New("down")
	want(t, do(t, r, http.MethodGet, "/api/party/games", ""), http.StatusBadGateway, "games while down")
	// PT's own parties don't depend on it.
	want(t, do(t, r, http.MethodGet, "/api/party/parties", ""), http.StatusOK, "own parties while down")
}

func TestListMembers(t *testing.T) {
	f := &fakeGames{}
	mem := newMem()
	r := gamesRouter(f, mem)
	rec := do(t, r, http.MethodGet, "/api/party/parties/1/members", "")
	want(t, rec, http.StatusOK, "members")
	if got := strings.TrimSpace(rec.Body.String()); got != `[{"id":"1","owner":"CHARACTER#1","name":"Ezren","player":"ann","mine":true},{"id":"2","owner":"CHARACTER#2","name":"Kyra","player":"bo","mine":false}]` {
		t.Fatalf("members = %s", got)
	}
	if strings.Contains(rec.Body.String(), "secret-sub") {
		t.Fatal("another player's sub was sent")
	}
	if len(f.asked) != 2 || f.asked[1] != "7 members 1" {
		t.Fatalf("asked %v", f.asked)
	}
	f.err = letsroll.ErrForbidden
	want(t, do(t, r, http.MethodGet, "/api/party/parties/1/members", ""), http.StatusForbidden, "not in the game")
	f.err = errors.New("down")
	want(t, do(t, r, http.MethodGet, "/api/party/parties/1/members", ""), http.StatusBadGateway, "down")
	// Removed, or down, between the two reads.
	f.err, f.rosterErr = nil, letsroll.ErrForbidden
	want(t, do(t, r, http.MethodGet, "/api/party/parties/1/members", ""), http.StatusForbidden, "removed since")
	f.rosterErr = errors.New("down")
	want(t, do(t, r, http.MethodGet, "/api/party/parties/1/members", ""), http.StatusBadGateway, "roster down")
	f.err = errors.New("down")

	if _, _, err := store.New(mem, "t").CreateParty(context.Background(), model.PartyMeta{ID: "S1", Name: "Crew", GMSub: "7"}, "C1"); err != nil {
		t.Fatal(err)
	}
	f.asked = nil
	want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/members", ""), http.StatusConflict, "a party with no game")
	want(t, do(t, r, http.MethodGet, "/api/party/parties/S1", ""), http.StatusOK, "it still opens while down")
	if len(f.asked) != 0 {
		t.Fatalf("a party with no game asked %v", f.asked)
	}

	// Once linked, the roster is the game's, not the party id's.
	f.err, f.rosterErr, f.gm = nil, nil, true
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S1/adopt", `{"game_id":"1","map":{}}`), http.StatusOK, "adopt")
	for _, id := range []string{"S1", "1"} {
		f.asked = nil
		want(t, do(t, r, http.MethodGet, "/api/party/parties/"+id+"/members", ""), http.StatusOK, "linked party by "+id)
		if len(f.asked) != 2 || f.asked[1] != "7 members 1" {
			t.Fatalf("by %s: asked %v, want game 1's roster", id, f.asked)
		}
	}
}

// With Games set, every check goes through it: trades' ownership, and adoption.
func TestGamesAnswersTradesAndAdoption(t *testing.T) {
	f := &fakeGames{}
	mem := newMem()
	r := gamesRouter(f, mem)
	trades := "/api/party/parties/1/trades"
	want(t, do(t, r, http.MethodPost, trades, `{"from":"CHARACTER#2","to":"CHARACTER#1","coins":{"gp":1}}`), http.StatusForbidden, "another's character")
	// Mine, so it gets past ownership to the empty purse.
	want(t, do(t, r, http.MethodPost, trades, `{"from":"CHARACTER#1","to":"CHARACTER#2","coins":{"gp":1}}`), http.StatusBadRequest, "my character")

	if _, _, err := store.New(mem, "t").CreateParty(context.Background(), model.PartyMeta{ID: "S1", Name: "Crew", GMSub: "7"}, "C1"); err != nil {
		t.Fatal(err)
	}
	want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/adoption?game_id=1", ""), http.StatusForbidden, "not that game's GM")
	f.gm = true
	want(t, do(t, r, http.MethodGet, "/api/party/parties/S1/adoption?game_id=1", ""), http.StatusOK, "its GM")
}
