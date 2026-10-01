output "lambda_function_url" {
  description = "Function URL — consumed by infra-frontend as the /api/party/* CloudFront origin"
  value       = aws_lambda_function_url.api.function_url
}

output "lambda_function_name" {
  description = "Lambda name — used by the deploy to push new code"
  value       = aws_lambda_function.api.function_name
}

output "lambda_function_arn" {
  description = "Lambda ARN — 5b scopes the encounter-side invoke grant to it"
  value       = aws_lambda_function.api.arn
}

output "party_table" {
  description = "DynamoDB table name"
  value       = aws_dynamodb_table.party.name
}
