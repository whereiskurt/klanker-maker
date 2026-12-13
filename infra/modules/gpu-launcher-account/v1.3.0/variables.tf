variable "resource_prefix" {
  description = "km resource prefix (matches the trusting install's resource_prefix; used to name every resource this module creates: {prefix}-gpu-launcher{suffix}, {prefix}-gpu-box{suffix}, {prefix}-results-<account-id>{suffix})."
  type        = string
  default     = "km"
}

variable "name_suffix" {
  description = "Appended to every account-global name (roles, policies, boundary, instance profile, results bucket, EFS creation token) so one target account can hold several links, e.g. one per region. \"\" reproduces v1.0.0's names exactly; `km account add` passes \"-<link-name>\" for a new link."
  type        = string
  default     = ""

  validation {
    # Lowercase because the results bucket carries it; 25 characters keeps
    # "{prefix}-results-<12-digit-account>{suffix}" inside S3's 63.
    condition     = can(regex("^(-[a-z0-9][a-z0-9-]{0,23})?$", var.name_suffix))
    error_message = "name_suffix must be empty or \"-\" followed by 1-24 lowercase letters, digits or dashes."
  }
}

variable "trust_account_id" {
  description = "Account A's (the trusting/home application account's) AWS account id. Used only to build the account-root ARN for the optional pattern-based trust statement — the exact-ARN statement below needs full role ARNs instead, since IAM principal ARNs do not accept wildcards."
  type        = string
}

variable "trusted_principal_arns" {
  description = "Exact IAM role ARNs in account A that may assume the launcher role: the *-create-handler Lambda role, the *-ttl-handler Lambda role, and/or the operator's own role when it resolves to an exact ARN. All three are meant to be supplied up front, from the first apply, so no second privileged trip through this account's admin credentials is ever required."
  type        = list(string)
  default     = []
}

variable "trusted_principal_arn_patterns" {
  description = "ArnLike glob patterns (e.g. containing a wildcard) matched against the calling principal's ARN — the escape hatch for a principal whose exact ARN is not knowable in advance, such as an IAM Identity Center role. When non-empty, an ADDITIONAL trust statement is added whose Principal is account A's root, which is broader than the exact-ARN statement and therefore opt-in (default empty). Always paired with the external-id condition and this ArnLike test together."
  type        = list(string)
  default     = []
}

variable "external_id" {
  description = "STS ExternalId required on every AssumeRole into the launcher role (confused-deputy protection). Minted once at enrollment and stored only as an SSM SecureString in the trusting install — this module never emits it as an output."
  type        = string
  sensitive   = true

  validation {
    condition     = length(var.external_id) > 0
    error_message = "external_id must not be empty: every launcher trust statement requires it, and an empty value would silently emit a condition-free (and therefore unbounded) trust policy."
  }
}

variable "region" {
  description = "AWS region this module's resources are provisioned in — must match the region the enrollment command's provider targets."
  type        = string
}

variable "instance_types" {
  description = "Allowlisted EC2 instance types the launcher role may RunInstances (e.g. GPU families like g6e.12xlarge). The launcher cannot launch anything outside this list."
  type        = list(string)
}

variable "provision_network" {
  description = "When true, this module provisions its own lean VPC/subnets/route table/security group — one public subnet per AZ, no NAT concept (this account's subnets are always public by design). When false, var.subnet_id and var.security_group_id are passed straight through to the module outputs so an operator can reuse an existing network."
  type        = bool
  default     = false
}

variable "subnet_id" {
  description = "Existing subnet id to reuse when provision_network = false. Ignored when provision_network = true."
  type        = string
  default     = ""
}

variable "security_group_id" {
  description = "Existing security group id to reuse when provision_network = false. Ignored when provision_network = true."
  type        = string
  default     = ""
}

variable "az_count" {
  description = "Number of availability zones to spread the provisioned network across (one subnet per AZ), when provision_network = true. Clamped to however many AZs the region actually reports as available."
  type        = number
  default     = 2
}

variable "vpc_cidr" {
  description = "CIDR block for the provisioned VPC, when provision_network = true."
  type        = string
  default     = "10.90.0.0/16"
}

variable "provision_efs" {
  description = "When true, provisions a B-local EFS filesystem (plus one mount target per subnet and an NFS ingress rule) as B-internal shared working storage — e.g. a shared weights cache for a multi-box GPU fleet. Never crosses the account boundary. Off by default."
  type        = bool
  default     = false
}

variable "enable_bedrock" {
  description = "When true, grants the box role bedrock:InvokeModel[WithResponseStream] against this account's Bedrock. Off by default — Bedrock traffic from a lean box in this account is unmetered by design (no http-proxy MITM sidecar / budget table here, unlike the home account)."
  type        = bool
  default     = false
}

variable "artifacts_bucket_arn" {
  description = "ARN of account A's artifacts S3 bucket (sidecars/toolchain). The box role is granted read-only (GetObject) access to it — the one inbound cross-account data path. Account A's own bucket policy must separately grant this module's box role (see the module README); this variable only shapes the box role's own inline policy."
  type        = string
}

variable "model_library_bucket_arn" {
  description = "ARN of the home account's model-library S3 bucket (arn:aws:s3:::<bucket>), or empty. When set, the box role is granted read-only (s3:GetObject on the objects, s3:ListBucket on the bucket) in BOTH its inline policy and its permissions boundary. The home bucket policy must separately grant this box role (km account register writes that grant)."
  type        = string
  default     = ""
}

variable "model_library_regional_bucket_arn" {
  description = "ARN of the home account's model-library copy in this link's region (arn:aws:s3:::{prefix}-models-{account}-{label}), or empty when the link's region is the install's primary region. When set, the box role's library read grant (policy AND boundary) also names this bucket, so the box reads its weights in-region. The regional bucket's policy must separately grant this box role (km account register, or km models region add, writes that grant). Read-only, like the primary's."
  type        = string
  default     = ""
}
