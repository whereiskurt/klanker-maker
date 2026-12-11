variable "lambda_zip_path" {
  description = "Path to the create-handler Lambda zip file"
  type        = string
}

variable "artifact_bucket_name" {
  description = "Name of the S3 artifact bucket (e.g. km-sandbox-artifacts-ea554771)"
  type        = string
}

variable "artifact_bucket_arn" {
  description = "ARN of the S3 artifact bucket for IAM policy scoping"
  type        = string
}

variable "state_bucket" {
  description = "S3 bucket holding Terraform state for sandbox modules"
  type        = string
}

variable "state_prefix" {
  description = "Terraform state key prefix (e.g. 'tf-km')"
  type        = string
  default     = "tf-km"
}

variable "email_domain" {
  description = "Email subdomain for sandbox addresses (e.g. sandboxes.klankermaker.ai)"
  type        = string
}

variable "operator_email" {
  description = "Operator email address for lifecycle notifications"
  type        = string
  default     = ""
}

variable "region_label" {
  description = "Short region label (e.g. 'use1') used in state key construction"
  type        = string
  default     = "use1"
}

variable "dynamodb_table_name" {
  description = "DynamoDB table name for Terraform state locking"
  type        = string
}

variable "dynamodb_budget_table_arn" {
  description = "ARN of the DynamoDB budget table for IAM policy scoping"
  type        = string
}

variable "email_create_handler_arn" {
  description = "ARN of the email-create-handler Lambda (for cross-reference documentation)"
  type        = string
  default     = ""
}

variable "scp_trusted_role_arns" {
  description = "List of IAM role ARNs for SCP carve-out documentation (operator-managed)"
  type        = list(string)
  default     = []
}

variable "resource_prefix" {
  description = "Prefix for all resource names (default: km)"
  type        = string
  default     = "km"
}

variable "sandbox_table_name" {
  description = "Name of the DynamoDB sandbox metadata table"
  type        = string
  default     = "km-sandboxes"
}

variable "identities_table_name" {
  description = "Name of the DynamoDB identities table"
  type        = string
  default     = "km-identities"
}

# Phase 91.6 — Slack threads table for postReadyAnnouncement upsert grant.
# Wired through km_operator_policy below. Empty default preserves back-compat
# for installs without Slack inbound enabled.
variable "slack_threads_table_name" {
  description = "Name of the km-slack-threads DynamoDB table for the postReadyAnnouncement upsert IAM grant (Phase 91.6 / Phase 67-07 closure). Empty disables the grant."
  type        = string
  default     = ""
}

# Phase 104.3 — Slack channels table for O(1) alias→channel_id lookup during km create.
# Wired through km_operator_policy. Empty default preserves back-compat for pre-Phase-104 installs.
variable "slack_channels_table_name" {
  description = "Name of the km-slack-channels DynamoDB table for the O(1) channel resolution IAM grant (Phase 104). Empty disables the grant."
  type        = string
  default     = ""
}

variable "kms_key_arn" {
  description = "Customer-managed platform KMS key ARN for Lambda env-var encryption. When set, the function encrypts env vars under this IAM-delegating CMK so the role's identity kms:Decrypt authorizes decryption directly (survives role recreation). Empty = aws/lambda managed-key default."
  type        = string
  default     = ""
}

# Phase 124.07 — Capacity table write-back grant.
# Wired through km_operator_policy. Empty default preserves back-compat for pre-Phase-124 installs.
variable "capacity_table_name" {
  description = "Name of the {prefix}-capacity DynamoDB table (Phase 124). Grants GetItem/UpdateItem to the create-handler subprocess for RecordSuccess/RecordICE write-back. Empty disables the grant."
  type        = string
  default     = ""
}

# Phase 126 — cross-account capacity borrowing (REQ-126-LAUNCH).
# Additive, empty default: a dormant install emits no extra IAM statement.
variable "launch_accounts_json" {
  description = "JSON object (KM_LAUNCH_ACCOUNTS) of registered cross-account capacity-borrowing links, keyed by link name — {\"<name>\": {\"launcher_role_arn\":..., \"external_id_ssm\":..., \"region\":...}}. Empty string = no links configured (dormant). Grants the create-handler sts:AssumeRole on each link's launcher role so a REMOTE create can provision into the linked account."
  type        = string
  default     = ""
}

variable "model_library_bucket" {
  description = "Name of the S3 model library bucket; exported to the Lambda as KM_MODEL_LIBRARY_BUCKET so remote creates render the sandbox grant. Empty = dormant."
  type        = string
  default     = ""
}
