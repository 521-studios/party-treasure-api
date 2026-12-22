# Party Treasure production release (M4: chng + cy73.25)

One release decision for Devon: party-treasure-api, party-treasure-web and the
infra-frontend edge go to production together, **already signed in through
auth-service**. Written 2026-12-18 by the party-treasure session. **Nothing here has
been run against production.** Every command that writes to production is Devon's, or
is run with his explicit go, in order.

## What production is today (read-only checks, 2026-12-18)

| Piece | State |
|---|---|
| PT-api Lambda `party-treasure-api-production` | last deployed 2026-10-01. Env: `OIDC_ISSUER=https://lets-roll.521studios.com`, `OIDC_AUDIENCE=party-treasure-web`, no `LETS_ROLL_URL`, no `RELEASE_SERVICE_ROLE_ARN`. Function URL auth `AWS_IAM` |
| DynamoDB `party-treasure-api-production` | **0 items**; PITR enabled |
| PT-api tfstate `party-treasure-api/production/terraform.tfstate` | exists (2026-10-01) |
| PT-web | **never deployed to prod**: no tfstate `party-treasure-web/production/…`, no bucket `521studios-production-party-treasure-web`, no CloudFront alias, no DNS for `party-treasure.521studios.com` |
| infra-frontend prod | no `party_treasure_cf` (chng). The module exists; staging wires it in `terraform/environments/staging/main.tf` (remote states + module + A record) |
| auth-service prod | discovery 200. Service client secret `auth-service/production/clients/party-treasure-production` exists (2026-12-17, `lr:create-game`). SPA client `party-treasure-web-production`: **registration not verified here** (Devon's, see pre-flight) |
| lets-roll prod CORS | preflight from `https://party-treasure.521studios.com` to `/api/v1/games`: 200, origin allowed |
| EB-api prod execution role `encounter-builder-api-production` | exists, so PT-api's release and `/gm` grants can name it |

## Why one release, already on auth-service

Prod has no PT users: the web was never deployed and the table is empty. Releasing
straight onto auth-service means no Doorkeeper-era prod session ever exists, so:
- cy73.25's prod switch needs no separate cut-over and no rollback plan of its own;
- no stub party can store a Doorkeeper `sub`. 521-Auth's warning was that a user who
  signed up on auth-service has a numeric lets-roll id under Doorkeeper but a ULID
  under auth-service, so such a stub would lose its GM after a later switch.

## Order

0. Pre-flight (no prod writes except a rollback copy and a backup)
1. One PR per PT repo: the prod deploy jobs switch to auth-service (merged, nothing runs)
2. PT-api prod dispatch
3. PT-web prod dispatch: creates the bucket and the tfstate chng needs
4. infra-frontend prod (chng): CloudFront, cert and DNS for `party-treasure.521studios.com`
5. Smoke test as a real user

Steps 2–4 can run hours apart: until step 4 there's no public hostname, so nothing is
half-live. Step 4 must come after step 3, because infra-frontend's prod plan reads
PT-web's prod tfstate and **fails to plan without it**. That's why chng was parked.

```bash
export P="--profile 521-Production-Admin --region us-east-2"
export FN=party-treasure-api-production
export TABLE=party-treasure-api-production
export RB=~/.cache/pt-prod-release   # rollback copies, off /tmp (RAM on ares)
mkdir -p "$RB"
```

## 0. Pre-flight

1. Save the current Lambda (the workflow publishes no versions):
   ```bash
   aws lambda get-function-configuration $P --function-name $FN > "$RB/lambda-config-before.json"
   curl -sSL -o "$RB/lambda-before.zip" "$(aws lambda get-function $P --function-name $FN --query Code.Location --output text)"
   ```
2. Back up the table (empty, but prove it):
   `aws dynamodb create-backup $P --table-name $TABLE --backup-name pre-pt-release-$(date +%Y%m%d)`,
   then `aws dynamodb scan $P --table-name $TABLE --select COUNT` should give `0`.
3. **Devon:** register the SPA client if it isn't already (521-auth's command, from
   cy73.25):
   `AWS_PROFILE=521-Production-Admin bin/register-client production party-treasure-web-production --public --redirect https://party-treasure.521studios.com/auth/callback`
4. **lets-roll prod** must accept auth-service user tokens on `/api/v1` (lets-roll #231,
   cy73.27; the same gate as EB's runbook). PT lists games and checks membership by
   forwarding the user's token there. Without it, stub parties still work, but
   Let's Roll campaigns don't list.
5. **Create a Let's Roll game from a stub** (32oq.5) needs lets-roll's
   `POST /api/v1/games` in prod (lets-roll ic6q). Without it, that one button errors;
   nothing else depends on it.

## 1. Deploy-job PRs (no prod effect until dispatched)

Production jobs run only on `workflow_dispatch`, so these merge safely ahead of time.

**party-treasure-api** `.github/workflows/deploy.yml`, `deploy-production` job:
```yaml
      OIDC_ISSUER: https://auth.521studios.com
      LETS_ROLL_URL: https://lets-roll.521studios.com
      OIDC_AUDIENCE: party-treasure-web-production
```
and add `-var="oidc_audience=${OIDC_AUDIENCE}"` to the prod `tofu plan`, as staging
does (PR #29). Without it the Lambda keeps the Terraform default `party-treasure-web`
and rejects every auth-service token.

**party-treasure-web** `.github/workflows/deploy.yml`, `Deploy — production` → `Build SPA` env:
```yaml
          VITE_OIDC_AUTHORITY: https://auth.521studios.com
          VITE_OIDC_CLIENT_ID: party-treasure-web-production
          VITE_LETS_ROLL_URL: https://lets-roll.521studios.com
```
(`VITE_OIDC_CLIENT_ID` is missing today, so the build would use `party-treasure-web`.)

## 2. PT-api prod dispatch

```bash
gh workflow run deploy.yml -R 521-studios/party-treasure-api --ref main -f environment=production
```
The destroy guard refuses any delete or replace; **if it refuses, stop and read the
plan** (the table is a resource). Expected: Lambda code and env change, plus two new
`aws_lambda_permission`s (EB's role may invoke the URL and the function; that's
releases and `/gm`), plus the daily purge (5c66, PR #50): the
`party-treasure-api-production-purge` Lambda, its log group, two IAM roles with their
policies, and the EventBridge Scheduler schedule. No deletes.

**Checks**
```bash
aws lambda get-function-configuration $P --function-name $FN --query 'Environment.Variables'
# OIDC_ISSUER=https://auth.521studios.com, OIDC_AUDIENCE=party-treasure-web-production,
# LETS_ROLL_URL=https://lets-roll.521studios.com,
# RELEASE_SERVICE_ROLE_ARN=arn:aws:iam::242258465702:role/encounter-builder-api-production
```
The Function URL is `AWS_IAM`, so `curl` can't reach it. Invoke `/api/party/healthz` directly to
prove the binary starts (it exits at init if `OIDC_AUDIENCE` is empty):
```bash
aws lambda invoke $P --function-name $FN --cli-binary-format raw-in-base64-out \
  --payload '{"version":"2.0","rawPath":"/api/party/healthz","requestContext":{"http":{"method":"GET","path":"/api/party/healthz"}}}' \
  "$RB/healthz.json" && cat "$RB/healthz.json"   # statusCode 200
```

**Rollback:** `aws lambda update-function-code $P --function-name $FN --zip-file fileb://$RB/lambda-before.zip`,
then restore the env from `lambda-config-before.json`
(`update-function-configuration --environment`). Nobody is using prod, so there's no
data to reverse.

## 3. PT-web prod dispatch

```bash
gh workflow run deploy.yml -R 521-studios/party-treasure-web --ref main -f environment=production
```
Its `tofu apply` creates the bucket; it has **no destroy guard**, but its first state is
empty, so there's nothing to destroy. The invalidation step prints "No CloudFront
distribution … Skipping invalidation"; that's expected until step 4.

**Checks**
```bash
aws s3 ls $P s3://521studios-production-party-treasure-web/          # <sha>/ and current/
aws s3api head-object $P --bucket 521studios-infra-tfstate-242258465702 \
  --key party-treasure-web/production/terraform.tfstate                 # exists: step 4 can plan
```
Confirm the bundle was built for prod auth before going on:
`aws s3 cp $P s3://521studios-production-party-treasure-web/current/index.html -`, find
the `assets/index-*.js`, and check it contains `auth.521studios.com` and
`party-treasure-web-production`.

**Rollback:** nothing is public yet; leave it, or empty the bucket.

## 4. infra-frontend prod (chng: the infra lane's PR, Devon's dispatch)

Copy staging's PT block into `terraform/environments/production/main.tf` with the prod
values:
- `data "terraform_remote_state" "party_treasure_web"` and `"party_treasure_api"`:
  bucket `521studios-infra-tfstate-242258465702`, keys `party-treasure-web/production/terraform.tfstate`
  and `party-treasure-api/production/terraform.tfstate`;
- `module "party_treasure_cf"` with `site_domain = "party-treasure.521studios.com"`, the
  prod zone, `verified_backends = local.dice_backends` (prod has it), and `api_backends`
  for `/api/party/*` (PT-api remote state) and `/api/pfsrd2/*` (prod's existing
  `pfsrd2_data_api` remote state);
- `aws_route53_record "party_treasure"`, an A alias to the distribution.

Open the PR **after step 3**: the PR's production plan reads PT-web's prod state.
Expected plan: adds only (2 OACs, the bucket policy, an ACM cert in us-east-1 with
its validation records, the distribution, the CloudFront `aws_lambda_permission`s for
both APIs, the A record). Merge (staging is a no-op), then dispatch the prod apply.

**Checks**
```bash
dig +short party-treasure.521studios.com                                                   # CloudFront
curl -s -o /dev/null -w '%{http_code}\n' https://party-treasure.521studios.com/                     # 200
curl -s -o /dev/null -w '%{http_code}\n' https://party-treasure.521studios.com/api/party/healthz    # 200
curl -s -o /dev/null -w '%{http_code}\n' https://party-treasure.521studios.com/api/party/me         # 401
curl -s -o /dev/null -w '%{http_code}\n' https://party-treasure.521studios.com/api/party/openapi.yaml # 200
```

**Rollback:** remove the block and re-apply. It's additive, so the rest of prod is untouched.

## 5. Smoke test (Devon, in a browser)

1. Open https://party-treasure.521studios.com, sign in. It should redirect to
   `auth.521studios.com` and back, signed in.
2. The party list shows your Let's Roll campaigns (pre-flight 4) and **Start a party**.
3. Start a stub party, add a character, open its treasure and add a custom item. It
   should land in the pool.
4. Delete the smoke party's rows. The staging cleanup script is
   `~/.cache/pt-style/scripts/cleanup-stub.py`; its table name and profile are staging's,
   so swap them for prod. Or keep the party as your own.

## Afterwards

- Close chng and cy73.25 (prod half).
- EB's prod release can then point its party-treasure release at PT prod (EB runbook,
  `docs/runbooks/m4-prod-release.md`, which ships with no PT release today).
- `PARTY_CAP` is unset in prod, so the cap is 50 per user.
