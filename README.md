# party-treasure-api

Backend for Party Treasure — a Go Lambda serving a party's held loot + coin
ledger for the 521 Studios cluster. Authenticates via auth-service, the 521 OIDC provider
(bearer JWTs verified against its JWKS) and asks membership-service who is in a
campaign (`MEMBERSHIP=true`; otherwise `lets-roll /api/v1`). Stores items + ledger in DynamoDB.

Sibling of `encounter-builder-api` (shared `ContentRef` shape, so released
treasure refs round-trip between the two). Part of the 521 cluster.

Start with the [lane document](https://github.com/521-studios/party-treasure-web/blob/main/docs/LANE.md) in
party-treasure-web: releases, decisions and traps for both repos.

## Layout
- `service/` — Go module (chi router; `cmd/lambda` + `cmd/local` entrypoints; `internal/`)
- `terraform/` — Lambda + Function URL + DynamoDB
- `.github/workflows/` — CI (gofmt + test) and deploy (staging auto / prod manual)

## Routes
The contract is [`openapi.yaml`](openapi.yaml) (OpenAPI 3.1), also served at
`GET /api/party/openapi.yaml`. A test fails if a route is missing from it.

## Local
    docker compose up        # Air hot-reload on :8092
    # or
    cd service && go run ./cmd/local
