variable "env" {
  description = "Deployment environment (staging | production)"
  type        = string
}

variable "aws_region" {
  description = "AWS region"
  type        = string
  default     = "us-east-2"
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda bootstrap zip"
  type        = string
  default     = "../function.zip"
}

variable "oidc_issuer" {
  description = "lets-roll OIDC issuer this env verifies tokens against"
  type        = string
  # e.g. https://lets-roll.staging.521studios.com — set per env by the deploy.
}

variable "lets_roll_url" {
  description = "lets-roll API base URL (its /api/v1). Today it equals oidc_issuer; it stays lets-roll when the issuer moves to the auth service (cy73.7)."
  type        = string
  # e.g. https://lets-roll.staging.521studios.com — set per env by the deploy.
}

variable "oidc_audience" {
  description = "Required JWT audience (SPA client_id); the Lambda refuses to start without it"
  type        = string
  default     = "party-treasure-web"
}

variable "membership" {
  description = "\"true\" asks membership-service who is in a lets-roll game (6gju.15). Anything else asks lets-roll's /api/v1; then a game's players who lack Party Treasure can't be let in."
  type        = string
  default     = "false"
}
