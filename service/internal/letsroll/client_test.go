package letsroll

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchGame_ForwardsBearerAndParsesGM(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		// lets-roll's /api/v1/games/:id serializes `id` as a NUMBER, not a string
		// (Rails integer PK). The Game struct must decode it as such.
		_, _ = w.Write([]byte(`{"id":3,"name":"Rise of the Runelords","gm_user_id":1,"am_gm":true}`))
	}))
	defer srv.Close()

	g, err := New(srv.URL).FetchGame(context.Background(), "tok-abc", "3")
	if err != nil {
		t.Fatalf("FetchGame: %v", err)
	}
	if gotAuth != "Bearer tok-abc" {
		t.Fatalf("Authorization = %q, want bearer forwarded", gotAuth)
	}
	if gotPath != "/api/v1/games/3" {
		t.Fatalf("path = %q", gotPath)
	}
	if g.ID != 3 {
		t.Fatalf("ID = %d, want 3 (numeric id decoded)", g.ID)
	}
	if !g.AmGM {
		t.Fatalf("AmGM = false, want true")
	}
}

func TestFetchGame_ForbiddenAndNotFoundCollapse(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		if _, err := New(srv.URL).FetchGame(context.Background(), "t", "g1"); err != ErrForbidden {
			t.Fatalf("status %d: err = %v, want ErrForbidden", code, err)
		}
		srv.Close()
	}
}

func TestFetchGame_UnexpectedStatusErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, err := New(srv.URL).FetchGame(context.Background(), "t", "g1"); err == nil || err == ErrForbidden {
		t.Fatalf("err = %v, want a non-forbidden error", err)
	}
}

func TestFetchMembers_ForwardsBearerAndParsesRoster(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		// lets-roll's shape: integer ids; user_id null for an unowned character.
		_, _ = w.Write([]byte(`[{"user_id":7,"username":"ann","principal_id":"7","character_id":1,"character_name":"Ezren"},` +
			`{"user_id":null,"username":null,"character_id":2,"character_name":"NPC"}]`))
	}))
	defer srv.Close()

	m, err := New(srv.URL).FetchMembers(context.Background(), "tok", "3")
	if err != nil {
		t.Fatalf("FetchMembers: %v", err)
	}
	if gotAuth != "Bearer tok" || gotPath != "/api/v1/games/3/members" {
		t.Fatalf("auth=%q path=%q", gotAuth, gotPath)
	}
	if len(m) != 2 || m[0] != (Member{UserID: 7, PrincipalID: "7", CharacterID: 1, CharacterName: "Ezren", Username: "ann"}) || m[1] != (Member{UserID: 0, CharacterID: 2, CharacterName: "NPC"}) {
		t.Fatalf("members = %+v", m)
	}
}

func TestMemberIs(t *testing.T) {
	migrated := Member{UserID: 7, PrincipalID: "7", CharacterID: 1}
	signup := Member{UserID: 9, PrincipalID: "01JF0000000000000000000000", CharacterID: 2}
	legacy := Member{UserID: 7, CharacterID: 3} // lets-roll before principal_id
	unowned := Member{CharacterID: 4}
	for _, c := range []struct {
		m    Member
		sub  string
		want bool
	}{
		{migrated, "7", true},
		{signup, "01JF0000000000000000000000", true}, // auth-service sign-up
		{signup, "9", true},                          // same user via a Doorkeeper token (prod)
		{signup, "7", false},
		{signup, "01JF0000000000000000000001", false}, // exact principal match only
		{legacy, "7", true},
		{migrated, "", false},
		{unowned, "", false},
		{unowned, "0", false}, // a null user_id never matches
	} {
		if got := c.m.Is(c.sub); got != c.want {
			t.Errorf("%+v.Is(%q) = %v, want %v", c.m, c.sub, got, c.want)
		}
	}
}

func TestGet_CapsTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("["))
		for i := 0; i < maxBody/10+1; i++ {
			_, _ = w.Write([]byte(`{"a":1234},`))
		}
		_, _ = w.Write([]byte(`{}]`))
	}))
	defer srv.Close()
	if _, err := New(srv.URL).FetchMembers(context.Background(), "t", "3"); err == nil {
		t.Fatal("an over-cap roster decoded; want an error")
	}
}

type fakeService struct{}

func (fakeService) Token(context.Context) (string, error) { return "svc", nil }

func TestCreateGame_ServiceTokenSendsBothProofs(t *testing.T) {
	var authz, svc, access string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authz, svc, access = r.Header.Get("Authorization"), r.Header.Get("X-Service-Token"), r.Header.Get("X-Access-Token")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"game":{"id":3},"characters":[{"id":9,"source_character_id":null},{"id":10,"source_character_id":"ez"}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	c.Service = fakeService{}
	got, err := c.CreateGame(context.Background(), "user", NewGame{Name: "Crew"})
	if err != nil || got.Game.ID != 3 || len(got.Characters) != 2 || got.Characters[1].SourceCharacterID != "ez" || got.Characters[0].SourceCharacterID != "" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if authz != "" || svc != "svc" || access != "user" {
		t.Fatalf("headers: authz %q svc %q access %q", authz, svc, access)
	}
}

func TestCreateGame_422CarriesLetsRollsReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"at most 100 characters"}`))
	}))
	defer srv.Close()
	_, err := New(srv.URL).CreateGame(context.Background(), "user", NewGame{Name: "Crew"})
	var inv *InvalidError
	if !errors.As(err, &inv) || inv.Message != "at most 100 characters" {
		t.Fatalf("err = %v", err)
	}
}

type failingService struct{}

func (failingService) Token(context.Context) (string, error) { return "", errors.New("invalid_client") }

func TestCreateGame_Failures(t *testing.T) {
	var calls int
	code, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := New(srv.URL)
	c.Service = failingService{}
	if _, err := c.CreateGame(context.Background(), "user", NewGame{Name: "Crew"}); err == nil || calls != 0 {
		t.Fatalf("no service token: err %v, calls %d", err, calls)
	}
	c.Service = nil
	var inv *InvalidError
	for _, tc := range []struct {
		code int
		body string
		ok   func(error) bool
	}{
		{http.StatusForbidden, ``, func(err error) bool { return errors.Is(err, ErrForbidden) }},
		{http.StatusInternalServerError, ``, func(err error) bool { return err != nil && !errors.Is(err, ErrForbidden) && !errors.As(err, &inv) }},
		{http.StatusCreated, `{"game":{},"characters":[]}`, func(err error) bool { return err != nil }},
		{http.StatusUnprocessableEntity, `not json`, func(err error) bool { return errors.As(err, &inv) && inv.Message == "the request was invalid" }},
	} {
		code, body = tc.code, tc.body
		if _, err := c.CreateGame(context.Background(), "user", NewGame{Name: "Crew"}); !tc.ok(err) {
			t.Errorf("status %d body %q: err = %v", tc.code, tc.body, err)
		}
	}
}

// An NPC's character carries no owner_sub at all: lets-roll 422s a blank one.
func TestNewCharacter_NoOwnerOmitsTheKey(t *testing.T) {
	b, err := json.Marshal(NewCharacter{Name: "Hench", SourceCharacterID: "hn"})
	if err != nil || strings.Contains(string(b), "owner_sub") {
		t.Fatalf("body = %s, %v", b, err)
	}
}
