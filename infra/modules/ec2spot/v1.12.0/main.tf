# v1.9.0: no threads-table grant — session state is local; the bridge writes the session attributes
# (km-slack session, 2026-10-18). Otherwise identical to v1.8.0.

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

## Per-sandbox VPC (created when vpc_id is empty)
data "aws_availability_zones" "available" {
  count = var.vpc_id == "" ? 1 : 0
  state = "available"
}

locals {
  # Use provided or auto-discovered AZs
  effective_azs = length(var.availability_zones) > 0 ? var.availability_zones : (var.vpc_id == "" ? slice(data.aws_availability_zones.available[0].names, 0, 2) : [])
  create_vpc    = var.vpc_id == ""

  # AMI slug resolution (Phase 33): map of slug → { name_pattern, owner }
  ami_filters = {
    "amazon-linux-2023" = {
      name_pattern = "al2023-ami-2023.*-kernel-6.1-x86_64"
      owner        = "amazon"
    }
    "ubuntu-24.04" = {
      name_pattern = "ubuntu/images/hvm-ssd-gp3/ubuntu-noble-24.04-amd64-server-*"
      owner        = "099720109477" # Canonical's AWS account ID
    }
    "ubuntu-22.04" = {
      name_pattern = "ubuntu/images/hvm-ssd-gp3/ubuntu-jammy-22.04-amd64-server-*"
      owner        = "099720109477" # Canonical's AWS account ID
    }
  }
  resolved_ami_slug = var.ami_slug != "" ? var.ami_slug : "amazon-linux-2023"
}

resource "aws_vpc" "sandbox" {
  count      = local.create_vpc ? 1 : 0
  cidr_block = "10.0.0.0/16"

  enable_dns_support   = true
  enable_dns_hostnames = true

  tags = {
    Name                 = "km-sandbox-${var.sandbox_id}"
    "km:sandbox-id"      = var.sandbox_id
    "km:resource-prefix" = var.resource_prefix
  }
}

resource "aws_internet_gateway" "sandbox" {
  count  = local.create_vpc ? 1 : 0
  vpc_id = aws_vpc.sandbox[0].id

  tags = {
    Name                 = "km-sandbox-${var.sandbox_id}-igw"
    "km:sandbox-id"      = var.sandbox_id
    "km:resource-prefix" = var.resource_prefix
  }
}

resource "aws_subnet" "sandbox" {
  count             = local.create_vpc ? length(local.effective_azs) : 0
  vpc_id            = aws_vpc.sandbox[0].id
  cidr_block        = cidrsubnet("10.0.0.0/16", 8, count.index)
  availability_zone = local.effective_azs[count.index]

  map_public_ip_on_launch = true

  tags = {
    Name                 = "km-sandbox-${var.sandbox_id}-${local.effective_azs[count.index]}"
    "km:sandbox-id"      = var.sandbox_id
    "km:resource-prefix" = var.resource_prefix
  }
}

resource "aws_route_table" "sandbox" {
  count  = local.create_vpc ? 1 : 0
  vpc_id = aws_vpc.sandbox[0].id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.sandbox[0].id
  }

  tags = {
    Name                 = "km-sandbox-${var.sandbox_id}-rt"
    "km:sandbox-id"      = var.sandbox_id
    "km:resource-prefix" = var.resource_prefix
  }
}

resource "aws_route_table_association" "sandbox" {
  count          = local.create_vpc ? length(local.effective_azs) : 0
  subnet_id      = aws_subnet.sandbox[count.index].id
  route_table_id = aws_route_table.sandbox[0].id
}

locals {
  # Resolve effective VPC, subnets, AZs — either provided or auto-created
  effective_vpc_id  = local.create_vpc ? aws_vpc.sandbox[0].id : var.vpc_id
  effective_subnets = length(var.sandbox_subnets) > 0 ? var.sandbox_subnets : aws_subnet.sandbox[*].id

  # Filter EC2 spot instances for the current region
  region_ec2spots = [
    for ec2spot in var.ec2spots :
    ec2spot if ec2spot.region == var.region_full
  ]

  # Calculate total number of EC2 spot instances in this region
  total_ec2spot_count = length(local.region_ec2spots) > 0 ? sum([for b in local.region_ec2spots : b.count]) : 0

  # Phase 33.1: slug lookup fires only when ami_slug is set (not when raw ami_id is provided).
  # Gates count = 1 on data.aws_ami.base_ami below.
  use_slug_lookup = var.ami_slug != "" && local.total_ec2spot_count > 0

  # ---------------------------------------------------------------------------
  # Cross-account capacity borrowing (Phase 126, REQ-126-LAUNCH)
  # ---------------------------------------------------------------------------
  # When this sandbox launches into a LINKED account, it reuses the security
  # group and instance profile that `km account add` already provisioned there,
  # instead of creating its own per-sandbox pair.
  #
  # This is the design the launcher role was written for. Its PassOnlyBoxRole
  # statement says so explicitly: "The launcher can attach ONLY the one pre-baked
  # box role — never a role it (or an attacker holding the launcher) creates on
  # the fly — and only when EC2 is the passed-to service. The launcher never
  # needs any role-creation permission at all." The launcher likewise names the
  # link's security group in its RunInstances resource list. Creating per-sandbox
  # equivalents is therefore not merely unnecessary, it is unauthorised — the
  # launcher has neither iam:CreateRole nor ec2:CreateSecurityGroup, by design.
  #
  # TRADE-OFF, deliberate and documented: the pre-baked box role carries only
  # artifacts-read, results-read/write, own-instance-tag-read and optional
  # Bedrock. A cross-account sandbox therefore does NOT get the twelve
  # per-sandbox grants below (budget DynamoDB, GitHub token, Slack/GitHub inbound
  # SQS, Slack transcript, sandbox secrets, EventBridge). Most of those target
  # HOME-account resources, and SSM Parameter Store and DynamoDB support no
  # resource-based policy at all, so they cannot be granted to an account-B role
  # by IAM alone regardless. Restoring parity needs a back-assume path into the
  # home account, which is out of scope here. See
  # docs/cross-account-capacity-borrowing.md § What this buys.
  #
  # Both toggles are independently empty-defaulted, so a same-account sandbox is
  # byte-identical to pre-126 behaviour.
  create_security_group = local.total_ec2spot_count > 0 && var.existing_security_group_id == ""
  create_instance_role  = local.total_ec2spot_count > 0 && var.existing_instance_profile_name == ""

  effective_security_group_id = var.existing_security_group_id != "" ? var.existing_security_group_id : one(aws_security_group.ec2spot[*].id)
  effective_instance_profile  = var.existing_instance_profile_name != "" ? var.existing_instance_profile_name : one(aws_iam_instance_profile.ec2spot[*].name)

  # Create a flattened list of EC2 spot instances
  ec2spot_instances = flatten([
    for idx, ec2spot in local.region_ec2spots : [
      for instance_idx in range(ec2spot.count) : {
        key                    = "${ec2spot.region}-${idx}-${instance_idx}"
        region                 = ec2spot.region
        instance_type          = ec2spot.instance_type
        spot_price_multiplier  = ec2spot.spot_price_multiplier
        spot_price_offset      = ec2spot.spot_price_offset
        block_duration_minutes = ec2spot.block_duration_minutes
        user_data              = ec2spot.user_data
        availability_zone      = local.effective_azs[instance_idx % length(local.effective_azs)]
        subnet_id              = local.effective_subnets[instance_idx % length(local.effective_subnets)]
        sandbox_id             = ec2spot.sandbox_id
        user_data_base64       = ec2spot.user_data_base64
        use_spot               = ec2spot.use_spot
        instance_name          = "km-sandbox-${ec2spot.sandbox_id}-${instance_idx}"
      }
    ]
  ])

  ec2spot_map = {
    for ec2spot in local.ec2spot_instances :
    ec2spot.key => ec2spot
    if ec2spot.use_spot
  }

  ec2_ondemand_map = {
    for ec2spot in local.ec2spot_instances :
    ec2spot.key => ec2spot
    if !ec2spot.use_spot
  }
}

# Get latest AMI for the selected slug (Phase 33: resolved via ami_filters locals map)
# Phase 33.1: count = 0 when raw ami_id is supplied, skipping the filter lookup.
data "aws_ami" "base_ami" {
  count = local.use_slug_lookup ? 1 : 0 # Phase 33.1: was: local.total_ec2spot_count > 0 ? 1 : 0

  most_recent = true
  owners      = [local.ami_filters[local.resolved_ami_slug].owner]

  filter {
    name   = "name"
    values = [local.ami_filters[local.resolved_ami_slug].name_pattern]
  }

  filter {
    name   = "architecture"
    values = ["x86_64"]
  }

  filter {
    name   = "virtualization-type"
    values = ["hvm"]
  }
}

locals {
  # Phase 33.1: effective_ami_id resolves to the correct AMI ID for both branches.
  # Raw-ID path: var.ami_id passed through directly (data.aws_ami.base_ami count = 0).
  # Slug path: data.aws_ami lookup result (count = 1).
  # The length() guard prevents `Invalid index` errors when count = 0 — the empty
  # tuple cannot be indexed at [0].
  effective_ami_id = (
    var.ami_id != ""
    ? var.ami_id
    : (length(data.aws_ami.base_ami) > 0 ? data.aws_ami.base_ami[0].image_id : "")
  )
}

# Get spot price for spot instances only
data "aws_ec2_spot_price" "price" {
  for_each = local.ec2spot_map

  instance_type     = each.value.instance_type
  availability_zone = each.value.availability_zone

  filter {
    name   = "product-description"
    values = ["Linux/UNIX"]
  }
}

# Security group for EC2 spot instances (SSM-only; no SSH ingress)
# Egress left empty — Phase 2 profile compiler configures per-profile egress rules
resource "aws_security_group" "ec2spot" {
  count = local.create_security_group ? 1 : 0

  name        = "${var.resource_prefix}-ec2spot-${var.sandbox_id}-${var.region_label}"
  description = "Security group for km sandbox EC2 spot hosts (SSM-only access)"
  vpc_id      = local.effective_vpc_id

  # No SSH ingress — SSM-only access via IAM role
  # No egress rules — Phase 2 profile compiler adds per-profile egress

  tags = {
    Name                 = "km-ec2spot-${var.region_label}"
    "km:sandbox-id"      = var.sandbox_id
    "km:resource-prefix" = var.resource_prefix
  }
}

# Egress rules compiled from the sandbox profile (NETW-01)
# The profile compiler populates sg_egress_rules via service.hcl module_inputs.
resource "aws_security_group_rule" "ec2spot_egress" {
  count = local.create_security_group ? length(var.sg_egress_rules) : 0

  type              = "egress"
  from_port         = var.sg_egress_rules[count.index].from_port
  to_port           = var.sg_egress_rules[count.index].to_port
  protocol          = var.sg_egress_rules[count.index].protocol
  cidr_blocks       = var.sg_egress_rules[count.index].cidr_blocks
  description       = var.sg_egress_rules[count.index].description
  security_group_id = aws_security_group.ec2spot[0].id
}

# IAM role for SSM access (no SSH needed)
# v1.8.0: least-privilege role — see the v1.8.0 block below; v1.7.0's Allow-star region lock and managed Core attachment are gone.
resource "aws_iam_role" "ec2spot_ssm" {
  count = local.create_instance_role ? 1 : 0

  name                 = "${var.resource_prefix}-ec2spot-ssm-${var.sandbox_id}-${var.region_label}"
  max_session_duration = var.iam_session_policy.max_session_duration

  # The second statement is the self-assume trust the IMDS fence needs.
  #
  # It uses the ACCOUNT-ROOT principal narrowed by aws:PrincipalArn rather than
  # naming the role's own ARN, and that is not a style choice: IAM resolves a
  # principal ARN to a unique principal id when the policy is SAVED, so a role
  # cannot name itself at CreateRole time. Verified live 2026-09-04 —
  # "MalformedPolicyDocument: Invalid principal in policy". The account root
  # always exists, and aws:PrincipalArn is a global condition key AWS populates on
  # every request, so the two forms are equally narrow. (Contrast the
  # aws:RequestTag trap on ec2:RunInstances, where AWS never populates the key and
  # the condition is unsatisfiable — see the Phase 126 findings.)
  #
  # The role name is spelled out rather than referenced because referencing the
  # resource from its own argument is a Terraform cycle; it is the literal of
  # aws_iam_role.ec2spot_ssm.name a few lines above.
  #
  # Root-principal delegation does not authorize on its own — the matching
  # identity-based grant is aws_iam_role_policy.ec2spot_fence_self_assume below.
  # Both halves or neither.
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat(
      [
        {
          Action = "sts:AssumeRole"
          Effect = "Allow"
          Principal = {
            Service = "ec2.amazonaws.com"
          }
        }
      ],
      var.fence_imds ? [
        {
          Sid       = "SelfAssumeForFencedCredentials"
          Action    = "sts:AssumeRole"
          Effect    = "Allow"
          Principal = { AWS = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:root" }
          Condition = {
            StringEquals = {
              "aws:PrincipalArn" = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:role/${var.resource_prefix}-ec2spot-ssm-${var.sandbox_id}-${var.region_label}"
            }
          }
        }
      ] : []
    )
  })

  tags = {
    Name                 = "km-ec2spot-ssm-${var.region_label}"
    "km:sandbox-id"      = var.sandbox_id
    "km:resource-prefix" = var.resource_prefix
  }
}

# ============================================================
# v1.8.0 — least privilege. Every grant below names the sandbox ({id}) or the
# install ({prefix}); nothing is granted that no on-box code calls. The census
# behind each statement is docs/superpowers/specs/2026-10-17-sandbox-role-least-privilege-design.md §3.
# ============================================================

locals {
  acct = data.aws_caller_identity.current.account_id
  reg  = data.aws_region.current.name

  # Every SSM parameter the box reads. The same list pins the KMS decrypt below
  # through the SecureString encryption context, so the grant can never widen
  # to a parameter this list does not name.
  ssm_param_arns = concat(
    [
      "arn:aws:ssm:*:${local.acct}:parameter/${var.resource_prefix}/sandbox/${var.sandbox_id}/*",
      "arn:aws:ssm:*:${local.acct}:parameter/${var.resource_prefix}/slack/bridge-url",
      "arn:aws:ssm:*:${local.acct}:parameter/${var.resource_prefix}/config/remote-create/safe-phrase",
      "arn:aws:ssm:*:${local.acct}:parameter/${var.resource_prefix}/config/h1/api-username",
      "arn:aws:ssm:*:${local.acct}:parameter/${var.resource_prefix}/config/h1/api-token",
    ],
    [for p in var.secret_paths : "arn:aws:ssm:*:${local.acct}:parameter${p}"],
    [for p in var.otp_secret_paths : "arn:aws:ssm:*:${local.acct}:parameter${p}"],
  )
  otp_param_arns = [for p in var.otp_secret_paths : "arn:aws:ssm:*:${local.acct}:parameter${p}"]
  ddb_table_arn  = "arn:aws:dynamodb:${local.reg}:${local.acct}:table"
}

# Region lock is a DENY, not an Allow. The NotAction list is the SCP's
# DenyOutsideRegion exemption list plus bedrock-mantle and aws-marketplace:
# Bedrock cross-region inference profiles route to other regions and the
# IMDS-fence self-assume is STS.
resource "aws_iam_role_policy" "ec2spot_region_deny" {
  count = (local.create_instance_role && length(var.iam_session_policy.allowed_regions) > 0) ? 1 : 0

  name = "${var.resource_prefix}-ec2spot-region-deny-${var.region_label}"
  role = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Deny"
      NotAction = [
        "iam:*", "sts:*", "organizations:*", "support:*", "health:*", "trustedadvisor:*",
        "cloudfront:*", "waf:*", "shield:*", "route53:*", "route53domains:*", "budgets:*",
        "ce:*", "cur:*", "globalaccelerator:*", "networkmanager:*", "pricing:*",
        "bedrock:*", "bedrock-mantle:*", "aws-marketplace:*",
        "s3:GetAccountPublicAccessBlock", "s3:ListAllMyBuckets", "s3:PutAccountPublicAccessBlock",
      ]
      Resource = "*"
      Condition = {
        StringNotEquals = { "aws:RequestedRegion" = var.iam_session_policy.allowed_regions }
      }
    }]
  })
}

# Inline copy of AmazonSSMManagedInstanceCore (policy v2, verified live 2026-10-17)
# MINUS ssm:GetParameter and ssm:GetParameters, which that policy grants on "*"
# and which let any box read and decrypt every parameter in the account.
resource "aws_iam_role_policy" "ec2spot_ssm_core" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-ssm-core"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = [
          "ssm:DescribeAssociation", "ssm:GetDeployablePatchSnapshotForInstance", "ssm:GetDocument",
          "ssm:DescribeDocument", "ssm:GetManifest", "ssm:ListAssociations", "ssm:ListInstanceAssociations",
          "ssm:PutInventory", "ssm:PutComplianceItems", "ssm:PutConfigurePackageResult",
          "ssm:UpdateAssociationStatus", "ssm:UpdateInstanceAssociationStatus", "ssm:UpdateInstanceInformation",
        ]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["ssmmessages:CreateControlChannel", "ssmmessages:CreateDataChannel", "ssmmessages:OpenControlChannel", "ssmmessages:OpenDataChannel"]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["ec2messages:AcknowledgeMessage", "ec2messages:DeleteMessage", "ec2messages:FailMessage", "ec2messages:GetEndpoint", "ec2messages:GetMessages", "ec2messages:SendReply"]
        Resource = "*"
      },
    ]
  })
}

# Parameter reads, per path. Replaces ec2spot_github_token's SSM statements and
# ec2spot_profile_secret_paths; adds the two config paths that rode on Core.
resource "aws_iam_role_policy" "ec2spot_ssm_params" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-ssm-params"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat(
      [{
        Effect   = "Allow"
        Action   = ["ssm:GetParameter"]
        Resource = local.ssm_param_arns
      }],
      length(local.otp_param_arns) > 0 ? [{
        Effect   = "Allow"
        Action   = ["ssm:DeleteParameter"]
        Resource = local.otp_param_arns
      }] : []
    )
  })
}

# SecureString decrypt, pinned to the parameters above: SSM calls KMS with the
# parameter ARN as encryption context, so the key need not be named.
resource "aws_iam_role_policy" "ec2spot_ssm_kms" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-ssm-kms"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["kms:Decrypt"]
      Resource = ["arn:aws:kms:*:${local.acct}:key/*"]
      Condition = {
        StringEquals = { "kms:ViaService" = "ssm.${local.reg}.amazonaws.com" }
        StringLike   = { "kms:EncryptionContext:PARAMETER_ARN" = local.ssm_param_arns }
      }
    }]
  })
}

# Artifacts bucket: reads the boot and the sidecars depend on, the shared
# prefixes (mail/, rsync/, models/, binaries/), and this sandbox's own keys.
resource "aws_iam_role_policy" "ec2spot_artifacts_read" {
  count = (local.create_instance_role && var.artifacts_bucket != "") ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-artifacts-read"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = ["s3:GetObject"]
        Resource = [
          "arn:aws:s3:::${var.artifacts_bucket}/sidecars/*",
          "arn:aws:s3:::${var.artifacts_bucket}/binaries/*",
          "arn:aws:s3:::${var.artifacts_bucket}/artifacts/${var.sandbox_id}/*",
          "arn:aws:s3:::${var.artifacts_bucket}/slack-inbound/${var.sandbox_id}/*",
          "arn:aws:s3:::${var.artifacts_bucket}/rsync/*",
          "arn:aws:s3:::${var.artifacts_bucket}/mail/*",
          "arn:aws:s3:::${var.artifacts_bucket}/models/*",
        ]
      },
      {
        Effect   = "Allow"
        Action   = ["s3:ListBucket"]
        Resource = "arn:aws:s3:::${var.artifacts_bucket}"
        Condition = {
          StringLike = { "s3:prefix" = ["mail/", "mail/*", "artifacts/${var.sandbox_id}/*", "models/*"] }
        }
      },
    ]
  })
}

# Artifacts bucket: writes. Replaces ec2spot_slack_transcript_s3 and adds the
# prefixes that rode on the Allow-star. Every prefix is this sandbox's own except
# rsync/*: km rsync save uploads {name}.tar.gz there over SSM, and snapshots are
# operator-named and shared by design (same scope as the read grant).
# agent-runs/ is km agent run's output.json/status (uploaded over SSM, `|| true`).
resource "aws_iam_role_policy" "ec2spot_artifacts_write" {
  count = (local.create_instance_role && var.artifacts_bucket != "") ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-artifacts-write"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = ["s3:PutObject", "s3:AbortMultipartUpload"]
        Resource = concat(
          [
            for p in ["transcripts", "captures", "learn", "execs", "artifacts", "traces", "logs", "metrics", "agent-runs"] :
            "arn:aws:s3:::${var.artifacts_bucket}/${p}/${var.sandbox_id}/*"
          ],
          ["arn:aws:s3:::${var.artifacts_bucket}/rsync/*"],
        )
      },
      {
        Effect   = "Allow"
        Action   = ["s3:DeleteObject"]
        Resource = "arn:aws:s3:::${var.artifacts_bucket}/artifacts/${var.sandbox_id}/clone-workspace.tar.gz"
      },
    ]
  })
}

# Model library bucket (v1.11.0): every home sandbox may read the archive and
# drop new models under incoming/ only. No DeleteObject: a sandbox can never
# remove or overwrite-by-delete library content; promotion out of incoming/ is
# an operator action.
resource "aws_iam_role_policy" "ec2spot_model_library" {
  count = (local.create_instance_role && var.model_library_bucket != "") ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-model-library"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["s3:GetObject"]
        Resource = "arn:aws:s3:::${var.model_library_bucket}/*"
      },
      {
        Effect   = "Allow"
        Action   = ["s3:ListBucket"]
        Resource = "arn:aws:s3:::${var.model_library_bucket}"
      },
      {
        Effect   = "Allow"
        Action   = ["s3:PutObject", "s3:AbortMultipartUpload"]
        Resource = "arn:aws:s3:::${var.model_library_bucket}/incoming/*"
      },
    ]
  })
}

# Audit stream (km-audit-log) and the idle detector's reads, on this sandbox's
# own log group. The trailing * covers the group and its streams.
resource "aws_iam_role_policy" "ec2spot_audit_logs" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-audit-logs"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["logs:CreateLogGroup", "logs:PutRetentionPolicy", "logs:CreateLogStream", "logs:PutLogEvents", "logs:GetLogEvents"]
      Resource = "arn:aws:logs:${local.reg}:${local.acct}:log-group:/${var.resource_prefix}/sandboxes/${var.sandbox_id}/*"
    }]
  })
}

# km-send and the spot-interruption notice. The domain identity is the sending
# identity; the From condition pins the box to its own address (bare and in the
# `"alias" <addr>` form km-send renders) and to notifications@.
resource "aws_iam_role_policy" "ec2spot_ses_send" {
  count = (local.create_instance_role && var.email_domain != "") ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-ses-send"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["ses:SendEmail", "ses:SendRawEmail"]
      Resource = "arn:aws:ses:${local.reg}:${local.acct}:identity/${var.email_domain}"
      Condition = {
        StringLike = {
          "ses:FromAddress" = [
            "${var.sandbox_id}@${var.email_domain}",
            "*<${var.sandbox_id}@${var.email_domain}>",
            "notifications@${var.email_domain}",
          ]
        }
      }
    }]
  })
}

# The four per-sandbox inbound FIFO queues (Slack, GitHub, H1, webhook). H1 and
# webhook had no grant at all before v1.8.0; their pollers worked through the
# Allow-star only.
resource "aws_iam_role_policy" "ec2spot_inbound_sqs" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-inbound-sqs"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:GetQueueUrl", "sqs:ChangeMessageVisibility"]
      Resource = [
        for src in ["slack", "github", "h1", "webhook"] :
        "arn:aws:sqs:*:${local.acct}:${var.resource_prefix}-${src}-inbound-${var.sandbox_id}.fifo"
      ]
    }]
  })
}

# km-recv signature verification reads the sender's public key.
resource "aws_iam_role_policy" "ec2spot_identities_read" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-identities-read"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["dynamodb:GetItem"]
      Resource = "${local.ddb_table_arn}/${var.resource_prefix}-identities"
    }]
  })
}

# Budget metering (http-proxy), the idle re-arm read on the sandboxes row, and
# the action-quota counters. Budgets/sandboxes are exactly v1.7.0's
# ec2spot_budget_dynamo; action-quota is new and keyed {sandbox}#{action}, so
# LeadingKeys pins it to this sandbox's own rows.
resource "aws_iam_role_policy" "ec2spot_budget_quota" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-budget-quota"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = ["dynamodb:GetItem", "dynamodb:UpdateItem", "dynamodb:Query"]
        Resource = [
          "${local.ddb_table_arn}/${var.resource_prefix}-budgets",
          "${local.ddb_table_arn}/${var.resource_prefix}-budgets/index/*",
        ]
      },
      {
        Effect   = "Allow"
        Action   = ["dynamodb:GetItem"]
        Resource = "${local.ddb_table_arn}/${var.resource_prefix}-sandboxes"
      },
      {
        Effect   = "Allow"
        Action   = ["dynamodb:UpdateItem"]
        Resource = "${local.ddb_table_arn}/${var.resource_prefix}-action-quota"
        Condition = {
          "ForAllValues:StringLike" = { "dynamodb:LeadingKeys" = ["${var.sandbox_id}#*"] }
        }
      },
    ]
  })
}


# Policy: EventBridge PutEvents so the audit-log sidecar can publish SandboxIdle events (PROV-06)
# Note: PutEvents does not support resource-level restrictions for the default event bus.
resource "aws_iam_role_policy" "ec2spot_eventbridge" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-eventbridge"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = ["events:PutEvents"]
      Resource = ["*"]
    }]
  })
}

# Policy: Bedrock model invocation for Claude Code AI calls
resource "aws_iam_role_policy" "ec2spot_bedrock" {
  count = local.create_instance_role && var.enable_bedrock ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-bedrock"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "AllowModelAndInferenceProfileAccess"
        Effect = "Allow"
        Action = [
          "bedrock:InvokeModel",
          "bedrock:InvokeModelWithResponseStream",
          "bedrock:ListInferenceProfiles",
          "bedrock:ListFoundationModels",
        ]
        Resource = [
          "arn:aws:bedrock:*:*:inference-profile/*",
          "arn:aws:bedrock:*:*:application-inference-profile/*",
          "arn:aws:bedrock:*:*:foundation-model/*",
        ]
      },
      {
        Sid    = "AllowMarketplaceSubscription"
        Effect = "Allow"
        Action = [
          "aws-marketplace:ViewSubscriptions",
          "aws-marketplace:Subscribe",
        ]
        Resource = "*"
        Condition = {
          StringEquals = {
            "aws:CalledViaLast" = "bedrock.amazonaws.com"
          }
        }
      },
      {
        # GA OpenAI-OSS models on Bedrock (e.g. openai.gpt-oss-120b) are served via
        # the newer project-based "bedrock-mantle" inference API, a DIFFERENT action
        # namespace + ARN from classic bedrock:InvokeModel. Without this, the Bifrost
        # gateway's bedrock/openai.gpt-oss-* route 401s with
        # "bedrock-mantle:CreateInference on .../project/default" (verified live on a
        # g6e.12xlarge, 2026-06-27). Classic Claude InvokeModel routes are unaffected.
        Sid    = "AllowBedrockMantleOpenAIInference"
        Effect = "Allow"
        Action = [
          "bedrock-mantle:CreateInference",
        ]
        Resource = ["arn:aws:bedrock-mantle:*:*:*"]
      }
    ]
  })
}

# Phase 68: PutItem permission for the stream-message → transcript-offset map.
# Wildcard region/account so the same module template works across regions
# the sandbox might be launched in. Gated on var.slack_stream_messages_table_name —
# when empty, the policy is omitted.
resource "aws_iam_role_policy" "ec2spot_slack_transcript_ddb" {
  count = (local.create_instance_role && var.slack_stream_messages_table_name != "") ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-slack-transcript-ddb"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "DDBPutItemStreamMessages"
        Effect   = "Allow"
        Action   = ["dynamodb:PutItem"]
        Resource = "arn:aws:dynamodb:*:*:table/${var.slack_stream_messages_table_name}"
      }
    ]
  })
}

resource "aws_iam_instance_profile" "ec2spot" {
  count = local.create_instance_role ? 1 : 0

  name = "${var.resource_prefix}-ec2spot-profile-${var.sandbox_id}-${var.region_label}"
  role = aws_iam_role.ec2spot_ssm[0].name

  tags = {
    Name                 = "km-ec2spot-profile-${var.region_label}"
    "km:sandbox-id"      = var.sandbox_id
    "km:resource-prefix" = var.resource_prefix
  }
}

# Default user data: SSM agent only (no SSH config)
locals {
  default_user_data = <<-EOF
    #!/bin/bash
    yum update -y
    yum install -y amazon-ssm-agent
    systemctl enable amazon-ssm-agent
    systemctl start amazon-ssm-agent
  EOF
}

# Spot instance requests
resource "aws_spot_instance_request" "ec2spot" {
  for_each = local.ec2spot_map

  ami                    = local.effective_ami_id
  instance_type          = each.value.instance_type
  spot_price             = format("%.6f", (data.aws_ec2_spot_price.price[each.key].spot_price * each.value.spot_price_multiplier) + each.value.spot_price_offset)
  user_data_base64       = each.value.user_data_base64 != "" ? each.value.user_data_base64 : base64encode(local.default_user_data)
  user_data              = null # use user_data_base64 instead
  subnet_id              = each.value.subnet_id
  availability_zone      = each.value.availability_zone
  vpc_security_group_ids = [local.effective_security_group_id]
  iam_instance_profile   = local.effective_instance_profile

  # IMDSv2 enforcement — http_tokens = required means only v2 token-based requests allowed
  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
    http_endpoint               = "enabled"
  }

  associate_public_ip_address = var.associate_public_ip
  wait_for_fulfillment        = true

  # Root volume sizing for spot instances (no encryption, no hibernation — spot instances
  # are explicitly rejected in km pause; see pause.go lines 133-137)
  dynamic "root_block_device" {
    for_each = var.root_volume_size_gb > 0 ? [1] : []
    content {
      volume_size           = var.root_volume_size_gb
      volume_type           = "gp3"
      delete_on_termination = true
    }
  }

  tags = {
    Name                 = each.value.instance_name
    "km:sandbox-id"      = each.value.sandbox_id
    "km:managed-by"      = "klankermaker"
    "km:resource-prefix" = var.resource_prefix
  }

  # Tag root EBS volumes so doctor's untagged-available-volume check can find them.
  # Without volume_tags, root volumes only inherit provider default_tags and miss km:sandbox-id.
  volume_tags = {
    "km:sandbox-id"      = each.value.sandbox_id
    "km:managed-by"      = "klankermaker"
    "km:resource-prefix" = var.resource_prefix
    Name                 = "km-sandbox-${each.value.sandbox_id}-root"
  }

  # Phase 124: bounded fulfillment waiter. Default 3m keeps a 4-AZ sweep within
  # the Lambda 900s budget (~4 × 3m = 12m per full sweep round). A capacity-dry AZ
  # will timeout here instead of hanging the terraform apply indefinitely.
  # delete timeout gives terraform enough time to cancel and clean up the request.
  timeouts {
    create = var.spot_create_timeout
    delete = "10m"
  }

  lifecycle {
    ignore_changes = [
      vpc_security_group_ids,
      spot_price
    ]
  }
}

# Tag the actual EC2 instances (spot requests don't propagate tags)
resource "aws_ec2_tag" "ec2spot_name" {
  for_each = local.ec2spot_map

  resource_id = aws_spot_instance_request.ec2spot[each.key].spot_instance_id
  key         = "Name"
  value       = each.value.instance_name
}

resource "aws_ec2_tag" "ec2spot_km_label" {
  for_each = local.ec2spot_map

  resource_id = aws_spot_instance_request.ec2spot[each.key].spot_instance_id
  key         = "km:label"
  value       = var.km_label
}

resource "aws_ec2_tag" "ec2spot_sandbox_id" {
  for_each = local.ec2spot_map

  resource_id = aws_spot_instance_request.ec2spot[each.key].spot_instance_id
  key         = "km:sandbox-id"
  value       = each.value.sandbox_id
}

resource "aws_ec2_tag" "ec2spot_resource_prefix" {
  for_each = local.ec2spot_map

  resource_id = aws_spot_instance_request.ec2spot[each.key].spot_instance_id
  key         = "km:resource-prefix"
  value       = var.resource_prefix
}

resource "aws_ec2_tag" "ec2spot_region" {
  for_each = local.ec2spot_map

  resource_id = aws_spot_instance_request.ec2spot[each.key].spot_instance_id
  key         = "Region"
  value       = var.region_label
}

# ============================================================
# On-demand instances (when use_spot = false / --on-demand flag)
# ============================================================

resource "aws_instance" "ec2_ondemand" {
  for_each = local.ec2_ondemand_map

  ami                    = local.effective_ami_id
  instance_type          = each.value.instance_type
  user_data_base64       = each.value.user_data_base64 != "" ? each.value.user_data_base64 : base64encode(local.default_user_data)
  subnet_id              = each.value.subnet_id
  availability_zone      = each.value.availability_zone
  vpc_security_group_ids = [local.effective_security_group_id]
  iam_instance_profile   = local.effective_instance_profile

  # Hibernation must be set at launch time; requires encrypted root volume (set below).
  hibernation = var.hibernation_enabled

  metadata_options {
    http_tokens                 = "required"
    http_put_response_hop_limit = 1
    http_endpoint               = "enabled"
  }

  associate_public_ip_address = var.associate_public_ip

  # Root volume: emits when size override requested OR hibernation requires encrypted root.
  # encrypted = var.hibernation_enabled ensures AWS allows hibernation at launch.
  dynamic "root_block_device" {
    for_each = var.root_volume_size_gb > 0 || var.hibernation_enabled ? [1] : []
    content {
      volume_size           = var.root_volume_size_gb > 0 ? var.root_volume_size_gb : null
      volume_type           = "gp3"
      encrypted             = var.hibernation_enabled
      delete_on_termination = true
    }
  }

  tags = {
    Name                 = each.value.instance_name
    "km:sandbox-id"      = each.value.sandbox_id
    "km:managed-by"      = "klankermaker"
    "km:label"           = var.km_label
    "km:resource-prefix" = var.resource_prefix
    "Region"             = var.region_label
  }

  # Tag root EBS volumes, same rationale as the spot path above: without
  # volume_tags a root volume inherits only provider default_tags and misses
  # km:sandbox-id, so doctor's untagged-available-volume check cannot find it.
  # The on-demand path had no volume_tags at all — a pre-existing gap that also
  # left the root volume without km:managed-by, which the cross-account launcher
  # requires.
  volume_tags = {
    "km:sandbox-id"      = each.value.sandbox_id
    "km:managed-by"      = "klankermaker"
    "km:resource-prefix" = var.resource_prefix
    Name                 = "km-sandbox-${each.value.sandbox_id}-root"
  }

  # Bounded launch waiter — the on-demand twin of the spot path's timeouts block
  # above, and the fix for 126-UAT.md Finding L2.
  #
  # Phase 124 built the AZ sweep AND bounded the spot waiter, but never bounded
  # THIS resource. Without a create timeout the AWS provider retries
  # InsufficientInstanceCapacity internally for its 10m default, so the ICE never
  # returns to km, capacity.ClassifyError is never reached, sweepDecision is never
  # consulted, and the sweep cannot rotate off a dry AZ — maxAttempts can be 4 and
  # the apply still never advances past attempt 1. In a remote create the
  # create-handler Lambda is then killed at its 900s ceiling mid-apply, which
  # additionally leaves a stale state lock and an untracked EBS volume behind
  # (Finding L5).
  #
  # This went unnoticed because a cross-account launch is on-demand-ONLY: the
  # launcher role grants no ec2:RequestSpotInstances and no ec2:CreateFleet (both
  # verified implicitDeny), so the one path that could reach a scarce-capacity
  # account was the one path with no bounded waiter.
  #
  # Same 3m budget and same arithmetic as spot: ~4 x 3m = 12m per full sweep round,
  # inside the 900s Lambda budget. ClassifyError already maps the surfaced
  # "InsufficientInstanceCapacity" to ClassICE, which rotates.
  timeouts {
    create = var.ondemand_create_timeout
  }
}

# ============================================================
# Additional EBS volume (Phase 33)
# ============================================================

resource "aws_ebs_volume" "additional" {
  count             = var.additional_volume_size_gb > 0 ? 1 : 0
  availability_zone = local.effective_azs[0]
  size              = var.additional_volume_size_gb
  encrypted         = var.additional_volume_encrypted
  type              = "gp3"

  tags = {
    "km:sandbox-id"      = var.sandbox_id
    "km:managed-by"      = "klankermaker"
    "km:resource-prefix" = var.resource_prefix
    Name                 = "km-sandbox-${var.sandbox_id}-data"
  }
}

resource "aws_volume_attachment" "additional" {
  count        = var.additional_volume_size_gb > 0 ? 1 : 0
  device_name  = var.additional_volume_device_name
  volume_id    = aws_ebs_volume.additional[0].id
  instance_id  = length(local.ec2spot_map) > 0 ? aws_spot_instance_request.ec2spot[keys(local.ec2spot_map)[0]].spot_instance_id : aws_instance.ec2_ondemand[keys(local.ec2_ondemand_map)[0]].id
  force_detach = true
}

# ============================================================
# Phase 87 — Snapshot-backed EBS volumes (additionalSnapshots)
# ============================================================
# One aws_ebs_volume per entry, materialised from snapshot_id.
# The source snapshot is referenced by ID only — terraform never touches the snapshot resource.
# Volume lifecycle = sandbox lifecycle (destroyed with km destroy; snapshot survives).

resource "aws_ebs_volume" "snapshot" {
  for_each = { for i, s in var.additional_snapshots : tostring(i) => s }

  availability_zone = local.effective_azs[0]
  snapshot_id       = each.value.snapshot_id
  # size: only override when explicit; null = inherit from snapshot
  size      = (each.value.size_gb != null && each.value.size_gb > 0) ? each.value.size_gb : null
  encrypted = each.value.encrypted # null = inherit from snapshot's encryption state
  type      = "gp3"

  tags = {
    "km:sandbox-id"      = var.sandbox_id
    "km:managed-by"      = "klankermaker"
    "km:resource-prefix" = var.resource_prefix
    "km:source-snapshot" = each.value.snapshot_id
    Name                 = "${var.resource_prefix}-sandbox-${var.sandbox_id}-snap-${each.key}"
  }
}

resource "aws_volume_attachment" "snapshot" {
  for_each = { for i, s in var.additional_snapshots : tostring(i) => s }

  device_name = each.value.device_name
  volume_id   = aws_ebs_volume.snapshot[each.key].id
  # Mirror the spot-vs-on-demand ternary from aws_volume_attachment.additional:
  instance_id  = length(local.ec2spot_map) > 0 ? aws_spot_instance_request.ec2spot[keys(local.ec2spot_map)[0]].spot_instance_id : aws_instance.ec2_ondemand[keys(local.ec2_ondemand_map)[0]].id
  force_detach = true
}

# ============================================================
# Phase 89 — SOPS secrets bundle: KMS Decrypt + S3 GetObject
# ============================================================
# Grants the sandbox IAM role permission to:
#   1. Decrypt the SOPS bundle using the per-install KMS key (scoped by alias)
#   2. Fetch its own secrets bundle from S3 (sandboxes/{sandbox_id}/secrets.enc.yaml)
#
# ec2spot_sandbox_secrets_kms:
#   Allows kms:Decrypt + kms:DescribeKey for any KMS key in the account that
#   has alias/{resource_prefix}-sandbox-secrets. The kms:ResourceAliases
#   condition scopes this to exactly the Phase 89 key, not the github-token key
#   or any other KMS resource.
#
#   v1.10.0 (2026-10-22): kms:ResourceAliases is a MULTIVALUED condition key
#   (it compares the SET of aliases on the key), and AWS requires a set
#   operator — ForAnyValue or ForAllValues — for it. v1.8.0/v1.9.0 wrote a
#   plain StringEquals, which never matches, so the grant authorized nothing:
#   every sandbox on those roles booted with no secrets ("no identity-based
#   policy allows the kms:Decrypt action"). Before v1.8.0 the Allow-*/* region
#   lock covered every KMS call and hid it. ForAnyValue: at least one alias on
#   the key must match (a key with no aliases does not). A key-ARN Resource was
#   considered and rejected: resolving the alias needs a data source the
#   create-handler role cannot run (no kms:ListAliases) and that fails outright
#   on an install without the Phase 89 key. The simulator cannot see this class
#   of bug — verify from a box (km-secretsd selftest), never with
#   simulate-principal-policy.
#
# ec2spot_sandbox_secrets_s3:
#   Allows s3:GetObject for the sandbox's own bundle path only.
#   Gated on var.artifacts_bucket != "" so pre-Phase-89 callers compile unchanged.

resource "aws_iam_role_policy" "ec2spot_sandbox_secrets_kms" {
  count = local.create_instance_role ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-sandbox-secrets-kms"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "KMSDecryptSandboxSecrets"
        Effect   = "Allow"
        Action   = ["kms:Decrypt", "kms:DescribeKey"]
        Resource = ["arn:aws:kms:*:${data.aws_caller_identity.current.account_id}:key/*"]
        Condition = {
          "ForAnyValue:StringEquals" = {
            "kms:ResourceAliases" = "alias/${var.resource_prefix}-sandbox-secrets"
          }
        }
      }
    ]
  })
}

# ============================================================
# Phase 133 Wave 2 — the IMDS fence: self-assume grant
# ============================================================
# The identity-based half of the self-assume. The trust statement on the role
# above uses the account-root principal, which DELEGATES rather than authorizes,
# so without this the AssumeRole fails with an AccessDenied naming neither half.
#
# Narrowing happens at RUNTIME, in the inline session policy km-secretsd attaches
# (pkg/secrets.SessionPolicy), not here — which is the whole point of self-assume:
# the narrowed credentials are definitionally this role minus two Denies, so the
# two can never drift the way a parallel role's duplicated policy set would.
resource "aws_iam_role_policy" "ec2spot_fence_self_assume" {
  count = (local.create_instance_role && var.fence_imds) ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-fence-self-assume"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "SelfAssumeForFencedCredentials"
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:role/${var.resource_prefix}-ec2spot-ssm-${var.sandbox_id}-${var.region_label}"
      }
    ]
  })
}

resource "aws_iam_role_policy" "ec2spot_sandbox_secrets_s3" {
  count = (local.create_instance_role && var.artifacts_bucket != "") ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-sandbox-secrets-s3"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "S3GetOwnSecretsBundle"
        Effect   = "Allow"
        Action   = ["s3:GetObject"]
        Resource = "arn:aws:s3:::${var.artifacts_bucket}/sandboxes/${var.sandbox_id}/secrets.enc.yaml"
      }
    ]
  })
}


# ============================================================
# v1.12.0 — spec.iam.assumeRoleArns: the operator-box pattern
# ============================================================
# A sandbox that builds infrastructure in ANOTHER account (dc35's operator box is the first)
# assumes a role there. IAM needs both halves: the target role's trust policy naming this
# sandbox role, and this identity-based grant. The grant is to the exact ARNs the profile
# listed and nothing else; the region deny above already exempts sts, and the SCP keeps
# sts:AssumeRole for the same reason the IMDS fence needs it (pkg/scp). Rendered only when
# the list is non-empty, so every profile without the knob is byte-identical to v1.11.0.
resource "aws_iam_role_policy" "ec2spot_assume_roles" {
  count = (local.create_instance_role && length(var.assume_role_arns) > 0) ? 1 : 0
  name  = "${var.resource_prefix}-${var.sandbox_id}-assume-roles"
  role  = aws_iam_role.ec2spot_ssm[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "AssumeNamedRolesElsewhere"
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = var.assume_role_arns
      }
    ]
  })
}
