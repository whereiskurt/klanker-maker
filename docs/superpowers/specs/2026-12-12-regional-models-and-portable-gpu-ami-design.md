# Regional model copies and a region-portable GPU AMI — design

Date: 2026-12-12. Status: approved in conversation; for planning.

## Intent

When us-east-1 is out of GPU capacity the operator launches through a capacity link in another
region (today `mgmt-use2`, us-east-2). Two things make that harder than a home launch:

1. **The AMI is region-specific.** GPU profiles pin a raw Deep Learning AMI id
   (`profiles/base/gpu/serve.yaml`: `ami-0a9d213b92dabc044`, us-east-1 only), so every region needs
   its own leaf profile with a hand-resolved id (`gpu-heretic-4x-use2.yaml` carries `ami-05d706127ee244432`).
2. **The models are in one region.** The model library is one bucket, `{prefix}-models-{account}-use1`.
   A box elsewhere reads it cross-region (slow, billed transfer), and a linked box can only ever read
   that bucket, because its grants name the primary bucket's ARN.

The operator wants their handful of models (about five, ~55 GB each) **already waiting** in every
region they can launch in, so a box in us-east-2 serves as quickly as one in us-east-1, and wants one
GPU profile to work in any region.

## Goals

- A `dlami-ubuntu-24.04` AMI slug that resolves the newest Deep Learning Base OSS Nvidia Driver GPU AMI
  (Ubuntu 24.04) in whatever region the box launches, through the same credentials as the launch
  (the link's launcher role for a linked launch). GPU fragments and leaves use the slug, not a raw id.
- A regional copy of the model library in every **library region**: the regions of the configured
  capacity links, plus any `model_library.replica_regions` entries, minus the primary's region.
- `km models region add <region>` creates a regional bucket; `km models sync [--region R]` copies
  missing or stale models to regional buckets; `km models add` copies a newly added model to every
  existing regional bucket after promoting it to the primary.
- Linked boxes read the regional bucket in their own region when it exists and the link is granted.
- `km doctor` reports per region which models are missing or out of date.

## Non-goals

- S3 Cross-Region Replication. Copies are explicit and visible (decided: no replication role, no
  batch backfill job, progress shown per file).
- Regional buckets in the target (link) account. Every bucket stays in the home account; links read
  cross-account through bucket policy, exactly as they read the primary today.
- Making `km init` multi-region. Regional buckets are applied outside `km init`, like `km account add`.
- A second home region / second install. Out of scope.
- Changing how models enter the library (`km models add`'s box download, verification, promotion).

## Anti-goals

- A box must never be told about a bucket it cannot read: the existing R10 gate (HeadBucket + link
  module version) keeps applying, per bucket.
- A regional copy that differs from the primary must never be served as if it matched. `km-serve`
  already re-hashes every file against the manifest and fails closed; a sync must copy the manifest
  and `current` pointer **last**, after every file it names, so a half-synced model is never selected.
- No widening: a link's box gains read on regional buckets only (GetObject/ListBucket), never write.
- The dormant case stays byte-identical: no links, no `replica_regions` ⇒ no regional bucket, no new
  calls, launches and renders unchanged.

## Decisions

### Portable AMI

- `dlami-ubuntu-24.04` is a profile-level slug **resolved in Go at create time**, not in the module:
  `km create` (local, and the create-handler's `km` subprocess for `--remote`) calls
  `DescribeImages` (owner `amazon`, name `Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)*`,
  state available, newest `CreationDate`) **in the launch region with the launch's credentials**
  (the link's assumed-role config for a linked launch, already built for the capacity check) and
  passes the raw id to the module as today. No ec2spot module bump. *(Builder-check: resolving in the
  module would leave the compiler's block-device-mapping rotation and OS inference blind to the image.)*
- The same launch-scoped config is used for the existing block-device-mapping lookup of a raw AMI id,
  which today runs with home credentials in the home region and fails for any linked or cross-region
  launch (`InvalidAMIID.NotFound` warning seen live 2026-12-11, then defaulting to `/dev/sdf`).
- OS family: the slug is Ubuntu wherever the compiler or validator infers OS family from
  `spec.runtime.ami` (userdata OS branch, desktop validation, `km validate` slug list, JSON schema).
  The builder finds every such site; a missed one renders Amazon Linux bootstrap on an Ubuntu box.
- `profiles/base/gpu/serve.yaml` (and any other GPU fragment with a raw DLAMI id) switches to the slug;
  region leaves drop their `ami:` line. Raw ids keep working unchanged.
- Newest-AMI drift is accepted (decided): two launches a month apart may get different driver builds.
  `km create` prints the resolved id.
- The gpu-launcher role already allows `ec2:Describe*`; the home SSO/create-handler roles already
  describe images.

### Library regions and bucket naming

- Library regions = distinct `region` of every `launch_accounts` entry ∪ `model_library.replica_regions`,
  minus the primary bucket's region. One function computes it (`config`), used by every caller,
  including `GetModelLibraryBucketForRegion`, so a home launch in a link's region also reads that
  region's bucket. The create-handler's `km` subprocess reads the same `km-config.yaml` (links with
  their recorded module version), so remote and local creates choose alike.
- Regional bucket name: `{prefix}-models-{application-account}-{regionlabel}` (the existing
  `GetModelLibraryBucketForRegion` scheme).
- `km models region add <region>` applies `infra/modules/model-library` (same module, same settings:
  versioned, SSE, public-access block, ownership, lifecycle) against `<region>` through a terragrunt
  unit generated outside `infra/live/<label>` (pattern: `km account add`'s `~/.km/account-links/`
  units), state in the home state bucket under `{tf_state_prefix}/{label}/model-library/`, home lock
  table, applied with the operator's home credentials (the SSO roles are exempt from the SCP's region
  lock, verified in `pkg/scp`). Idempotent; `--dry-run` defaults true like `km account add`.
  No `region rm` (the module sets `prevent_destroy`; removing a region is a manual, documented step).
- `km account register` (and re-register) also writes the link's read grant into the bucket policy of
  the regional bucket in the link's region, when that bucket exists; `km models region add` writes it
  for every already-registered link in that region. `km account rm` removes it. Same Sid scheme
  (`modelLibraryGrantSid`), same read-only pair.

### Link box role

- New immutable `gpu-launcher-account/v1.3.0`: the box role's model-library statements and its
  permissions boundary take a **list** of bucket ARNs (primary + the regional bucket in the link's
  region). Links on v1.2.0 keep reading the primary only; `km account add --force` upgrades a link,
  and the link record's `gpu_launcher_module_version` says which a link has.
- The create-time choice (`modelLibraryBucketForLaunch`): a linked launch uses the regional bucket
  in its region when the link records ≥ v1.3.0 **and** the bucket passes HeadBucket; otherwise the
  primary (today's behaviour; the info line stays, worded for links below v1.3.0).
- v1.3.0 changes only policy documents (same resource addresses, in-place update; the module test
  asserts no replace). Rollout per link: `km account add <link> --force` while the link has no running
  boxes, then `km account register` (grant on the regional bucket).

### Copying

- Sync is S3 server-side copy from the primary to the regional bucket (cross-region CopyObject /
  UploadPartCopy, which S3 supports), reusing the 8-wide, ETag-conditioned multipart copier the
  promotion step already has. Runs from the laptop with home credentials; no box involved.
- Unit of sync = one model revision: every file in its manifest, then the manifest, then the model's
  `current` pointer. Every copy records the source object's ETag in user metadata
  (`km-source-etag`; `MetadataDirective: REPLACE` on CopyObject, `Metadata` on CreateMultipartUpload).
  A destination object with the same size and `km-source-etag` equal to the source's current ETag is
  skipped (one HeadObject each), so a re-run resumes and a changed source is recopied. Correctness of
  served bytes still rests on `km-serve`'s manifest re-hash.
- `km models add` syncs the new revision to every existing regional bucket after setting `current` in
  the primary. A regional failure is a warning naming `km models sync --region R` (exit 0: the primary
  is complete and usable); doctor reports the region as stale until fixed.
- `km models sync` with no flags syncs every model to every library region; `--region` and a model
  argument narrow it. Ctrl-C stops cleanly (no pointer written for an incomplete revision).
- Deletion (`km models rm`) removes the model from every regional bucket **before** the primary, so a
  failure leaves the primary listing it and `km models rm` can be re-run. `km models sync` reports
  models present in a region but absent from the primary, and removes them only with `--prune`.

### Doctor

- Model Library group gains: each library region has a bucket (WARN naming `km models region add`),
  each regional bucket's `current` pointers match the primary's (WARN naming `km models sync`), and
  each link in a region with a bucket has the regional grant (WARN naming `km account register`).

## Deploy surface

- `make build` for the commands, config, doctor, and register changes.
- `make build-lambdas` + `km init --dry-run=false` for the create-handler's toolchain (remote creates
  resolve the slug and pick regional buckets).
- `km account add <link> --force` per link to move it to gpu-launcher-account v1.3.0.
- `km models region add us-east-2` then `km models sync` for the live install.

## Left to the builder

- Exact command help text, flag names beyond those above, progress formatting.
- Where the regional terragrunt unit is written and how its region.hcl is synthesized.
- Whether `km models add`'s regional copy runs concurrently across regions.
- Whether the DLAMI resolution is cached per (region, account) within one create.
- Test seams, following the existing `modelsFakeS3` / `SSMSendAPI` patterns.
