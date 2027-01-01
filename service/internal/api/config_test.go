package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

func TestBuildConfig_RequiresEnv(t *testing.T) {
	// No AWS calls are reached: the required-env guards return first.
	t.Setenv("OIDC_ISSUER", "")
	t.Setenv("PARTY_TABLE", "")
	if _, err := BuildConfig(context.Background(), "test"); err == nil || !strings.Contains(err.Error(), "OIDC_ISSUER") {
		t.Fatalf("missing issuer: err=%v, want OIDC_ISSUER error", err)
	}

	t.Setenv("OIDC_ISSUER", "https://issuer.test")
	if _, err := BuildConfig(context.Background(), "test"); err == nil || !strings.Contains(err.Error(), "PARTY_TABLE") {
		t.Fatalf("missing table: err=%v, want PARTY_TABLE error", err)
	}
}

type fakeSecrets struct{ val *string }

func (f fakeSecrets) GetSecretValue(_ context.Context, in *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	if *in.SecretId != "auth-service/staging/clients/party-treasure-staging" {
		return nil, fmt.Errorf("unexpected secret %q", *in.SecretId)
	}
	if f.val == nil {
		return nil, errors.New("ResourceNotFoundException")
	}
	return &secretsmanager.GetSecretValueOutput{SecretString: f.val}, nil
}

// 32oq.5: PT's client credentials come from 521-auth's secret; anything but a
// complete {client_id, client_secret} is an error (create-game then sends no service token).
func TestClientCredentials(t *testing.T) {
	str := func(s string) *string { return &s }
	if id, secret, err := clientCredentials(context.Background(), fakeSecrets{str(`{"client_id":"party-treasure-staging","client_secret":"x"}`)}, "staging"); err != nil || id != "party-treasure-staging" || secret != "x" {
		t.Fatalf("valid secret: %q, %v", id, err)
	}
	for name, v := range map[string]*string{"missing": nil, "not json": str("x"), "no secret": str(`{"client_id":"c"}`)} {
		if _, _, err := clientCredentials(context.Background(), fakeSecrets{v}, "staging"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// onceBroken is a secret store whose first read fails.
type onceBroken struct {
	fakeSecrets
	reads *int
}

func (o onceBroken) GetSecretValue(ctx context.Context, in *secretsmanager.GetSecretValueInput, f ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	if *o.reads++; *o.reads == 1 {
		return nil, errors.New("throttled")
	}
	return o.fakeSecrets.GetSecretValue(ctx, in, f...)
}

// 6gju.15: only "true" switches to membership-service. It asks lets-roll's host with a
// mem:read token, and a failed secret read is a failure for that call only.
func TestGameSource(t *testing.T) {
	var scope string
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			scope = r.FormValue("scope")
			_, _ = w.Write([]byte(`{"access_token":"svc","expires_in":300}`))
			return
		}
		_, _ = w.Write([]byte(`{"token_endpoint":"` + issuer.URL + `/token"}`))
	}))
	defer issuer.Close()
	var asked []string
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+" "+r.Header.Get("X-Service-Token"))
		if strings.HasPrefix(r.URL.Path, "/api/membership/") {
			_, _ = w.Write([]byte(`{"id":"3","am_gm":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":3,"am_gm":true}`))
	}))
	defer host.Close()

	good, reads := `{"client_id":"party-treasure-staging","client_secret":"x"}`, 0
	u := letsroll.User{Bearer: "b", Subject: "7"}
	src := gameSource(onceBroken{fakeSecrets{&good}, &reads}, "true", letsroll.New(host.URL), host.URL, issuer.URL, "staging")
	if _, err := src.FetchGame(context.Background(), u, "3"); err == nil || errors.Is(err, letsroll.ErrForbidden) || len(asked) != 0 {
		t.Fatalf("unreadable secret: err = %v, asked %v; want a failure and no call", err, asked)
	}
	if g, err := src.FetchGame(context.Background(), u, "3"); err != nil || !g.AmGM {
		t.Fatalf("after the secret is readable: %+v, %v", g, err)
	}
	if scope != "mem:read" || len(asked) != 1 || asked[0] != "/api/membership/games/3 svc" {
		t.Fatalf("scope %q, asked %v", scope, asked)
	}
	for _, off := range []string{"false", "", "TRUE"} {
		asked = nil
		src := gameSource(fakeSecrets{&good}, off, letsroll.New(host.URL), host.URL, issuer.URL, "staging")
		if _, err := src.FetchGame(context.Background(), u, "3"); err != nil || len(asked) != 1 || asked[0] != "/api/v1/games/3 " {
			t.Errorf("MEMBERSHIP=%q: %v, asked %v, want lets-roll", off, err, asked)
		}
	}
}

// Invites go to the issuer, with PT's own token for that one scope.
func TestInviter(t *testing.T) {
	var got []string
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			got = append(got, r.FormValue("scope"))
			_, _ = w.Write([]byte(`{"access_token":"svc","expires_in":300}`))
		case "/apps/invited":
			got = append(got, r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"token_endpoint":"` + issuer.URL + `/token"}`))
		}
	}))
	defer issuer.Close()
	creds := `{"client_id":"party-treasure-staging","client_secret":"x"}`
	if err := inviter(fakeSecrets{&creds}, issuer.URL, "staging").Invite(context.Background(), "p", "gm"); err != nil || strings.Join(got, ",") != "apps:invite,Bearer svc" {
		t.Fatalf("%v, got %v", err, got)
	}
}
