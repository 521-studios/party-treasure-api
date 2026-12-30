package membership

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
)

type tokens struct{ err error }

func (t tokens) Token(context.Context) (string, error) { return "svc", t.err }

var user = letsroll.User{Bearer: "user-token", Subject: "u 7"}

func serve(t *testing.T, status int, body string) (*Client, *http.Request) {
	t.Helper()
	got := new(http.Request)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*got = *r
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", tokens{}), got
}

const vaults = `{"id":"3","name":"Vaults","am_gm":true,"characters":[
	{"id":"11","name":"Ezren","owner_sub":"7","username":"ann","position":1},
	{"id":"12","name":"Kyra","owner_sub":"01JF","username":"bo","position":null}]}`

func TestFetchGameAndMembers(t *testing.T) {
	c, got := serve(t, 200, vaults)
	g, err := c.FetchGame(context.Background(), user, "3")
	if err != nil || g != (letsroll.Game{ID: 3, Name: "Vaults", AmGM: true}) {
		t.Fatalf("game = %+v, %v", g, err)
	}
	if got.URL.Path != "/api/membership/games/3" || got.URL.Query().Get("on_behalf_of") != "u 7" || got.Header.Get("X-Service-Token") != "svc" {
		t.Fatalf("asked %s %v", got.URL, got.Header)
	}
	if got.Header.Get("Authorization") != "" {
		t.Fatal("the user's token was sent")
	}
	ms, err := c.FetchMembers(context.Background(), user, "3")
	want := []letsroll.Member{
		{PrincipalID: "7", CharacterID: 11, CharacterName: "Ezren", Username: "ann"},
		{PrincipalID: "01JF", CharacterID: 12, CharacterName: "Kyra", Username: "bo"},
	}
	if err != nil || !reflect.DeepEqual(ms, want) {
		t.Fatalf("members = %+v, %v", ms, err)
	}
}

func TestListGames(t *testing.T) {
	c, got := serve(t, 200, `[{"id":"3","name":"Vaults","am_gm":true},{"id":"4","name":"Other","am_gm":false}]`)
	gs, err := c.ListGames(context.Background(), user)
	if err != nil || !reflect.DeepEqual(gs, []letsroll.Game{{ID: 3, Name: "Vaults", AmGM: true}, {ID: 4, Name: "Other"}}) {
		t.Fatalf("games = %+v, %v", gs, err)
	}
	if got.URL.Path != "/api/membership/games" || got.URL.Query().Get("on_behalf_of") != "u 7" {
		t.Fatalf("asked %s", got.URL)
	}
}

// Only game_not_found is "no access"; everything else is a failure the caller answers 502 for.
func TestRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		notInGame  bool
	}{
		{"not in the game", `{"error":"game_not_found"}`, 404, true},
		{"unknown path", `404 page not found`, 404, false},
		{"other json 404", `{"error":"no_route"}`, 404, false},
		{"bad service token", `{"error":"invalid_token"}`, 401, false},
		{"missing scope", `{"error":"insufficient_scope"}`, 403, false},
		{"origin gate", `forbidden`, 403, false},
		{"down", `<html>`, 503, false},
		{"not json", `<html>`, 200, false},
		{"another game", `{"id":"4","am_gm":true}`, 200, false},
	} {
		c, _ := serve(t, tc.status, tc.body)
		_, gErr := c.FetchGame(context.Background(), user, "3")
		_, mErr := c.FetchMembers(context.Background(), user, "3")
		for _, err := range []error{gErr, mErr} {
			if err == nil || errors.Is(err, letsroll.ErrForbidden) != tc.notInGame {
				t.Errorf("%s: err = %v, want no access %v", tc.name, err, tc.notInGame)
			}
		}
	}
}

// An id PT can't hold is a failure, never a character or game 0.
func TestNonNumericIDs(t *testing.T) {
	c, _ := serve(t, 200, `{"id":"3","characters":[{"id":"01JF","owner_sub":"7"}]}`)
	if ms, err := c.FetchMembers(context.Background(), user, "3"); err == nil {
		t.Errorf("members = %+v, want an error", ms)
	}
	c, _ = serve(t, 200, `[{"id":"01JF","name":"x"}]`)
	if gs, err := c.ListGames(context.Background(), user); err == nil {
		t.Errorf("games = %+v, want an error", gs)
	}
}

func TestNeverAsksWithoutAUserOrToken(t *testing.T) {
	c, got := serve(t, 200, `[]`)
	if _, err := c.ListGames(context.Background(), letsroll.User{Bearer: "t"}); err == nil {
		t.Fatal("no subject: want an error")
	}
	for _, src := range []Tokens{nil, tokens{err: errors.New("auth down")}} {
		c.tokens = src
		if _, err := c.ListGames(context.Background(), user); err == nil {
			t.Fatalf("tokens %v: want an error", src)
		}
	}
	if got.URL != nil {
		t.Fatalf("asked %s", got.URL)
	}
}

// Unreachable, cut off mid-answer, or redirected: a failure, never "not in the game",
// and the token never follows a redirect.
func TestBrokenAnswers(t *testing.T) {
	leaked := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		leaked = true
		_, _ = w.Write([]byte(vaults))
	}))
	defer elsewhere.Close()
	for name, answer := range map[string]http.HandlerFunc{
		"unreachable": nil,
		"cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"id":"3"`))
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, elsewhere.URL, http.StatusFound) },
	} {
		srv := httptest.NewServer(answer)
		if answer == nil {
			srv.Close()
		}
		_, err := New(srv.URL, tokens{}).FetchGame(context.Background(), user, "3")
		if err == nil || errors.Is(err, letsroll.ErrForbidden) {
			t.Errorf("%s: err = %v, want a failure", name, err)
		}
		srv.Close()
	}
	if leaked {
		t.Fatal("the service token followed a redirect")
	}
}
