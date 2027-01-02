# party-treasure-api

Go Lambda backend for Party Treasure, part of the 521 cluster. Serves
`/api/party/*`; authenticates via auth-service (OIDC) and stores a party's
held items + coin ledger in DynamoDB. Sibling of `encounter-builder-api`.

New here? party-treasure-web `docs/LANE.md` covers both repos: releases and the way back, decisions, traps.

## Layout
```
party-treasure-api/
├── service/                  # Go module (root at service/)
│   ├── cmd/lambda/           # Lambda entrypoint (chi via API-GW-v2 proxy; PURGE_JOB=1: the purge)
│   ├── cmd/local/            # local net/http server (:8092)
│   ├── cmd/backfill/         # one-off: entry_id beside stored game_ids (quck.6.2); dry run unless -write
│   ├── cmd/forget/           # one person's data: lists it; -delete erases it (oh8o9.3.5)
│   └── internal/
│       ├── api/              # NewRouter + handlers (routes under /api/party)
│       ├── auth/             # OIDC bearer-token verification (JWKS), and other services' tokens
│       ├── invited/          # tells auth-service someone accepted an invite (closed app)
│       ├── letsroll/         # lets-roll /api/v1: create a game; game checks when MEMBERSHIP is off
│       ├── membership/       # membership-service: who GMs a game, who plays in it, my games
│       ├── model/            # ContentRef, Party, Item, LedgerEntry, MaskItemFor
│       ├── store/            # DynamoDB single-table store
│       └── ulid/             # tiny ULID generator (no new dep)
├── terraform/                # Lambda + Function URL + DynamoDB
└── .github/workflows/        # ci.yml (gofmt+vet+test), deploy.yml (guarded CD)
```

## Auth
Same seam as encounter-builder-api: every non-health route requires a valid
auth-service OIDC bearer. `internal/auth` verifies RS256 + `iss` + `exp` + (optional)
`aud` offline against the cached JWKS; the verified `sub` is on the request
context. Campaign authZ asks who is in the game (`handler.games()`, one `GameSource`):
membership-service on behalf of the verified `sub`, with PT's `mem:read` service token, when
`MEMBERSHIP=true` (6gju.15); else `lets-roll /api/v1` with the caller's own bearer. From
membership-service only the 404 `game_not_found` means "not a member"; any other failure is a
502. `requireGM` for writes, `requireMember` for reads (it records GM-status on the
context so reads can mask content for players). An ID token (it has `azp`) is refused as a bearer.
Trades add per-character authZ: a player acts only for characters the game's roster lists
for their `sub` (`principal_id`/`owner_sub`, never lets-roll's user id; the GM for anyone). `controls` in
`internal/api/trades.go` is the one place that knows where membership comes from.

`GET /api/party/parties/{id}/gm?sub=` is server-to-server (SigV4 from EB's release role only,
not in openapi): EB links a run to a party only for its GM, then releases into it as a trusted
service, so this check is what keeps loot out of other GMs' parties. A stub answers `{am_gm}`, a
linked party `{lets_roll_game_id}` (ask lets-roll), and an id PT holds nothing for is a 404.

User API tokens (PATs from auth-service, 8l2c): `aud` `party-treasure-<ENV>-api` is
accepted beside `OIDC_AUDIENCE`, and only those tokens are scope-checked: `pt.read` for
GET/HEAD, `pt.write` for the rest (403 otherwise). With `MEMBERSHIP` off their
forwarded checks need lets-roll to accept that audience too (8l2c.4), which it does except for the
games list: `GET /api/party/games` is then a 502 for a PAT.

Closed to strangers (04mpl.8, `internal/api/access.go`; 521-architect admin-app.md §3): a user's token lists the apps they
can see (`apps` claim). Without `party-treasure`, every bearer route is a 403 `not_open` (`requireOpen`; a new route goes in
that group) except `invites/*` and `POST /access`. Encounter Builder's SigV4 calls aren't checked. Two ways in, each one call
to auth-service (`/apps/invited`, PT's service token, scope `apps:invite`): claiming through an invite link (the call comes
before the claim, naming the party's `gm_sub`), and `POST /access`, which the page asks before its closed page: a player in an
unarchived Let's Roll game that uses PT (`store.GameInUse`) is let in, naming the GM membership-service answers
(`letsroll.Game.GMSub`, never sent to a page). Only the page's own token makes the call, not a PAT or an `act` token.
auth-service must put out the claim before this deploys; going back, this API goes first.
`GET /games/{id}/in-use` answers Let's Roll's server (service token in `X-Service-Token`, scope `pt:game-use`, aud
`party-treasure-<ENV>-svc`).

`GET /api/party/games` (my games) and `/parties/{id}/members` (a game's roster) serve the web from
the same source; players' subs are never sent, only `mine`.

Env: `MEMBERSHIP` ("true" asks membership-service, on `LETS_ROLL_URL`'s host), `OIDC_ISSUER` (required), `OIDC_AUDIENCE` (required on Lambda, which refuses to start
without it; only cmd/local may run with any aud), `ENV`, `PARTY_TABLE`,
`LETS_ROLL_URL` (lets-roll's API host; defaults to `OIDC_ISSUER`, which stops
being lets-roll at the auth-service cut-over), `PARTY_CAP` (unlinked stubs one user
may run, default 50; past it a new create is a 429, a `client_ulid` retry still 200).

## API contract
`openapi.yaml` (root symlink → `service/internal/api/openapi.yaml`, embedded and served at
`/api/party/openapi.yaml`) is the public v1 contract (public-api.md). `TestOpenAPICoversEveryRoute`
fails if a served route is missing from it or it documents one that isn't served. v1 is
additive-only, so compat surface (e.g. trades' legacy `item_ids`) stays out. Lint:
`npx -y @redocly/cli@latest lint openapi.yaml`.

## Data model
Single DynamoDB table keyed `PARTY#<party_id>` / (`SETTINGS` | `ITEM#<ulid>` |
`LEDGER#<ulid>` | `TRADE#<ulid>` | `TRADEVER#<owner>` | `META` | `CHAR#<id>` | `INVITE`),
plus `GAME#<game_id>` / `GAME` → the party a lets-roll game was adopted into.
A deleted stub (5c66) has META `deleted_at` and a `PURGE` / `<deleted_at>#<id>` row; nothing
else changes, so `restore` clears both. `store.GetMeta` answers ErrNotFound for it, which hides
it from every read path, list and the cap count; only delete/restore/`?deleted=true`/purge use
`GetMetaIncludingDeleted`. Service releases skip resolveParty, so `isDeletedParty` guards them.
After `store.PurgeAfter` (30 days) it can't be restored, and the purge erases it: the same
binary run with `PURGE_JOB=1` as its own Lambda (`<name>-purge`, which EB can't invoke), daily
from an EventBridge Scheduler schedule in `terraform/`. `store.PurgeParty` deletes the pointers
(USER#, CREATE#, INVITE#) first, then the partition, META last, then the marker, so a run that
stops part-way is finished by the next; it never erases a party that isn't deleted and due. One
log line per party: id and row counts, no subs.
Deleting a person (`cmd/forget`, `store/forget.go`; 521-architect delete-my-data.md): their sub is only in META `gm_sub`,
`CHAR#` `owner_sub` and `USER#<sub>`; a new row that stores a sub must be added there. `gm_sub` goes stale when a
linked game changes hands, so linked parties are erased only by `-games`, the ids lets-roll deleted. Run it after lets-roll's.
Party ids are opaque (521-architect modules-and-parties.md): a legacy party's is its
lets-roll game id (no `META`; lets-roll answers membership and roster); a stub's is a
server-minted ULID (never client-chosen: it could equal a game id and take over that
party). A stub's `META` (name, gm_sub) and `CHAR#` roster (owner_sub, none = unclaimed; `npc` marks the GM's own, which
invites never offer) answer
membership and `controls` with no lets-roll call; `internal/api/releases.go:resolveParty`
is the one place that decides which. `USER#<sub>` / `PARTY#<id>` rows list a user's stubs (payload: the characters they
hold there; claim/unclaim rewrite it in the character's transaction, and the last
unclaim deletes it unless they're the GM);
`USER#<sub>` / `CREATE#<client_ulid>` makes party creation idempotent. A stub's one invite link is
`PARTY#<id>` / `INVITE` plus a `INVITE#<sha256>` pointer: only the hash is stored, and the
token travels in request bodies only (paths are logged) and is never logged. `TRADEVER#` is a per-owner
version only trade accepts condition on and bump, so racing trades from one owner
can't overdraw it (missing = 0). `ContentRef` is copied verbatim from encounter-builder-api so
released treasure refs are cross-service-compatible. `MaskItemFor(item, isGM)`
hides a masked+unidentified item's identity from non-GM viewers.

Trades (`items: [{id, qty}]`, or legacy `item_ids`) and sells (`qty`) can move
part of an item: the lot is split inside the same transaction (`model.SplitItem`),
the part gets a new id (a sale's part is the sale's `client_ulid`) and never
inherits for-sale. A partial accept/sell that loses a race is retried (bounded)
while the qty still fits; received lots never merge (the web stacks look-alikes).

Adoption (32oq.3, `internal/api/adopt.go`): a stub's GM who also GMs a lets-roll game links
the stub to it, one-way. One transaction writes the `GAME#` pointer (only if absent; 409
if the game's legacy partition holds data), sets META `lets_roll_game_id` + `relinking`,
marks mapped `CHAR#` rows `linked_to` (unmapped become NPCs; all conditioned unchanged) and
deletes the invite. Then, frozen, `finishRelink` appends a `relink` ledger entry for the
mapped owners' current balances (id = META `relink_id` + a hash of the move and ledger length, so racing
finishers conflict instead of moving coins twice) and moves each mapped item with a `relinked` event, then
clears `relinking`: `followAdoption` 409s every other write meanwhile, and re-POSTing
adopt finishes it. `followAdoption` also rewrites an adopted game id in
`{gameID}` to the party's id for every route (pointer first, then the legacy id). After
adoption lets-roll is the roster and authZ authority; `/characters` lists the local rows.

Create a game (32oq.5, `createGame` in `adopt.go`): `POST …/lets-roll-game` asks lets-roll's
`POST /api/v1/games` for a game with one character per stub character (`source_party_id` = the
party id, `source_character_id` = the character id; lets-roll replays the same game on retry),
then adopts into it, mapping by the echoed `source_character_id`, never by position. Players'
characters are held for them in lets-roll until they "Join game" (lets-roll ic6q). Once the
issuer isn't lets-roll, the call also carries PT's own service token (`internal/svctoken`, adapted
from EB's; scope `lr:create-game`; secret `auth-service/<env>/clients/party-treasure-<env>`, read
by this API only, never the SPA) in `X-Service-Token`, the GM's token in `X-Access-Token`.

Releases are idempotent by a client-supplied `client_ulid` — the release ledger
entry's id IS that ulid, so a replay is a direct key read that returns the prior
result instead of duplicating.

## Dev
```bash
docker compose up                        # Air hot-reload on :8092
cd service && GOFLAGS=-p=4 GOMAXPROCS=4 nice -n 19 ionice -c3 go test ./...   # unit tests
```

## Conventions
- `gofmt` clean (CI + pre-commit gate); `go vet` clean; tests via `go test`.
- On ares, every go build/vet/test (reviewers' too) runs throttled as above; check `uptime` and
  `/proc/pressure/memory` between rounds.
- All work via PR; staging deploys on merge.
- IaC CLI is `tofu` (OpenTofu, same as CI); `terraform` isn't installed on ares. Run `tofu fmt`/`validate`/`plan` in `terraform/`.
