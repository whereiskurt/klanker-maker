variable "km_label" {
  type        = string
  description = "Klanker Maker site label (e.g. 'km')"
}

variable "km_random_suffix" {
  type        = string
  description = "Random suffix for globally-unique IAM resource names"
  default     = ""
}

variable "region_label" {
  type        = string
  description = "Short AWS region label (e.g. 'use1', 'usw2')"
}

variable "region_full" {
  type        = string
  description = "Full AWS region name (e.g. 'us-east-1')"
}

variable "sandbox_id" {
  type        = string
  description = "Sandbox identifier for tagging all resources"
}

variable "ec2spots" {
  type = list(object({
    count                  = number
    region                 = string
    sandbox_id             = string
    instance_type          = string
    spot_price_multiplier  = optional(number, 1.00)
    spot_price_offset      = optional(number, 0.0005)
    block_duration_minutes = optional(number, 0)
    user_data              = optional(string, "")
    user_data_base64       = optional(string, "")
    use_spot               = optional(bool, true)
  }))
  description = "List of EC2 spot instance configurations per region"
  default     = []
}

variable "vpc_id" {
  type        = string
  description = "VPC ID where EC2 spot instances will be created. If empty, a per-sandbox VPC is created."
  default     = ""
}

variable "sandbox_subnets" {
  type        = list(string)
  description = "List of subnet IDs to launch the sandbox ENI into — public or private depending on spec.network.privateSubnet. If empty, subnets are created in the per-sandbox VPC."
  default     = []
}

variable "availability_zones" {
  type        = list(string)
  description = "List of availability zones. If empty, first two AZs in the region are used."
  default     = []
}

variable "sg_egress_rules" {
  type = list(object({
    from_port   = number
    to_port     = number
    protocol    = string
    cidr_blocks = list(string)
    description = string
  }))
  description = "Security group egress rules compiled from profile. Empty list = no egress allowed."
  default     = []
}

variable "iam_session_policy" {
  type = object({
    max_session_duration = optional(number, 3600)
    allowed_regions      = optional(list(string), [])
  })
  description = "IAM session policy constraints compiled from profile."
  default     = {}
}

variable "enable_bedrock" {
  type        = bool
  description = "Whether to attach Bedrock IAM policy to the sandbox role. Set to false with --no-bedrock."
  default     = true
}

variable "root_volume_size_gb" {
  type        = number
  description = "Root EBS volume size in GB. 0 uses AMI default."
  default     = 0
}

variable "hibernation_enabled" {
  type        = bool
  description = "Enable EC2 hibernation (on-demand only, requires encrypted root volume)"
  default     = false
}

variable "associate_public_ip" {
  type        = bool
  description = "Whether to assign the sandbox a public IPv4 address. Must be false in a private subnet — a public IPv4 there is unroutable and billable (about $0.005/hr since Feb 2024). Defaults to true to preserve pre-v1.3.0 behaviour."
  default     = true
}

variable "ami_slug" {
  type        = string
  description = "AMI slug for lookup: amazon-linux-2023, ubuntu-24.04, ubuntu-22.04"
  default     = "amazon-linux-2023"
}

variable "ami_id" {
  type        = string
  description = "Raw EC2 AMI ID (ami-xxxxxxxx) — Phase 33.1. When non-empty, ami_slug is ignored and no data.aws_ami lookup is performed. Region-scoped: must exist in the target AWS region (operator/Phase 56 owns region alignment)."
  default     = ""
}

variable "additional_volume_size_gb" {
  type        = number
  description = "Additional EBS data volume size in GB. 0 means no additional volume."
  default     = 0
}

variable "additional_volume_encrypted" {
  type        = bool
  description = "Encrypt the additional EBS volume"
  default     = false
}

variable "additional_volume_device_name" {
  type        = string
  description = "Device name for the additional EBS volume attachment. Defaults to /dev/sdf; the compiler picks the first non-colliding name from /dev/sd[f-p] when the source AMI's BDMs already include /dev/sdf (Phase 56.1 BDM collision fix)."
  default     = "/dev/sdf"
}

variable "resource_prefix" {
  type        = string
  description = "Phase 66 multi-instance resource prefix (e.g. 'km', 'stg', 'kpf'). Applied to SQS queue names and IAM policy names scoped to this sandbox instance. Default 'km' matches the platform default."
  default     = "km"
}

# ============================================================
# Phase 68 — Slack transcript streaming (per-turn chat + gzipped JSONL upload)
# ============================================================

variable "artifacts_bucket" {
  type        = string
  description = "Name of the project-wide S3 artifacts bucket (KM_ARTIFACTS_BUCKET). Used to scope per-sandbox PutObject policies for transcripts and other sidecar uploads. When empty, the transcript S3 IAM policy is skipped."
  default     = ""
}

variable "slack_stream_messages_table_name" {
  type        = string
  description = "DynamoDB table name for Slack transcript stream-messages mapping. When non-empty, the sandbox EC2 role gains dynamodb:PutItem on this table (Phase 68)."
  default     = ""
}

# ============================================================
# Phase 87 — Snapshot-backed EBS volumes (additionalSnapshots)
# ============================================================
# Each entry materialises a fresh aws_ebs_volume from an existing EBS snapshot.
# Compiler (pkg/compiler/service_hcl.go) emits this list; per-entry device allocation
# is done in the compiler, NOT in this module.
variable "additional_snapshots" {
  type = list(object({
    snapshot_id = string
    device_name = string
    encrypted   = optional(bool)   # null = inherit from snapshot's encryption state
    size_gb     = optional(number) # null/0 = inherit snapshot size
  }))
  description = "Snapshot-backed EBS volumes attached at sandbox boot. Order matches profile spec.runtime.additionalSnapshots."
  default     = []
}

# ============================================================
# Phase 124 — Bounded spot fulfillment waiter
# ============================================================

variable "spot_create_timeout" {
  type        = string
  description = "Spot fulfillment timeout. Keep <=3m so a 4-AZ sweep fits the Lambda 900s budget."
  default     = "3m"
}

variable "ondemand_create_timeout" {
  type        = string
  description = "On-demand launch timeout. Keep <=3m so a 4-AZ sweep fits the Lambda 900s budget. Without it the AWS provider retries InsufficientInstanceCapacity internally for its 10m default, km never sees the error, and the AZ sweep cannot rotate."
  default     = "3m"
}

# ---------------------------------------------------------------------------
# Cross-account capacity borrowing (Phase 126, REQ-126-LAUNCH)
# ---------------------------------------------------------------------------
# Both additive with empty defaults: an unset pair is byte-identical to pre-126
# behaviour (this module creates its own per-sandbox security group, IAM role and
# instance profile, exactly as before).

variable "existing_security_group_id" {
  type        = string
  description = "Reuse this pre-provisioned security group instead of creating a per-sandbox one. Set from the launch-account link record when launching cross-account — the launcher role has no ec2:CreateSecurityGroup permission and names this exact group in its RunInstances resource list. Empty = create one (default, same-account behaviour)."
  default     = ""
}

variable "existing_instance_profile_name" {
  type        = string
  description = "Reuse this pre-provisioned instance profile instead of creating a per-sandbox role + profile. Set from the launch-account link record when launching cross-account — the launcher role holds iam:PassRole on this one role and deliberately has no iam:CreateRole. NOTE: the pre-baked box role carries a narrower grant set than the per-sandbox role, so budget metering, GitHub token fetch, Slack/GitHub inbound and sandbox secrets are unavailable on a linked box. Empty = create one (default, same-account behaviour)."
  default     = ""
}

# ---------------------------------------------------------------------------
# Profile-declared SSM secret paths (spec.iam.allowedSecretPaths)
# ---------------------------------------------------------------------------
# Additive with an empty default: an unset list is byte-identical to v1.3.0.
#
# Paths arrive ALREADY RESOLVED and absolute (e.g. "/km/wiz/wiz-api-client-id").
# The prefix token is expanded in the Go compiler, which fails loudly when the
# install's resource prefix is unknown — so a path reaching this module is
# always inside this install's own namespace.
#
# Before v1.4.0 this profile field rendered an SSM fetch loop into user-data but
# was never plumbed into the role, so every fetch returned AccessDenied. The
# fetch is a bare assignment inside the userdata script's `set -euo pipefail`
# scope, so the denied call did not warn and continue — it ABORTED THE BOOT
# before the loop's own "if [ $? -eq 0 ]" success/warn branch was ever reached.
# This variable closes that gap.
variable "secret_paths" {
  type        = list(string)
  description = "Absolute SSM parameter paths the sandbox role may read at boot, from spec.iam.allowedSecretPaths. Empty = grant nothing (default)."
  default     = []
}

# Phase 133 Wave 2 — the IMDS fence.
#
# When true the instance role additionally trusts ITSELF, so km-secretsd (root,
# and therefore unfenced) can self-assume with an inline session policy that
# subtracts the two grants opening the secrets bundle. Uid sandbox is blocked from
# 169.254.169.254 by an iptables rule in userdata, and every helper that reads AWS
# as that uid goes through km-creds instead.
#
# Default false: a sandbox that does not ask for the fence creates none of these
# resources and its role is byte-identical to v1.6.0.
variable "fence_imds" {
  description = "Add the self-assume trust and sts:AssumeRole grant km-secretsd needs to mint narrowed credentials (spec.secrets.fenceIMDS)."
  type        = bool
  default     = false
}
# ---------------------------------------------------------------------------
# v1.8.0 — least privilege (region Deny + explicit grants)
# ---------------------------------------------------------------------------

# The sandboxes email domain ({email_subdomain}.{domain}, e.g. "sandboxes.example.com").
# The SES send grant is scoped to this domain identity and to From addresses the
# box legitimately uses ({sandbox_id}@domain, the alias display-name form, and
# notifications@domain). Empty = no SES grant (km-send then fails loudly).
variable "email_domain" {
  type        = string
  description = "Sandbox email domain the role may send from (spec.notification / install email_subdomain). Empty = no ses:SendEmail grant."
  default     = ""
}

# spec.otp.secrets: one-time parameters the bootstrap reads once then deletes.
# Absolute SSM paths, already resolved. Each gets ssm:GetParameter AND
# ssm:DeleteParameter (the delete used to ride on the Allow-star).
variable "otp_secret_paths" {
  type        = list(string)
  description = "Absolute SSM parameter paths from spec.otp.secrets; granted GetParameter + DeleteParameter. Empty = nothing (default)."
  default     = []
}

variable "model_library_bucket" {
  type        = string
  description = "Name of the S3 model library bucket (KM_MODEL_LIBRARY_BUCKET). When non-empty every sandbox role may read it and write incoming/* only (no delete). Empty skips the policy."
  default     = ""
}

# v1.12.0 — spec.iam.assumeRoleArns.
variable "assume_role_arns" {
  type        = list(string)
  description = "IAM role ARNs in OTHER accounts the sandbox role may assume (sts:AssumeRole), from spec.iam.assumeRoleArns. Empty = grant nothing (default). The target role's trust policy must name this sandbox role too; both halves or neither."
  default     = []
}
