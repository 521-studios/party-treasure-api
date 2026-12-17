package api

import (
	"context"
	"fmt"
	"os"

	"github.com/521studios/party-treasure-api/internal/auth"
	"github.com/521studios/party-treasure-api/internal/letsroll"
	"github.com/521studios/party-treasure-api/internal/store"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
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

	return Config{
		Auth:                  verifier,
		Env:                   env,
		Store:                 store.New(dynamodb.NewFromConfig(awsCfg), table),
		LetsRoll:              letsroll.New(lrURL),
		ServiceReleaseRoleARN: os.Getenv("RELEASE_SERVICE_ROLE_ARN"), // empty = service-release path disabled
	}, nil
}
