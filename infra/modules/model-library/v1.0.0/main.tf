# S3 model library: archive of Hugging Face models, one bucket per install.
# Versioned, SSE-S3, private, BucketOwnerEnforced; never destroyed by Terraform
# (prevent_destroy) nor by km uninit. Gated on bucket_name so an empty name
# creates nothing.

locals {
  enabled = var.bucket_name != ""
}

resource "aws_s3_bucket" "models" {
  count  = local.enabled ? 1 : 0
  bucket = var.bucket_name
  tags   = var.tags

  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_s3_bucket_versioning" "models" {
  count  = local.enabled ? 1 : 0
  bucket = aws_s3_bucket.models[0].id

  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "models" {
  count  = local.enabled ? 1 : 0
  bucket = aws_s3_bucket.models[0].id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_public_access_block" "models" {
  count  = local.enabled ? 1 : 0
  bucket = aws_s3_bucket.models[0].id

  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_ownership_controls" "models" {
  count  = local.enabled ? 1 : 0
  bucket = aws_s3_bucket.models[0].id

  rule {
    object_ownership = "BucketOwnerEnforced"
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "models" {
  count  = local.enabled ? 1 : 0
  bucket = aws_s3_bucket.models[0].id

  # Versioning must be on before the noncurrent rule is accepted.
  depends_on = [aws_s3_bucket_versioning.models]

  rule {
    id     = "expire-noncurrent-versions"
    status = "Enabled"

    filter {}

    noncurrent_version_expiration {
      noncurrent_days = 30
    }

    abort_incomplete_multipart_upload {
      days_after_initiation = 7
    }
  }

  # incoming/ is a staging area (box-writable). An add promotes and empties it
  # within hours; anything a week old is a failed add or a box writing junk.
  rule {
    id     = "expire-stale-incoming"
    status = "Enabled"

    filter {
      prefix = "incoming/"
    }

    expiration {
      days = 7
    }
  }
}
