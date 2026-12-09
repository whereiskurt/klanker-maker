locals {
  repo_root = dirname(find_in_parent_folders("CLAUDE.md"))
  site_vars = read_terragrunt_config("${local.repo_root}/infra/live/site.hcl")

  # Region from region.hcl in the parent directory (e.g., infra/live/use1/region.hcl)
  region_config = read_terragrunt_config("${get_terragrunt_dir()}/../region.hcl")
  region_label  = local.region_config.locals.region_label
  region_full   = local.region_config.locals.region_full
  account_id    = get_aws_account_id()
}

include "root" {
  path = find_in_parent_folders("root.hcl")
}

remote_state {
  backend = "s3"

  generate = {
    path      = "backend.tf"
    if_exists = "overwrite_terragrunt"
  }

  config = {
    bucket         = local.site_vars.locals.backend.bucket
    key            = "${local.site_vars.locals.site.tf_state_prefix}/${local.region_label}/create-handler/terraform.tfstate"
    region         = local.site_vars.locals.backend.region
    encrypt        = local.site_vars.locals.backend.encrypt
    dynamodb_table = local.site_vars.locals.backend.dynamodb_table
  }
}

terraform {
  # Use // so Terragrunt copies infra/modules/ into the cache (not just create-handler/v1.0.0),
  # making the sibling km-operator-policy/v1.0.0/ module resolvable via the relative path
  # "../../km-operator-policy/v1.0.0" in create-handler/v1.0.0/main.tf.
  source = "${local.repo_root}/infra/modules//create-handler/v1.0.0"
}

inputs = {
  lambda_zip_path      = "${local.repo_root}/build/create-handler.zip"
  artifact_bucket_name = get_env("KM_ARTIFACTS_BUCKET", "")
  model_library_bucket = get_env("KM_MODEL_LIBRARY_BUCKET", "")

  # Phase 126 (REQ-126-LAUNCH): grants sts:AssumeRole on each registered link's
  # launcher role so a REMOTE create can provision into the linked account.
  # Mirrors the ttl-handler unit's identical line. Empty = dormant, no grant.
  launch_accounts_json = get_env("KM_LAUNCH_ACCOUNTS", "")

  artifact_bucket_arn  = "arn:aws:s3:::${get_env("KM_ARTIFACTS_BUCKET", "")}"
  email_domain         = "${local.site_vars.locals.site.email_subdomain}.${local.site_vars.locals.site.domain}"
  operator_email       = get_env("KM_OPERATOR_EMAIL", "")
  state_bucket         = local.site_vars.locals.backend.bucket
  state_prefix         = local.site_vars.locals.site.tf_state_prefix
  region_label         = local.region_label
  dynamodb_table_name  = local.site_vars.locals.backend.dynamodb_table
  # DynamoDB budget table ARN — derived from site.label to support custom prefixes
  dynamodb_budget_table_arn = "arn:aws:dynamodb:${local.region_full}:${local.account_id}:table/${local.site_vars.locals.site.label}-budgets"
  # email_create_handler_arn — set after deploying the email-create-handler Lambda (22-02)
  email_create_handler_arn = get_env("KM_EMAIL_CREATE_HANDLER_ARN", "")
  resource_prefix          = local.site_vars.locals.site.label
  sandbox_table_name       = "${local.site_vars.locals.site.label}-sandboxes"
  identities_table_name    = "${local.site_vars.locals.site.label}-identities"
  kms_key_arn              = get_env("KM_PLATFORM_KMS_KEY_ARN", "")

  # Phase 91.6 — closes Phase 67-07 IAM gap. Without this grant, the
  # postReadyAnnouncement upsert into km-slack-threads silently fails with
  # AccessDeniedException and Sandbox Ready threads have no anchor row, so
  # user replies in them get blocked by the mention-only filter instead of
  # triggering the Phase 91.3 thread-bypass. Empty value disables the grant.
  slack_threads_table_name = "${local.site_vars.locals.site.label}-slack-threads"

  # Phase 104.3 — O(1) alias→channel_id lookup via km-slack-channels DDB table.
  # Static string (no dependency block) — the IAM grant needs only the table NAME,
  # not an ARN output, so a dependency on the slack-channels unit is not required
  # and would break km init --plan on fresh installs. Mirrors the slack_threads pattern.
  slack_channels_table_name = "${local.site_vars.locals.site.label}-slack-channels"

  # Phase 124.07 — Capacity store write-back grant for the create-handler Lambda subprocess.
  # Derives {label}-capacity (same formula as GetCapacityTableName() in internal/app/config/config.go
  # and the dynamodb-capacity live unit's table_name). Static string — no dependency block
  # needed; the IAM grant requires only the table name, not an ARN output.
  capacity_table_name = "${local.site_vars.locals.site.label}-capacity"
}
