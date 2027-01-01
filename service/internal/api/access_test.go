package api

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/invited"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/model"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/go-chi/chi/v5"
	"github.com/lestrrat-go/jwx/v2/jwa"
	"github.com/lestrrat-go/jwx/v2/jwk"
	"github.com/lestrrat-go/jwx/v2/jwt"
)

// seenAs makes the caller's token say a for one test.
func seenAs(t *testing.T, a auth.Access) {
	t.Helper()
	old := testAccess
	testAccess = a
	t.Cleanup(func() { testAccess = old })
}

var (
	closedPage   = auth.Access{Apps: []string{"lets-roll", "party-treasure/trades"}, OwnPage: true}
	closedScript = auth.Access{Apps: []string{"lets-roll"}} // also someone acting as them
)

// fakeInviter is auth-service: it answers by inviter, nil if unlisted.
type fakeInviter struct {
	by      map[string]error
	calls   []string
	endless bool // called with no time limit
}

func (f *fakeInviter) Invite(ctx context.Context, sub, by string) error {
	if _, ok := ctx.Deadline(); !ok {
		f.endless = true
	}
	f.calls = append(f.calls, sub+" by "+by)
	return f.by[by]
}

// manyGames is membership-service with these games; fetchErr answers one game's read.
type manyGames struct {
	fakeGames
	games    []letsroll.Game // as FetchGame answers them
	listErr  error
	fetchErr map[string]error
	fetched  []string
}

func (m *manyGames) ListGames(context.Context, letsroll.User) ([]letsroll.Game, error) {
	out := append([]letsroll.Game(nil), m.games...)
	for i := range out {
		out[i].GMSub = "" // the list doesn't say
	}
	return out, m.listErr
}

func (m *manyGames) FetchGame(_ context.Context, _ letsroll.User, id string) (letsroll.Game, error) {
	m.fetched = append(m.fetched, id)
	for _, g := range m.games {
		if id == itoa(g.ID) {
			return g, m.fetchErr[id]
		}
	}
	return letsroll.Game{}, letsroll.ErrForbidden
}

func itoa(n int) string { return string(rune('0' + n)) }

// Every route a user reaches is closed to someone without the app, but the ways in.
func TestClosed_EveryRouteButTheWaysIn(t *testing.T) {
	h := &handler{cfg: Config{Env: "test", Store: store.New(newMem(), "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), Games: &manyGames{}, Invited: &fakeInviter{}}}
	r := partyRoutes(h)
	open := map[string]bool{
		"POST /api/party/access": true, "POST /api/party/invites/lookup": true, "POST /api/party/invites/claim": true,
		"GET /api/party/parties/{gameID}/gm": true, // another service's call, refused by its own check
	}
	seen := 0
	check := func(wantClosed func(op string) bool) {
		_ = chi.Walk(r.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			op := method + " " + strings.TrimSuffix(route, "/")
			path := strings.NewReplacer("{gameID}", "41", "{itemID}", "i", "{tradeID}", "t", "{charID}", "c").Replace(strings.TrimSuffix(route, "/"))
			rec := do(t, r, method, path, `{}`)
			closed := rec.Code == http.StatusForbidden && strings.TrimSpace(rec.Body.String()) == `{"app":"party-treasure","error":"not_open"}`
			if closed != wantClosed(op) {
				t.Errorf("%s = %d %s", op, rec.Code, rec.Body)
			}
			seen++
			return nil
		})
	}
	for _, a := range []auth.Access{closedPage, closedScript, {}} {
		seenAs(t, a)
		check(func(op string) bool { return !open[op] })
	}
	seenAs(t, auth.Access{Apps: []string{"party-treasure"}})
	check(func(string) bool { return false })
	if seen < 80 {
		t.Fatalf("walked %d routes", seen)
	}
}

// Encounter Builder's release goes on for a GM the app is closed to.
func TestClosed_ServiceReleaseGoesOn(t *testing.T) {
	seenAs(t, auth.Access{})
	h, _ := newHandler(t, false, 0)
	h.cfg.ServiceReleaseRoleARN = cfgRole
	rec := doWithIAM(t, partyRoutes(h), http.MethodPost, relPath, okCaller, `{"client_ulid":"S1","coins":{"gp":10},"items":[]}`)
	want(t, rec, http.StatusCreated, "service release")
}

func TestClaimInvite_LetsInFirst(t *testing.T) {
	mem := newMem()
	inv := &fakeInviter{by: map[string]error{}}
	h := &handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), Invited: inv}}
	r := partyRoutes(h)
	id, tok := stubWithInvite(t, r)
	claim := func(rest string) *httptest.ResponseRecorder {
		return do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+tok+`",`+rest+`}`)
	}
	owner := func() string {
		c, _, err := h.cfg.Store.Claimable(context.Background(), id, "P", "p1")
		if err != nil {
			t.Fatal(err)
		}
		return c.OwnerSub
	}
	asUser(t, "p1", nil, func(t *testing.T) {
		seenAs(t, closedScript)
		want(t, do(t, r, http.MethodPost, "/api/party/invites/lookup", `{"token":"`+tok+`"}`), http.StatusOK, "anyone may look")
		rec := claim(`"character_id":"P"`)
		want(t, rec, http.StatusForbidden, "a script, or someone acting as them")
		if !strings.Contains(rec.Body.String(), `"not_open"`) || len(inv.calls) != 0 {
			t.Fatalf("%s, calls %v", rec.Body, inv.calls)
		}

		seenAs(t, closedPage)
		want(t, claim(`"character_id":"nope"`), http.StatusNotFound, "no such character")
		want(t, do(t, r, http.MethodPost, "/api/party/invites/claim", `{"token":"`+strings.Repeat("x", 43)+`","character_id":"P"}`), http.StatusNotFound, "a bad link")
		if len(inv.calls) != 0 {
			t.Fatalf("an invite was spent: %v", inv.calls)
		}
		inv.by["gm-sub"] = errors.New("down")
		rec = claim(`"character_id":"P"`)
		want(t, rec, http.StatusServiceUnavailable, "the call failed")
		if !strings.Contains(rec.Body.String(), `"invite_failed"`) {
			t.Fatal(rec.Body)
		}
		inv.by["gm-sub"] = &invited.Refused{Reason: invited.Removed}
		rec = claim(`"name":"Quill","client_ulid":"Q"`)
		want(t, rec, http.StatusForbidden, "refused")
		if strings.TrimSpace(rec.Body.String()) != `{"error":"invite_refused"}` { // never why
			t.Fatal(rec.Body)
		}
		if got := owner(); got != "" {
			t.Fatalf("P was claimed by %q without the app", got)
		}
		inv.by, inv.calls = nil, nil
		want(t, claim(`"character_id":"P"`), http.StatusOK, "let in")
		if len(inv.calls) != 1 || inv.calls[0] != "p1 by gm-sub" || owner() != "p1" {
			t.Fatalf("calls %v, owner %q", inv.calls, owner())
		}
	})
	asUser(t, "p2", nil, func(t *testing.T) {
		inv.calls = nil
		want(t, claim(`"character_id":"P"`), http.StatusConflict, "someone else's")
		if len(inv.calls) != 0 {
			t.Fatalf("an invite was spent on a taken character: %v", inv.calls)
		}
		want(t, claim(`"name":"Quill","client_ulid":"Q"`), http.StatusCreated, "make own")
		if len(inv.calls) != 1 || inv.endless {
			t.Fatalf("calls %v, endless %v", inv.calls, inv.endless)
		}
		// With the app, nobody asks, and a script may join as today.
		inv.calls = nil
		seenAs(t, auth.Access{Apps: []string{appName}})
		want(t, claim(`"name":"Rook","client_ulid":"R"`), http.StatusCreated, "has the app")
		if len(inv.calls) != 0 {
			t.Fatalf("calls %v", inv.calls)
		}
	})
}

func TestPostAccess(t *testing.T) {
	refuse := func(why string) error { return &invited.Refused{Reason: why} }
	down := errors.New("down")
	// 1: mine. 2: unused. 3: a party linked to it. 4, 5: rows of its own. 4 and 6 share a GM.
	games := []letsroll.Game{{ID: 1, AmGM: true, GMSub: "7"}, {ID: 2, GMSub: "g2"}, {ID: 3, GMSub: "g3"}, {ID: 4, GMSub: "g4"}, {ID: 5, GMSub: "g5"}, {ID: 6, GMSub: "g4"}}
	for _, tc := range []struct {
		name  string
		as    auth.Access
		games []letsroll.Game
		by    map[string]error
		list  error
		fetch map[string]error
		code  int
		want  string
		calls string
	}{
		{"has the app", auth.Access{Apps: []string{appName}}, games, nil, nil, nil, 200, "yes", ""},
		{"a script, or acting", closedScript, games, nil, nil, nil, 200, "no", ""},
		{"no games", closedPage, nil, nil, nil, nil, 200, "no", ""},
		{"only mine, and an unused one", closedPage, games[:2], nil, nil, nil, 200, "no", ""},
		{"a linked party", closedPage, games[:3], nil, nil, nil, 200, "yes", "7 by g3"},
		{"a game's own rows", closedPage, games[3:], nil, nil, nil, 200, "yes", "7 by g4"},
		{"the next GM after a limit", closedPage, games, map[string]error{"g3": refuse(invited.Limit), "g4": refuse(invited.NoInviter)}, nil, nil, 200, "yes", "7 by g3,7 by g4,7 by g5"},
		{"each GM once", closedPage, games[3:], map[string]error{"g4": refuse(invited.Limit), "g5": refuse(invited.Limit)}, nil, nil, 200, "refused", "7 by g4,7 by g5"},
		{"removed: stop", closedPage, games, map[string]error{"g3": refuse(invited.Removed)}, nil, nil, 200, "refused", "7 by g3"},
		{"invites off: stop", closedPage, games, map[string]error{"g3": refuse(invited.Off)}, nil, nil, 200, "refused", "7 by g3"},
		{"the call fails", closedPage, games, map[string]error{"g3": down}, nil, nil, 503, "invite_failed", "7 by g3"},
		{"the list fails", closedPage, games, nil, down, nil, 503, "could_not_check", ""},
		{"a game fails", closedPage, games, nil, nil, map[string]error{"3": down}, 503, "could_not_check", ""},
		{"left since the list", closedPage, games[:3], nil, nil, map[string]error{"3": letsroll.ErrForbidden}, 200, "no", ""},
		{"no GM named", closedPage, []letsroll.Game{{ID: 3}}, nil, nil, nil, 503, "could_not_check", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mem := newMem()
			st := store.New(mem, "t")
			link(t, st, mem, "3")
			for _, id := range []string{"1", "4", "5", "6"} {
				if _, err := st.UpdateParty(context.Background(), id, func(p model.Party) (model.Party, error) { return p, nil }); err != nil {
					t.Fatal(err)
				}
			}
			inv, g := &fakeInviter{by: tc.by}, &manyGames{games: tc.games, listErr: tc.list, fetchErr: tc.fetch}
			r := partyRoutes(&handler{cfg: Config{Env: "test", Store: st, LetsRoll: letsroll.New("http://127.0.0.1:1"), Games: g, Invited: inv}})
			seenAs(t, tc.as)
			rec := do(t, r, http.MethodPost, "/api/party/access", "")
			want(t, rec, tc.code, "access")
			key := "access"
			if tc.code != 200 {
				key = "error"
			}
			if got := strings.TrimSpace(rec.Body.String()); got != `{"`+key+`":"`+tc.want+`"}` {
				t.Errorf("answer %s, want %s", got, tc.want)
			}
			if got := strings.Join(inv.calls, ","); got != tc.calls || inv.endless {
				t.Errorf("calls %q, want %q; endless %v", got, tc.calls, inv.endless)
			}
			for _, id := range g.fetched {
				if id == "1" || id == "2" {
					t.Errorf("game %s was read", id)
				}
			}
		})
	}
}

// link makes a party and links it to a game, as adoption does.
func link(t *testing.T, st *store.Store, mem *memDynamo, game string) {
	t.Helper()
	if _, _, err := st.CreateParty(context.Background(), model.PartyMeta{ID: "S" + game, Name: "Crew", GMSub: "7"}, "C"+game); err != nil {
		t.Fatal(err)
	}
	r := gamesRouter(&fakeGames{gm: true}, mem)
	want(t, do(t, r, http.MethodPost, "/api/party/parties/S"+game+"/adopt", `{"game_id":"`+game+`","map":{}}`), http.StatusOK, "adopt")
}

func TestPostAccess_StoreDown(t *testing.T) {
	seenAs(t, closedPage)
	inv := &fakeInviter{}
	r := partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(errDynamo{}, "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), Games: &manyGames{games: []letsroll.Game{{ID: 3, GMSub: "g3"}}}, Invited: inv}})
	rec := do(t, r, http.MethodPost, "/api/party/access", "")
	want(t, rec, http.StatusServiceUnavailable, "store down")
	if !strings.Contains(rec.Body.String(), "could_not_check") || len(inv.calls) != 0 {
		t.Fatalf("%s %v", rec.Body, inv.calls)
	}
}

// Who GMs a game never reaches a page, whichever route carries the game.
func TestGMSubStaysHere(t *testing.T) {
	mem := newMem()
	g := &manyGames{games: []letsroll.Game{{ID: 1, Name: "Camp", AmGM: true, GMSub: "secret-gm"}}}
	r := partyRoutes(&handler{cfg: Config{Env: "test", Store: store.New(mem, "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), Games: g}})
	if _, _, err := store.New(mem, "t").CreateParty(context.Background(), model.PartyMeta{ID: "S1", Name: "Crew", GMSub: "7"}, "C1"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/party/games", "/api/party/parties/1", "/api/party/parties/S1/adoption?game_id=1"} {
		rec := do(t, r, http.MethodGet, path, "")
		want(t, rec, http.StatusOK, path)
		if strings.Contains(rec.Body.String(), "secret-gm") || strings.Contains(strings.ToLower(rec.Body.String()), "gmsub") {
			t.Errorf("%s sent %s", path, rec.Body)
		}
	}
}

func TestGameInUse(t *testing.T) {
	mem := newMem()
	st := store.New(mem, "t")
	link(t, st, mem, "3")
	if _, err := st.UpdateParty(context.Background(), "4", func(p model.Party) (model.Party, error) { return p, nil }); err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Get("/{gameID}", (&handler{cfg: Config{Store: st}}).gameInUse)
	r.Get("/down/{gameID}", (&handler{cfg: Config{Store: store.New(errDynamo{}, "t")}}).gameInUse)
	for path, w := range map[string]struct {
		code int
		body string
	}{
		"/3": {200, `{"in_use":true}`}, "/4": {200, `{"in_use":true}`}, "/5": {200, `{"in_use":false}`},
		"/S3": {400, ""}, "/03": {400, ""}, "/down/3": {500, ""},
	} {
		rec := do(t, r, http.MethodGet, path, "")
		if rec.Code != w.code || (w.body != "" && strings.TrimSpace(rec.Body.String()) != w.body) {
			t.Errorf("%s = %d %s, want %d %s", path, rec.Code, rec.Body, w.code, w.body)
		}
	}
}

// The real router puts the service-token check in front of in-use, for this env's
// audience, and takes no user's token there.
func TestInUse_RealRouterNeedsAServiceToken(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key, err := jwk.FromRaw(priv)
	if err != nil {
		t.Fatal(err)
	}
	_ = key.Set(jwk.KeyIDKey, "k")
	_ = key.Set(jwk.AlgorithmKey, jwa.RS256)
	pub, err := key.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	set := jwk.NewSet()
	_ = set.AddKey(pub)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(set) }))
	defer srv.Close()
	v, err := auth.NewVerifier(context.Background(), auth.Config{Issuer: "https://issuer.test", Audience: "web", JWKSURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	r := NewRouter(Config{Auth: v, Env: "test", Store: store.New(newMem(), "t"), LetsRoll: letsroll.New("http://127.0.0.1:1"), Invited: &fakeInviter{}})
	for _, c := range []struct {
		aud, header string
		want        int
	}{
		{"party-treasure-test-svc", "X-Service-Token", 200},
		{"party-treasure-staging-svc", "X-Service-Token", 401},
		{"web", "X-Access-Token", 401},
	} {
		tok, err := jwt.NewBuilder().Issuer("https://issuer.test").Subject("lets-roll-test").Audience([]string{c.aud}).
			Claim("scope", "pt:game-use").Claim("apps", []string{appName}).Expiration(time.Now().Add(time.Minute)).Build()
		if err != nil {
			t.Fatal(err)
		}
		signed, err := jwt.Sign(tok, jwt.WithKey(jwa.RS256, key))
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/party/games/5/in-use", nil)
		req.Header.Set(c.header, string(signed))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("aud %s in %s = %d %s, want %d", c.aud, c.header, rec.Code, rec.Body, c.want)
		}
	}
	// The ways in are open to people without the app, not to people who aren't signed in.
	for _, path := range []string{"access", "invites/lookup", "invites/claim"} {
		rec := do(t, r, http.MethodPost, "/api/party/"+path, `{}`)
		want(t, rec, http.StatusUnauthorized, path)
		if !strings.Contains(rec.Body.String(), "missing bearer token") { // the middleware's words, not the handler's
			t.Errorf("%s isn't behind the bearer check: %s", path, rec.Body)
		}
	}
}
