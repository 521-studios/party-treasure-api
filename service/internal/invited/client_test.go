package invited

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeTokens struct {
	n   int
	err error
}

func (f *fakeTokens) Token(context.Context) (string, error) {
	return []string{"old", "new", "newer"}[f.n], f.err
}

// Drop forgets the token only if it's the one in use, as svctoken does.
func (f *fakeTokens) Drop(ctx context.Context, tok string) error {
	if now, _ := f.Token(ctx); now == tok {
		f.n++
	}
	return nil
}

func TestInvite(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		refused    string
		any        bool
		ok         bool
		calls      int
	}{
		{"let in", `{"ok":true}`, 200, "", false, true, 1},
		{"removed", `{"error":"removed"}`, 403, Removed, true, false, 1},
		{"off", `{"error":"invites_off"}`, 403, Off, true, false, 1},
		{"no inviter", `{"error":"inviter_has_no_access"}`, 403, NoInviter, false, false, 1},
		{"limit", `{"error":"limit"}`, 403, Limit, false, false, 1},
		{"no account", `{"error":"no_such_account"}`, 404, NoAccount, true, false, 1},
		// Failures, never a refusal:
		{"the gate's 403", `Forbidden`, 403, "", false, false, 1},
		{"another 403", `{"error":"nope"}`, 403, "", false, false, 1},
		{"a wrong address", `404 page not found`, 404, "", false, false, 1},
		{"a refusal's name on a 404", `{"error":"removed"}`, 404, "", false, false, 1},
		{"a 401 twice", `{"error":"invalid_token"}`, 401, "", false, false, 2},
		{"down", `{"error":"unavailable"}`, 503, "", false, false, 1},
		{"a redirect", ``, 307, "", false, false, 1},
		{"a 200 from something else", `<html>`, 200, "", false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				b, _ := io.ReadAll(r.Body)
				if r.Method != "POST" || r.URL.Path != "/apps/invited" || string(b) != `{"invited_by":"gm","sub":"p1"}` {
					t.Errorf("%s %s %s", r.Method, r.URL, b)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			err := New(srv.URL+"/", &fakeTokens{}).Invite(context.Background(), "p1", "gm")
			var no *Refused
			if (err == nil) != tc.ok || calls != tc.calls {
				t.Fatalf("err = %v, %d calls", err, calls)
			}
			if errors.As(err, &no) != (tc.refused != "") || (no != nil && (no.Reason != tc.refused || no.AnyInviter() != tc.any)) {
				t.Fatalf("err = %v, want refused %q", err, tc.refused)
			}
		})
	}
}

// A 401 is the token's fault: a new one is tried once.
func TestInviteNewTokenAfter401(t *testing.T) {
	var used []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used = append(used, r.Header.Get("Authorization"))
		if len(used) == 1 {
			w.WriteHeader(401)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	if err := New(srv.URL, &fakeTokens{}).Invite(context.Background(), "p1", "gm"); err != nil || strings.Join(used, ",") != "Bearer old,Bearer new" {
		t.Fatalf("%v, used %v", err, used)
	}
	srv.Close()
	for _, tok := range []*fakeTokens{{}, {err: errors.New("no secret")}} {
		var no *Refused
		if err := New(srv.URL, tok).Invite(context.Background(), "p1", "gm"); err == nil || errors.As(err, &no) {
			t.Errorf("unreachable: %v, want a failure", err)
		}
	}
}
