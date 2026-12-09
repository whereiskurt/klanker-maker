# model-library v1.0.0

Single S3 bucket archiving Hugging Face models for an install.

- Name: `{prefix}-models-{application-account-id}-{region-label}` (passed as `bucket_name`; empty creates nothing).
- Versioning on, SSE-S3, public access fully blocked, `BucketOwnerEnforced`.
- Noncurrent versions expire after 30 days; incomplete multipart uploads after 7.
- `prevent_destroy = true`; `km uninit` skips this module. To delete deliberately, empty all versions and delete markers, then `aws s3 rb`.
- Applied in the install's primary region only.
