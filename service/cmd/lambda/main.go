// Command lambda is the AWS Lambda entrypoint. It wraps the shared chi router
// in the API-Gateway-v2 proxy adapter (matching the Function URL payload
// format) and starts the Lambda runtime.
package main

import (
	"context"
	"log"
	"os"
	"strings"
	"time"

	"github.com/521studios/party-treasure-api/internal/api"
	"github.com/aws/aws-lambda-go/lambda"
	chiproxy "github.com/awslabs/aws-lambda-go-api-proxy/chi"
)

func main() {
	if os.Getenv("PURGE_JOB") == "1" {
		purgeMain(lambda.Start)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// A deployed PT must pin the SPA audience: empty means "any aud", which only
	// cmd/local may run with (8l2c.6, as EB 8l2c.3). Refuse to start rather than serve open.
	if strings.TrimSpace(os.Getenv("OIDC_AUDIENCE")) == "" {
		log.Fatal("startup: OIDC_AUDIENCE is required")
	}

	cfg, err := api.BuildConfig(ctx, "production")
	if err != nil {
		log.Fatalf("startup: %v", err)
	}

	adapter := chiproxy.NewV2(api.NewRouter(cfg))
	lambda.Start(adapter.ProxyWithContextV2)
}
