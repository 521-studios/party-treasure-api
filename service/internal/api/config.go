package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/invited"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/membership"
	"github.com/521studios/party-treasure-api/internal/store"
	"github.com/521studios/party-treasure-api/internal/svctoken"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

// BuildConfig assembles the router Config from the environment: the OIDC
// verifier, the DynamoDB-backed store, and the lets-roll client.
// envDefault names ENV when it's unset. Shared by the lambda and local mains.
func BuildConfig(ctx context.Context, envDefault string) (Config, error) {
	issuer := os.Getenv("OIDC_ISSUER")
	if issuer == "" {
		return Config{}, fmt.Errorf("OIDC_ISSUER is required")
	}
	table := os.Getenv("PARTY_TABLE")
	if table == "" {
		return Config{}, fmt.Errorf("PARTY_TABLE is required")
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return Config{}, fmt.Errorf("aws config: %w", err)
	}

	partyCap, err := parsePartyCap(os.Getenv("PARTY_CAP"))
	if err != nil {
		return Config{}, err
	}

	env := os.Getenv("ENV")
	if env == "" {
		env = envDefault
	}

	verifier, err := auth.NewVerifier(ctx, auth.Config{
		Issuer:   issuer,
		Audience: os.Getenv("OIDC_AUDIENCE"),
		// auth-service mints user API tokens (PATs) for "<app>-<env>-api". (8l2c.6)
		APIAudience: "party-treasure-" + env + "-api",
	})
	if err != nil {
		return Config{}, fmt.Errorf("auth init: %w", err)
	}

	// lets-roll's API host. It's the issuer today, but not after the auth-service
	// cut-over (auth-service.md), so it's its own setting, defaulting to the issuer.
	lrURL := os.Getenv("LETS_ROLL_URL")
	if lrURL == "" {
		lrURL = issuer
	}

	secrets := secretsmanager.NewFromConfig(awsCfg)
	lr := letsroll.New(lrURL)
	// 32oq.5: once the issuer is the auth service, create-game also carries PT's
	// own service token (lr:create-game). Its secret is written by 521-auth's client
	// registration and only this API reads it. If it can't be read, create-game
	// sends the GM's token alone, which lets-roll also accepts.
	if strings.TrimRight(issuer, "/") != strings.TrimRight(lrURL, "/") {
		if id, secret, err := clientCredentials(ctx, secrets, env); err != nil {
			slog.Error("create-game service token off: no client credentials", "err", err)
		} else {
			lr.Service = svctoken.New(issuer, id, secret, "lr:create-game")
		}
	}

	return Config{
		Auth:                  verifier,
		Env:                   env,
		Store:                 store.New(dynamodb.NewFromConfig(awsCfg), table),
		LetsRoll:              lr,
		Games:                 gameSource(secrets, os.Getenv("MEMBERSHIP"), lr, lrURL, issuer, env),
		Invited:               inviter(secrets, issuer, env),
		ServiceReleaseRoleARN: os.Getenv("RELEASE_SERVICE_ROLE_ARN"), // empty = service-release path disabled
		PartyCap:              partyCap,
	}, nil
}

// gameSource picks who is asked about games (6gju.15): membership-service when
// setting is "true", else lets-roll. Both are on lets-roll's host. lets-roll doesn't name
// a game's GM, so with it POST /access can't let a game's players in (503). While its secret can't be read every game check is a 502, and
// parties with no game still work.
func gameSource(sm secretGetter, setting string, lr *letsroll.Client, lrURL, issuer, env string) GameSource {
	if setting != "true" {
		return lr
	}
	return membership.New(lrURL, svctoken.NewLazy(issuer, "mem:read", func(ctx context.Context) (string, string, error) {
		return clientCredentials(ctx, sm, env)
	}))
}

// inviter asks auth-service, which is the issuer, to let people in.
func inviter(sm secretGetter, issuer, env string) *invited.Client {
	return invited.New(issuer, svctoken.NewLazy(issuer, "apps:invite", func(ctx context.Context) (string, string, error) {
		return clientCredentials(ctx, sm, env)
	}))
}

type secretGetter interface {
	GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// clientCredentials reads PT's client credentials (JSON {client_id, client_secret} at
// auth-service/<env>/clients/party-treasure-<env>, owned by 521-auth).
func clientCredentials(ctx context.Context, sm secretGetter, env string) (id, secret string, err error) {
	name := "auth-service/" + env + "/clients/party-treasure-" + env
	out, err := sm.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &name})
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", name, err)
	}
	var c struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if out.SecretString == nil || json.Unmarshal([]byte(*out.SecretString), &c) != nil || c.ClientID == "" || c.ClientSecret == "" {
		return "", "", fmt.Errorf("%s is not {client_id, client_secret}", name)
	}
	return c.ClientID, c.ClientSecret, nil
}

// parsePartyCap reads PARTY_CAP: unset is 0 (DefaultPartyCap), else a positive integer.
func parsePartyCap(v string) (int, error) {
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("PARTY_CAP must be a positive integer, got %q", v)
	}
	return n, nil
}
