# party-treasure-api

Backend for Party Treasure — a Go Lambda serving a party's held loot + coin
ledger for the 521 Studios cluster. Authenticates via lets-roll's OIDC provider
(bearer JWTs verified against its JWKS) and reads campaign/membership from
`lets-roll /api/v1`. Stores items + ledger in DynamoDB.

Sibling of `encounter-builder-api` (shared `ContentRef` shape, so released
treasure refs round-trip between the two). Part of the 521 cluster.

## Layout
- `service/` — Go module (chi router; `cmd/lambda` + `cmd/local` entrypoints; `internal/`)
- `terraform/` — Lambda + Function URL + DynamoDB
- `.github/workflows/` — CI (gofmt + test) and deploy (staging auto / prod manual)

## Routes (slice 1)
- `POST /api/party/parties/{gameID}/releases` — GM only; idempotent by `client_ulid`.
  Creates one held, pool-owned item per input + one `release` ledger entry (coins).
- `GET  /api/party/parties/{gameID}/treasure` — any campaign member. Non-GM viewers
  get masked-unidentified items with their identity hidden (ref blanked, name → mask label).

## Local
    docker compose up        # Air hot-reload on :8091
    # or
    cd service && go run ./cmd/local
