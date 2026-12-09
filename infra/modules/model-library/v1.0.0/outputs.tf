output "bucket_name" {
  description = "Model-library bucket name (empty when disabled)."
  value       = local.enabled ? aws_s3_bucket.models[0].id : ""
}

output "bucket_arn" {
  description = "Model-library bucket ARN (empty when disabled)."
  value       = local.enabled ? aws_s3_bucket.models[0].arn : ""
}
