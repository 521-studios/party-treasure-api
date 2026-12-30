terraform {
  required_version = ">= 1.6"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 6.0"
    }
  }
  backend "s3" {
    # bucket + key are passed via -backend-config at init (see deploy.yml)
    region = "us-east-2"
  }
}

provider "aws" {
  region = var.aws_region
}

data "aws_caller_identity" "current" {}

locals {
  name = "party-treasure-api-${var.env}"
  # 521-infra's runtime boundary (lambda-app-deploy-policy): the deploy role may only
  # create or change PT's runtime roles with it attached, and it caps what they can do.
  runtime_boundary_arn = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:policy/${local.name}-runtime-boundary"
  # The encounter-builder-api execution role is deterministically named
  # encounter-builder-api-<env>; it is the only service allowed to post releases.
  encounter_role_arn = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:role/encounter-builder-api-${var.env}"
  tags = {
    Project     = "party-treasure-api"
    Environment = var.env
    ManagedBy   = "terraform"
  }
}

# ─── DynamoDB: party-treasure single table ───────────────────────────────────
# Single-table design keyed PK (PARTY#<game_id>) / SK (SETTINGS | ITEM#<ulid> |
# LEDGER#<ulid>); on-demand billing (≈$0 at this traffic). This is the durable
# store — a destroy here is data loss, which is why the deploy's destroy guard matters.
resource "aws_dynamodb_table" "party" {
  name         = local.name
  billing_mode = "PAY_PER_REQUEST"
  hash_key     = "pk"
  range_key    = "sk"

  attribute {
    name = "pk"
    type = "S"
  }
  attribute {
    name = "sk"
    type = "S"
  }

  point_in_time_recovery {
    enabled = var.env == "production"
  }

  tags = local.tags
}

# ─── IAM ─────────────────────────────────────────────────────────────────────
data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "lambda" {
  name                 = local.name
  permissions_boundary = local.runtime_boundary_arn
  assume_role_policy   = data.aws_iam_policy_document.lambda_assume.json
  tags                 = local.tags
}

resource "aws_iam_role_policy_attachment" "basic" {
  role       = aws_iam_role.lambda.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

data "aws_iam_policy_document" "dynamo" {
  statement {
    actions = [
      "dynamodb:GetItem",
      "dynamodb:PutItem",
      "dynamodb:UpdateItem",
      "dynamodb:DeleteItem",
      "dynamodb:Query",
    ]
    resources = [
      aws_dynamodb_table.party.arn,
      "${aws_dynamodb_table.party.arn}/index/*",
    ]
  }
}

resource "aws_iam_role_policy" "dynamo" {
  name   = "${local.name}-dynamo"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.dynamo.json
}

# 32oq.5: PT's auth-service client credentials (written by 521-auth), for its
# lr:create-game and mem:read (MEMBERSHIP) service tokens (see
# internal/api/config.go). Secrets Manager appends a random 6-char suffix to the ARN.
data "aws_iam_policy_document" "auth_client_secret" {
  statement {
    actions   = ["secretsmanager:GetSecretValue"]
    resources = ["arn:aws:secretsmanager:${var.aws_region}:${data.aws_caller_identity.current.account_id}:secret:auth-service/${var.env}/clients/party-treasure-${var.env}-??????"]
  }
}

resource "aws_iam_role_policy" "auth_client_secret" {
  name   = "${local.name}-auth-client-secret"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.auth_client_secret.json
}

# ─── Lambda ──────────────────────────────────────────────────────────────────
resource "aws_cloudwatch_log_group" "api" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = 14
  tags              = local.tags
}

resource "aws_lambda_function" "api" {
  function_name    = local.name
  role             = aws_iam_role.lambda.arn
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  memory_size      = 512
  timeout          = 30

  environment {
    variables = {
      ENV                      = var.env
      PARTY_TABLE              = aws_dynamodb_table.party.name
      OIDC_ISSUER              = var.oidc_issuer
      OIDC_AUDIENCE            = var.oidc_audience
      LETS_ROLL_URL            = var.lets_roll_url
      RELEASE_SERVICE_ROLE_ARN = local.encounter_role_arn
      MEMBERSHIP               = var.membership
    }
  }

  depends_on = [aws_cloudwatch_log_group.api]
  tags       = local.tags
}

# Function URL is IAM-auth'd and reached only through CloudFront (OAC + SigV4);
# app-level authorization is the JWT the Go code verifies.
resource "aws_lambda_function_url" "api" {
  function_name      = aws_lambda_function.api.function_name
  authorization_type = "AWS_IAM"
}

# NOTE: the aws_lambda_permission grants that let CloudFront invoke this Function
# URL live in the infra-frontend `party-treasure-cf` module, NOT here — that
# module owns the distribution, so it scopes each permission with
# `source_arn = <distribution.arn>`. Matches the encounter-builder-cf pattern.

# Let the encounter-builder-api execution role SigV4-invoke this Function URL
# directly (the trusted service-release path). 5b adds the matching invoke grant
# on the encounter side, scoped to this Lambda's ARN (see lambda_function_arn).
resource "aws_lambda_permission" "encounter_invoke_url" {
  statement_id           = "AllowEncounterBuilderInvokeFunctionUrl"
  action                 = "lambda:InvokeFunctionUrl"
  function_name          = aws_lambda_function.api.function_name
  principal              = local.encounter_role_arn
  function_url_auth_type = "AWS_IAM"
}

# Invoking a Function URL needs BOTH InvokeFunctionUrl AND InvokeFunction (the
# same pair the CloudFront→Function-URL grants use). The matching encounter-side
# identity grant is in encounter-builder-api's party_treasure_invoke policy.
resource "aws_lambda_permission" "encounter_invoke" {
  statement_id  = "AllowEncounterBuilderInvoke"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.api.function_name
  principal     = local.encounter_role_arn
}

# ─── Purge of deleted parties (5c66) ─────────────────────────────────────────
# A deleted stub can be restored for 30 days; this daily job then erases it.
# Same zip as the API, run with PURGE_JOB=1 as its own function: the API function
# is invokable by encounter-builder's role, this one only by the schedule.
resource "aws_cloudwatch_log_group" "purge" {
  name              = "/aws/lambda/${local.name}-purge"
  retention_in_days = 14
  tags              = local.tags
}

# Its own role: only what the purge does (read the queue and partitions, delete rows), and logs.
resource "aws_iam_role" "purge" {
  name                 = "${local.name}-purge"
  permissions_boundary = local.runtime_boundary_arn
  assume_role_policy   = data.aws_iam_policy_document.lambda_assume.json
  tags                 = local.tags
}

resource "aws_iam_role_policy_attachment" "purge_basic" {
  role       = aws_iam_role.purge.name
  policy_arn = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"
}

data "aws_iam_policy_document" "purge_dynamo" {
  statement {
    actions   = ["dynamodb:GetItem", "dynamodb:Query", "dynamodb:DeleteItem"]
    resources = [aws_dynamodb_table.party.arn]
  }
}

resource "aws_iam_role_policy" "purge_dynamo" {
  name   = "${local.name}-purge-dynamo"
  role   = aws_iam_role.purge.id
  policy = data.aws_iam_policy_document.purge_dynamo.json
}

resource "aws_lambda_function" "purge" {
  function_name    = "${local.name}-purge"
  role             = aws_iam_role.purge.arn
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  memory_size      = 256
  timeout          = 300

  environment {
    variables = {
      PURGE_JOB   = "1"
      ENV         = var.env
      PARTY_TABLE = aws_dynamodb_table.party.name
    }
  }

  depends_on = [aws_cloudwatch_log_group.purge]
  tags       = local.tags
}

data "aws_iam_policy_document" "scheduler_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["scheduler.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }
}

resource "aws_iam_role" "purge_schedule" {
  name                 = "${local.name}-purge-schedule"
  permissions_boundary = local.runtime_boundary_arn
  assume_role_policy   = data.aws_iam_policy_document.scheduler_assume.json
  tags                 = local.tags
}

data "aws_iam_policy_document" "purge_invoke" {
  statement {
    actions   = ["lambda:InvokeFunction"]
    resources = [aws_lambda_function.purge.arn]
  }
}

resource "aws_iam_role_policy" "purge_invoke" {
  name   = "${local.name}-purge-invoke"
  role   = aws_iam_role.purge_schedule.id
  policy = data.aws_iam_policy_document.purge_invoke.json
}

resource "aws_scheduler_schedule" "purge" {
  name                = "${local.name}-purge"
  schedule_expression = "rate(1 day)"
  flexible_time_window {
    mode = "OFF"
  }
  target {
    arn      = aws_lambda_function.purge.arn
    role_arn = aws_iam_role.purge_schedule.arn
    retry_policy {
      maximum_retry_attempts = 2
    }
  }
}
