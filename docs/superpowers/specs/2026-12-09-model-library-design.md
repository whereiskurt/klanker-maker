# Model library: an S3 archive of Hugging Face models for GPU sandboxes

Status: design, 2026-12-09. Builds on PR #169 (`gpu-heretic-4x`, `km-serve`) and
PR #170 (`gpu-launcher-account` v1.1.0, the `mgmt-use2` link).

## Intent

The operator works with a handful (about 5) of abliterated models: Pliny's,
orcarouter's, their own Heretic outputs. Those models disappear: repos get
taken down, gated, or rewritten in place under the same id. The operator
wants every model they care about copied once into S3 they own, so it can
never vanish and a sandbox always gets exactly the bytes that were vetted.
Second, boxes should come up faster from in-region S3 than from Hugging Face.

The operator usually has a box up while working, so mirroring may run on a
box. Usage is light: mostly us-east-1, us-east-2 only when us-east-1 GPU
capacity is out.

## Goals

1. **One command adds a model**: `km models add <hf-repo>` from the
   operator's laptop. It pins the repo at a Hugging Face commit, copies every
   weight/config/tokenizer/template file to the library, and verifies each
   file's SHA-256 against the checksum Hugging Face publishes for it.
2. **The library outlives installs and cannot be silently changed**: a
   dedicated, versioned bucket that `km uninit` / `km unbootstrap` do not
   delete, and that sandboxes cannot write to directly.
3. **Boxes serve from the library**: `km-serve <name-or-repo>` resolves the
   library first and falls back to Hugging Face only when the model is not in
   it. Files are re-verified against the manifest on the box.
4. **us-east-2 boxes use it too**: a box launched through a capacity link
   (`mgmt-use2`) reads the us-east-1 library cross-account and cross-region.
5. **Replication is a later switch, not a redesign**: naming, layout and the
   resolver are written so a us-east-2 replica can be added without changing
   any of them.

## Non-goals

- Replication to us-east-2 now (decided: start with us-east-1 only; at ~5
  models and rare failover, a cross-region pull at ~$0.02/GB is cheaper than a
  standing replica).
- An S3 VPC gateway endpoint. Sandboxes sit in public subnets, where S3 to EC2
  in-region is already free; the endpoint only saves money behind a NAT.
- Decrypting the home SOPS bundle on linked (us-east-2) boxes. With the
  library, a box no longer needs `HF_TOKEN` to get a model; the token is
  needed only where mirroring runs, which is a home-account box.
- GGUF, MLX or any format vLLM does not load. The mirror takes safetensors,
  configs, tokenizer files and chat templates only.
- A web UI or catalog service.
- The other `base/gpu/serve` profiles. Only Heretic's `km-serve` reads the library.

## Anti-goals (would make this a failure even if it works)

- A sandbox, including a compromised agent on an abliterated-model box, able
  to overwrite or poison a model already in the library.
- `km uninit` or `km unbootstrap` deleting the library.
- A model served from the library whose bytes differ from what Hugging Face
  published at the pinned commit, without anything saying so.
- Mirroring that needs the full model on local disk (55GB on a box that may
  be serving another model).

## Decided

| Decision | Choice |
|---|---|
| Where it lives | A new bucket in the home account, us-east-1, separate from the artifacts bucket |
| Regions | us-east-1 only; replication added later |
| How a model gets in | `km models add <hf-repo>` on the laptop, executed on a running home-account sandbox over SSM (option 1 of 3) |
| Token | `HF_TOKEN` from the mirroring box's SOPS bundle via `km-env exec --only HF_TOKEN`; required for gated repos only |
| Formats | safetensors + configs/tokenizer/templates; never `.gguf`, `.bin`, `.pth`, `original/*` |
| Which boxes | Every home-account sandbox gets read + `incoming/` write. No opt-in profile field (operator, 2026-12-09). Poisoning is still blocked: only the operator's checksum check promotes `incoming/` to `models/` |
| Version moves | The first `km models add` of a repo sets `current`. Re-adding at a newer commit stores it but leaves `current` alone; `--set-current` or `km models use <name> <commit>` switches it (operator, 2026-12-09) |

## Design

### Bucket

`{prefix}-models-{account-id}-{region-label}` (here `km-models-052251888500-use1`) in the home region. The region label is in the name so a later replica is `...-use2` with nothing renamed. *(My call.)* Provisioned by
a new Terraform module (`infra/modules/model-library/v1.0.0`) applied by
`km init` only in the install's home region (a new `regionalModules()` entry gated to it; `make build` must precede
`km init`, see `project_make_build_precedes_km_init`).

- Versioning on, SSE-S3, public access blocked, `BucketOwnerEnforced`.
- `lifecycle { prevent_destroy = true }` and excluded from `km uninit`
  (precedent: `ses-shared-rule-set`, `sandbox-secrets-key`). `km uninit`
  prints that the library was kept and how to delete it deliberately.
- Noncurrent versions expire after 30 days (an accidental re-mirror is
  recoverable for a month, storage does not grow forever).
- The name is a contract shared by the module, the Go side and the box-side
  resolver. Pin it with a test, as `TestSqsInboundDLQModule_EveryDLQNameHelperHasAQueueResource`
  does for DLQ names.

### Layout

```
models/<owner>--<name>/<commit-sha>/<file>          the files, at a pinned commit
models/<owner>--<name>/<commit-sha>/km-manifest.json  per-file sha256 + size + source
models/<owner>--<name>/current                      text: the commit-sha km-serve uses
incoming/<owner>--<name>/<commit-sha>/...           where a box uploads; never served
```

`km-manifest.json`: `{repo, commit, mirrored_at, files: [{path, size, sha256, git_sha1?}]}`,
written by the operator CLI from Hugging Face's API (`/api/models/<repo>/revision/<commit>?blobs=true`),
never by the box.

**Two kinds of file, two verification paths** *(my call)*. The API returns a
sha256 only for LFS files (the weights). Small files (`config.json`, tokenizer
files, `chat_template.jinja`) get only their git blob SHA-1. A chat template
is a real way to change a model's behaviour, so small files never pass through
a box: the operator CLI downloads each one from Hugging Face itself, checks its
git blob SHA-1 (`sha1("blob <len>\0" + content)`), writes it straight to
`models/`, and records its sha256 in the manifest for the box-side check. Only
LFS files go through `incoming/`.

### Trust model: boxes write `incoming/`, the operator promotes

A box can write only `incoming/`. `km models add` then, with the operator's
own credentials:

1. checks each uploaded object's SHA-256 against the manifest it built from
   the Hugging Face API **without downloading the object**, using S3's stored
   checksum (the box uploads with `--checksum-algorithm SHA256`; for objects
   up to 5GB, a single `PutObject` stores the full-object SHA-256, which
   `HeadObject` with `ChecksumMode=ENABLED` returns). Hugging Face shards are
   normally under 5GB. For a file over 5GB the builder must choose between
   multipart composite checksums (compare per-part) and hashing on the box
   then re-verifying on serve; see "Left to the builder";
2. server-side copies `incoming/...` to `models/...` (`CopyObject`, no data
   through the laptop), writes `km-manifest.json`, and deletes the `incoming/`
   objects;
3. writes `current` only on the first add of that repo, or with
   `--set-current`. Otherwise it prints that the new commit is stored and how
   to switch to it.

This is what stops a sandbox from poisoning the library: it can stage bytes,
but only the operator's checksum check promotes them, and the checksums come
from Hugging Face, not from the box.

### `km models` (operator CLI)

- `km models add <hf-repo> [--revision <sha|branch>] [--on <sandbox>] [--name <alias>]`
  1. Resolve the commit (default: the repo's current `main` commit) and file
     list + sizes + sha256 from the Hugging Face API, with the filter above.
     Print repo, commit, file count, total size, gated or not. Refuse if the
     filtered set has no safetensors.
  2. Pick the box: `--on`, else the single running home-account sandbox, else
     error listing candidates. A linked-account box cannot write the library
     and is rejected.
  3. Send the box a script over SSM (the base64 + `bash` pattern; SSM runs
     `dash`, see `project_ssm_send_command_runs_dash`) that, per file:
     `hf download <repo> <file> --revision <commit> --local-dir <tmp>` →
     verify sha256 locally → `aws s3 cp --checksum-algorithm SHA256` to
     `incoming/` → delete the local file. One file on disk at a time.
     `HF_TOKEN` via `km-env exec --only HF_TOKEN` when the box has a bundle.
     Long jobs are detached with `setsid` and a `.rc` sentinel, polled by the
     CLI with progress.
  4. Promote as above. Print the library path and the `km-serve` name.
- `km models list` — name, repo, `current` commit, other stored commits, size, mirrored date.
- `km models use <name> <commit>` — point `current` at a stored commit.
- `km models show <name>` — the manifest.
- `km models rm <name> [--revision <sha>]` — deletes the prefix (versions
  remain until noncurrent expiry); confirmation or `--yes`.

Name: `<owner>--<name>` by default (the same slug km-serve already uses for
`/data/hf/models/`), or `--name` for a short alias stored alongside.

### Box side: `km-serve` reads the library first

`km-serve <arg>` where `<arg>` is a library name, an `owner/name` repo, or a
local path:

1. If `s3://{library}/models/<slug>/current` exists, sync that commit's files
   to `/data/hf/models/<slug>` (skip files already present with a matching
   size and sha256), then verify every file's sha256 against
   `km-manifest.json`. Any mismatch is a hard error naming the file.
2. Otherwise fall back to the Hugging Face download it does today, with a
   line saying the model is not in the library and how to add it.

The library bucket name reaches the box through `/etc/profile.d/km-identity.sh`
or `/etc/km/` (the builder picks; it must be readable by the vllm.service
`ExecStartPre` fetch, which has no login shell).

`km-serve --library` lists library models from the box.

### IAM

- **Home sandboxes** (`ec2spot`, new immutable version v1.11.0, pin moved at
  all three tracking sites): `s3:GetObject` + `s3:ListBucket` on the library;
  `s3:PutObject` on `incoming/*` only. No `DeleteObject` anywhere. Granted to
  every home sandbox, unconditionally (decided above).
- The existing `s3:GetObject` on `{artifacts}/models/*` in ec2spot v1.8.0+
  stays: the `gpu-qwen38-oblit-*` profiles' `km-stage-model.sh` syncs from it.
  Moving those profiles onto the library is out of scope.
- **Linked boxes** (`mgmt-use2` box role): read-only. The library bucket
  policy gets a statement per link, written and removed by `km account
  register` / `km account rm` exactly like the existing artifacts grant
  (`artifactsGrantSid`), and the box role needs the matching identity grant:
  `gpu-launcher-account` v1.2.0 (on top of PR #170's v1.1.0; this branch is
  rebased onto #170 once it merges) with a `model_library_bucket_arn` input,
  added to BOTH the box role's policy and its permissions boundary. The
  boundary is the whole containment in an SCP-exempt account, and a grant
  missing from it is silently inert. *(My call.)* Cross-account reads need
  both sides.
- **Operator**: the existing operator policy's S3 grants on `{prefix}-*`
  buckets should cover it; verify, and add the library ARN if not.
- `km doctor`: library bucket exists and is versioned; no link grant wider
  than read; `incoming/` objects older than 24h (a failed add) reported.

### Replication later

Keep the bucket name region-agnostic in code paths: the resolver asks a
helper for "the library bucket for region R", which today always returns the
us-east-1 bucket. Adding a replica means the helper returns
`{prefix}-models-{account}-{region-label}` where one exists, plus the existing
`infra/modules/s3-replication` module. No layout or manifest change.

## Constraints

- Every Terraform change goes in a new immutable module version; never edit a
  released one in place.
- `km init` order: the library module must apply before anything that
  references its ARN (`project_km_init_applies_in_list_order_not_dependency_order`).
- Deploy: `make build` → `make build-lambdas` → `km init --dry-run=false`
  (new bucket + ec2spot IAM); existing boxes gain the read/incoming grant on
  `km destroy && km create`. Re-run `km account register` after `km init`.
- The current `heretic` box (`sb-3adb566c`) predates the grant; the first
  live `km models add` needs a recreated box.

## Left to the builder

- Files over 5GB: decided, no size limit. Files up to 5 GiB are verified by
  S3's stored checksum at promotion; larger files are verified by size at
  promotion and by sha256 on the box at serve time.
- Whether `hf download` of a single file per call is fast enough, or the box
  should download a small batch at a time (bounded disk).
- Exact SSM progress reporting.
- Where the box reads the bucket name from.
- The test list; at minimum: name contract, file filter, manifest build from
  a recorded Hugging Face API response, promotion refusing a checksum
  mismatch, `km-serve` choosing library over Hugging Face, and a hard error on
  a manifest mismatch on the box.

## Open: the first models

The operator will supply the first ~5 repos (including Pliny's abliterated
models). Check each for gating, size and the largest shard before mirroring.
