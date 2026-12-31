data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

# Cross-account capacity borrowing (Phase 126, REQ-126-LAUNCH). The launcher
# role ARNs are DERIVED from launch_accounts_json rather than threaded as a
# second list variable, so the trust list cannot drift from the link records.
# jsondecode() rejects an empty string, so the dormant default short-circuits
# to {} first — mirrors the ttl-handler module's identical block.
locals {
  launch_accounts                   = var.launch_accounts_json != "" ? jsondecode(var.launch_accounts_json) : {}
  launch_account_launcher_role_arns = [for name, link in local.launch_accounts : link.launcher_role_arn]
}

# ============================================================
# IAM role for the create-handler Lambda
# ============================================================

resource "aws_iam_role" "create_handler" {
  name = "${var.resource_prefix}-create-handler"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect    = "Allow"
        Principal = { Service = "lambda.amazonaws.com" }
        Action    = "sts:AssumeRole"
      }
    ]
  })

  tags = {
    "km:component" = "create-handler"
    "km:managed"   = "true"
  }
}

# Policy: CloudWatch Logs for Lambda execution logs
resource "aws_iam_role_policy" "cloudwatch_logs" {
  name = "${var.resource_prefix}-create-handler-cw-logs"
  role = aws_iam_role.create_handler.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = ["logs:*"]
        Resource = [
          "arn:aws:logs:*:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${var.resource_prefix}-*",
          "arn:aws:logs:*:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${var.resource_prefix}-*:*",
          "arn:aws:logs:*:${data.aws_caller_identity.current.account_id}:log-group:/${var.resource_prefix}/sandboxes/*",
          "arn:aws:logs:*:${data.aws_caller_identity.current.account_id}:log-group:/${var.resource_prefix}/sandboxes/*:*",
        ]
      },
      {
        # DescribeLogGroups requires wildcard resource
        Effect   = "Allow"
        Action   = ["logs:DescribeLogGroups"]
        Resource = "*"
      }
    ]
  })
}

# Shared operator permissions module (14 policies — cloudwatch_logs stays inline above)
module "km_operator_policy" {
  source = "../../km-operator-policy/v1.0.0"

  role_id                   = aws_iam_role.create_handler.id
  resource_prefix           = var.resource_prefix
  artifact_bucket_arn       = var.artifact_bucket_arn
  state_bucket              = var.state_bucket
  dynamodb_table_name       = var.dynamodb_table_name
  dynamodb_budget_table_arn = var.dynamodb_budget_table_arn
  sandbox_table_name        = var.sandbox_table_name
  identities_table_name     = var.identities_table_name
  slack_threads_table_name  = var.slack_threads_table_name
  slack_channels_table_name = var.slack_channels_table_name
  capacity_table_name       = var.capacity_table_name
}

# Model library: km create HeadBuckets the library before telling a box about
# it (an export the box cannot honour takes vLLM down). HeadBucket needs
# s3:ListBucket on the bucket; without it every remote create would withhold the
# library. Bucket-level only — no object access. The resource covers this
# install's library buckets in every region (the primary and any
# model_library.replica_regions replica, {prefix}-models-{account}-{label}), so
# a remote create can HeadBucket the replica its launch region selects.
#
# s3:GetBucketPolicy: a LINKED launch is offered its region's library bucket
# only after km create reads that bucket's policy and finds the link's grant
# (the box role lives in another account). Without it the read is denied and
# the box falls back to the primary bucket — safe, but every linked box would
# read its weights cross-region. Bucket-level, read-only.
resource "aws_iam_role_policy" "model_library_head" {
  count = var.model_library_bucket != "" ? 1 : 0
  name  = "${var.resource_prefix}-create-handler-model-library"
  role  = aws_iam_role.create_handler.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "ModelLibraryHeadBucket"
        Effect   = "Allow"
        Action   = ["s3:ListBucket", "s3:GetBucketPolicy"]
        Resource = "arn:aws:s3:::${var.resource_prefix}-models-${data.aws_caller_identity.current.account_id}-*"
      }
    ]
  })
}

# ============================================================
# Lambda function: create-handler (container image, arm64)
# ============================================================

resource "aws_lambda_function" "create_handler" {
  function_name = "${var.resource_prefix}-create-handler"
  description   = "Provisions a new sandbox by running km create as a subprocess when a SandboxCreate EventBridge event is received"
  role          = aws_iam_role.create_handler.arn

  # Zip Lambda from local file — handler downloads km/terraform/terragrunt from S3 at cold start
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]

  # 15-minute timeout: cold start toolchain download + terraform init + apply
  timeout     = 900
  memory_size = 1536

  # 10GB ephemeral storage: toolchain binaries (~250MB) + terraform provider download (~500MB)
  ephemeral_storage {
    size = 10240
  }

  # Encrypt env vars under the IAM-delegating platform CMK (var.kms_key_arn) so the
  # role's identity kms:Decrypt (the create-handler role already holds kms:* on *)
  # authorizes decryption directly — no role-pinned grant to orphan on role recreate.
  # null = aws/lambda managed-key default when unset.
  kms_key_arn = var.kms_key_arn != "" ? var.kms_key_arn : null

  environment {
    variables = {
      KM_ARTIFACTS_BUCKET = var.artifact_bucket_name
      KM_EMAIL_DOMAIN     = var.email_domain
      KM_OPERATOR_EMAIL   = var.operator_email
      KM_STATE_BUCKET     = var.state_bucket
      KM_STATE_PREFIX     = var.state_prefix
      KM_REGION_LABEL     = var.region_label
      KM_RESOURCE_PREFIX  = var.resource_prefix
      KM_TOOLCHAIN_DIR    = "/tmp/toolchain"
      # Handler reads KM_SANDBOX_TABLE_NAME and KM_IDENTITIES_TABLE
      # (cmd/create-handler/main.go:103-115). The previous SANDBOX_TABLE_NAME
      # name didn't match what the binary looked up, so the handler fell back
      # to its hardcoded km-sandboxes default — broken on any non-default
      # resource_prefix install.
      KM_SANDBOX_TABLE_NAME = var.sandbox_table_name
      KM_IDENTITIES_TABLE   = var.identities_table_name

      # Model library: create compiles the ec2spot grant + identity export from
      # this, after a HeadBucket (aws_iam_role_policy.model_library_head) confirms it exists.
      KM_MODEL_LIBRARY_BUCKET = var.model_library_bucket
    }
  }

  tags = {
    "km:component" = "create-handler"
    "km:managed"   = "true"
  }

  # Replace Lambda if role is replaced — Lambda env-var KMS grants bind to role unique-ID
  lifecycle {
    replace_triggered_by = [aws_iam_role.create_handler]
  }
}

# CloudWatch Log Group for Lambda logs
resource "aws_cloudwatch_log_group" "create_handler" {
  name              = "/aws/lambda/${var.resource_prefix}-create-handler"
  retention_in_days = 30

  tags = {
    "km:component" = "create-handler"
    "km:managed"   = "true"
  }
}

# ============================================================
# EventBridge rule: route SandboxCreate events to create-handler Lambda
# ============================================================

resource "aws_cloudwatch_event_rule" "sandbox_create" {
  name        = "${var.resource_prefix}-sandbox-create"
  description = "Routes SandboxCreate events to the create-handler Lambda for sandbox provisioning"

  event_pattern = jsonencode({
    source      = ["km.sandbox"]
    detail-type = ["SandboxCreate"]
  })

  tags = {
    "km:component" = "create-handler"
    "km:managed"   = "true"
  }
}

resource "aws_cloudwatch_event_target" "create_to_lambda" {
  rule      = aws_cloudwatch_event_rule.sandbox_create.name
  target_id = "${var.resource_prefix}-create-handler"
  arn       = aws_lambda_function.create_handler.arn

  # CRITICAL: 0 retries — sandbox creation is NOT idempotent. A retry after partial
  # completion would attempt to re-provision an already-partially-created sandbox.
  retry_policy {
    maximum_retry_attempts       = 0
    maximum_event_age_in_seconds = 60
  }
}

# Lambda permission: allow EventBridge Events to invoke the create-handler Lambda
resource "aws_lambda_permission" "eventbridge_events" {
  statement_id  = "AllowEventBridgeEventsInvoke"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.create_handler.function_name
  principal     = "events.amazonaws.com"
  source_arn    = aws_cloudwatch_event_rule.sandbox_create.arn
}

# ============================================================
# moved {} blocks — record extraction of 14 policies into km-operator-policy/v1.0.0
# cloudwatch_logs has NO moved block — it was NOT extracted (stays inline above)
# ============================================================

moved {
  from = aws_iam_role_policy.s3_artifacts
  to   = module.km_operator_policy.aws_iam_role_policy.s3_artifacts
}

moved {
  from = aws_iam_role_policy.dynamodb
  to   = module.km_operator_policy.aws_iam_role_policy.dynamodb
}

moved {
  from = aws_iam_role_policy.dynamodb_sandboxes
  to   = module.km_operator_policy.aws_iam_role_policy.dynamodb_sandboxes
}

moved {
  from = aws_iam_role_policy.terraform_state
  to   = module.km_operator_policy.aws_iam_role_policy.terraform_state
}

moved {
  from = aws_iam_role_policy.ec2_provisioning
  to   = module.km_operator_policy.aws_iam_role_policy.ec2_provisioning
}

moved {
  from = aws_iam_role_policy.iam_sandbox
  to   = module.km_operator_policy.aws_iam_role_policy.iam_sandbox
}

moved {
  from = aws_iam_role_policy.ecs_provisioning
  to   = module.km_operator_policy.aws_iam_role_policy.ecs_provisioning
}

moved {
  from = aws_iam_role_policy.scheduler
  to   = module.km_operator_policy.aws_iam_role_policy.scheduler
}

moved {
  from = aws_iam_role_policy.ssm
  to   = module.km_operator_policy.aws_iam_role_policy.ssm
}

moved {
  from = aws_iam_role_policy.ssm_send_command
  to   = module.km_operator_policy.aws_iam_role_policy.ssm_send_command
}

moved {
  from = aws_iam_role_policy.ses_send
  to   = module.km_operator_policy.aws_iam_role_policy.ses_send
}

moved {
  from = aws_iam_role_policy.lambda_budget
  to   = module.km_operator_policy.aws_iam_role_policy.lambda_budget
}

moved {
  from = aws_iam_role_policy.kms
  to   = module.km_operator_policy.aws_iam_role_policy.kms
}

moved {
  from = aws_iam_role_policy.sqs_slack_inbound
  to   = module.km_operator_policy.aws_iam_role_policy.sqs_slack_inbound
}

# ============================================================
# Cross-account capacity borrowing (Phase 126, REQ-126-LAUNCH)
# ============================================================

# Policy: assume the launcher role in a linked account so a REMOTE create can
# provision a sandbox there. Cross-account assume needs BOTH sides — account B's
# launcher trust policy names this role (written by `km account add`), and this
# grant is the account-A half. Phase 126 shipped the ttl-handler half
# (REQ-126-TEARDOWN) but not this one, so every remote cross-account create
# failed with:
#
#   AccessDenied: User: arn:aws:sts::<A>:assumed-role/<prefix>-create-handler/...
#   is not authorized to perform: sts:AssumeRole on resource:
#   arn:aws:iam::<B>:role/<prefix>-gpu-launcher
#
# Scoped to the specific launcher role ARNs derived from launch_accounts_json —
# never a wildcard resource (T-126-43: Elevation of Privilege). Gated: emits NO
# statement at all when no links are configured, so a dormant install's policy
# surface is unchanged.
resource "aws_iam_role_policy" "launch_account_assume_role" {
  count = length(local.launch_account_launcher_role_arns) > 0 ? 1 : 0

  name = "${var.resource_prefix}-create-handler-launch-account-assume-role"
  role = aws_iam_role.create_handler.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "LaunchAccountAssumeRole"
        Effect   = "Allow"
        Action   = ["sts:AssumeRole"]
        Resource = local.launch_account_launcher_role_arns
      },
    ]
  })
}

# Policy: read + decrypt the per-link external-id SecureString parameters the
# create path needs in order to assume the launcher role above. Scoped to the
# launch-accounts parameter path prefix, not the whole parameter store. The KMS
# grant mirrors the ttl-handler's identical block: these SecureStrings are
# written by `km account register` with no explicit KeyId (the default
# alias/aws/ssm managed key), so the grant is scoped to "any key SSM used" via
# the kms:ViaService condition rather than a specific key ARN. Gated identically
# to the assume-role policy above.
resource "aws_iam_role_policy" "launch_account_external_id" {
  count = length(local.launch_account_launcher_role_arns) > 0 ? 1 : 0

  name = "${var.resource_prefix}-create-handler-launch-account-external-id"
  role = aws_iam_role.create_handler.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "SSMReadLaunchAccountExternalID"
        Effect = "Allow"
        Action = ["ssm:GetParameter"]
        Resource = [
          "arn:aws:ssm:*:${data.aws_caller_identity.current.account_id}:parameter/${var.resource_prefix}/launch-accounts/*",
        ]
      },
      {
        Sid      = "KMSDecryptLaunchAccountExternalID"
        Effect   = "Allow"
        Action   = ["kms:Decrypt"]
        Resource = ["arn:aws:kms:*:${data.aws_caller_identity.current.account_id}:key/*"]
        Condition = {
          StringEquals = {
            "kms:ViaService" = "ssm.${data.aws_region.current.name}.amazonaws.com"
          }
        }
      },
    ]
  })
}
