package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/membership"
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
func TestClientTokens(t *testing.T) {
	str := func(s string) *string { return &s }
	if _, err := clientTokens(context.Background(), fakeSecrets{str(`{"client_id":"party-treasure-staging","client_secret":"x"}`)}, "https://auth.test", "staging", "mem:read"); err != nil {
		t.Fatalf("valid secret: %v", err)
	}
	for name, v := range map[string]*string{"missing": nil, "not json": str("x"), "no secret": str(`{"client_id":"c"}`)} {
		if _, err := clientTokens(context.Background(), fakeSecrets{v}, "https://auth.test", "staging", "mem:read"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// 6gju.15: only "true" switches to membership-service, and an unreadable secret then
// fails the game checks rather than PT's start or a quiet return to lets-roll.
func TestGameSource(t *testing.T) {
	good := `{"client_id":"party-treasure-staging","client_secret":"x"}`
	const nowhere = "http://127.0.0.1:1"
	for _, tc := range []struct {
		setting    string
		secret     *string
		membership bool
	}{{"true", &good, true}, {"true", nil, true}, {"false", &good, false}, {"", &good, false}} {
		src := gameSource(context.Background(), fakeSecrets{tc.secret}, tc.setting, letsroll.New(nowhere), nowhere, nowhere, "staging")
		if _, ok := src.(*membership.Client); ok != tc.membership {
			t.Errorf("MEMBERSHIP=%q: source = %T", tc.setting, src)
		}
		if _, err := src.FetchGame(context.Background(), letsroll.User{Subject: "7"}, "3"); err == nil || errors.Is(err, letsroll.ErrForbidden) {
			t.Errorf("MEMBERSHIP=%q, secret %v: err = %v, want a failure", tc.setting, tc.secret != nil, err)
		}
	}
}
