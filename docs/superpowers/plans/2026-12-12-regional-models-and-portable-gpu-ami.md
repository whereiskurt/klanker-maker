# Regional Model Copies and a Region-Portable GPU AMI Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One GPU profile launches in any region (a `dlami-ubuntu-24.04` slug resolved at create time), and every region a box can launch in holds a copy of the model library that its boxes, linked or home, read.

**Architecture:**
- **Slug resolution.** It happens in Go in `km create`, against the launch's own AWS config (the link's assumed role for a linked launch). The raw id flows on unchanged, so the compiler, the BDM rotation and the ec2spot module see what they see today.
- **Regional buckets.** They live in the home account. `km models region add` creates each one through the existing `model-library` module in a terragrunt unit outside `infra/live`.
- **Copying.** `pkg/modellib` server-side copies revisions between buckets, with the source ETag recorded in metadata.
- **Link reads.** A new `gpu-launcher-account/v1.3.0` lets link boxes read the regional bucket in their region, and `km account register` writes the matching bucket-policy grant.

**Tech Stack:** Go (cobra, aws-sdk-go-v2 s3/ec2), Terraform/Terragrunt (pinned terragrunt v0.99.1), existing km test seams.

**Spec:** `docs/superpowers/specs/2026-12-12-regional-models-and-portable-gpu-ami-design.md`

## Global Constraints

- Dormant ⇒ byte-identical: with no `launch_accounts` and no `model_library.replica_regions`, no regional bucket is chosen, no new AWS call is made at create time, and every render is unchanged.
- Regional bucket name: `{prefix}-models-{application-account}-{regionlabel}`, the existing `GetModelLibraryBucketForRegion` scheme.
- Link box grants on any model-library bucket are read-only: `s3:GetObject` on `bucket/*` and `s3:ListBucket` on `bucket`. Grant Sid: `modelLibraryGrantSid(prefix, link)`.
- In a sync, the manifest and `current` pointer are written only after every file they name has been copied.
- Copy metadata key: `km-source-etag` (the source object's ETag, quotes included as S3 returns it).
- Slug `dlami-ubuntu-24.04` resolves to: owner `amazon`, name `Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)*`, state `available`, newest `CreationDate`.
- New module versions are new immutable directories; never edit `gpu-launcher-account/v1.2.0`.
- Real account ids never appear in docs or tests (use `111122223333` / `222233334444`).
- Commit by pathspec; never `git stash`; run package tests with `cd <pkg> && go test .`; check `go test`'s own exit status, not a pipe's.
- Known pre-existing failures that are NOT regressions: `TestBootstrapSCP*` (2), `TestCluster*` (3) in `internal/app/cmd`.

## Review Focus

1. **A linked launch whose link is still on v1.2.0, where a regional bucket exists in its region.** It must keep reading the primary. Choosing the regional bucket there means a box denied by its own boundary. (Task 6 test.)
2. **A re-run `km models sync` after Ctrl-C mid-file.** It must skip completed files, recopy the partial one, and write `current` only at the end. A pointer written early would point boxes at a half-copied model. (Task 3 test.)
3. **A slug profile reaching the compiler unresolved** (docker substrate, a forgotten call site). It must fail loudly, not hand an unknown slug to the module or render the Amazon Linux defaults. (Task 2 test.)
4. **A source object changed since the last sync** (same path, new ETag). It must be recopied, not skipped on size alone. (Task 3 test.)
5. **`km models region add` for the primary's own region, or a non-region string.** It must refuse with a clear error rather than creating a second bucket or a misnamed one. (Task 5 test.)

---

### Task 1: Library regions in config

**Files:**
- Modify: `internal/app/config/config.go` (near `GetModelLibraryBucketForRegion`, ~l.2070)
- Test: `internal/app/config/config_model_library_regions_test.go` (new)

**Interfaces:**
- Produces:
  - `func (c *Config) ModelLibraryRegions() []string` returns the sorted, deduplicated distinct `region` of every `LaunchAccounts` entry ∪ well-formed `ModelLibrary.ReplicaRegions`, minus the primary region (`GetRegionLabel()` comparison via `regionLabelOf`). It returns nil when `ApplicationAccountID == ""`.
  - `func (c *Config) GetModelLibraryRegionalBucket(region string) string` returns the bucket name for `region` (empty when region is primary or account unset).
  - `GetModelLibraryBucketForRegion(region)` now returns the regional bucket when `region ∈ ModelLibraryRegions()`.

- [ ] **Step 1: Write failing tests**
  - `TestModelLibraryRegions_UnionOfLinksAndReplicas`: links us-east-2 + us-east-1 (primary use1), replica_regions `[us-west-2, us-east-2, "use2"]` → `[us-east-2, us-west-2]`.
  - `TestModelLibraryRegions_DormantIsNil`: no links, no replicas → nil.
  - `TestGetModelLibraryBucketForRegion_LinkRegionSelectsRegional`: link in us-east-2, no replica_regions → `km-models-111122223333-use2`; us-east-1 → primary; us-west-2 (unlisted) → primary.
  - Existing replica_regions tests keep passing unchanged.
- [ ] **Step 2: Run** `cd internal/app/config && go test -run 'ModelLibrary' .`. Expect FAIL (undefined `ModelLibraryRegions`).
- [ ] **Step 3: Implement** the two methods. Rewrite `GetModelLibraryBucketForRegion` to consult `ModelLibraryRegions()`. Update the `ModelLibraryConfig.ReplicaRegions` doc comment, which currently says "km only SELECTS a replica … does not create or replicate it".
- [ ] **Step 4: Run** `cd internal/app/config && go test .`. Expect PASS.
- [ ] **Step 5: Commit**: `git add internal/app/config/config.go internal/app/config/config_model_library_regions_test.go && git commit -m "feat(config): model library regions = link regions ∪ replica_regions"`

### Task 2: `dlami-ubuntu-24.04` slug resolved at create time

**Files:**
- Create: `pkg/aws/ami_slug.go`, `pkg/aws/ami_slug_test.go`
- Modify: `internal/app/cmd/create.go`, both BDM sites (~l.1265 local, ~l.2982 remote). Add a resolution step before each, using `buildCapacityAWSConfig(ctx, awsCfg, launchTarget)` for both the resolution and the BDM `DescribeImages`.
- Modify: `pkg/compiler/service_hcl.go` (AMI slug emission ~l.983): error on an unresolved resolvable slug.
- Modify: `pkg/profile/schemas/*.json` (runtime.ami enum: add `dlami-ubuntu-24.04`); `pkg/profile/validate.go` desktop guard (~l.1069: treat the `dlami-ubuntu-` prefix as Ubuntu).
- Modify: `profiles/base/gpu/serve.yaml` (`ami: dlami-ubuntu-24.04`, comment replaced) and every profile under `profiles/` carrying a raw DLAMI id for a GPU leaf (`grep -rn 'ami-0a9d213b92dabc044\|ami-05d706127ee244432' profiles/`). Drop leaf `ami:` lines that only restated a region's DLAMI.
- Test: `internal/app/cmd/create_ami_slug_test.go` (new), `pkg/compiler/` test beside the service_hcl tests.

**Interfaces:**
- Produces:
  - `func IsResolvableAMISlug(s string) bool` is true only for `dlami-ubuntu-24.04`.
  - `func ResolveAMISlug(ctx context.Context, client EC2AMIAPI, slug string) (string, error)` uses the filters in Global Constraints and picks the newest by `CreationDate`. An empty result is an error naming the slug and the region-less hint "no image matched in this region". An error from the client is wrapped.
  - In `internal/app/cmd`: `func resolveProfileAMI(ctx context.Context, cfg aws.Config, p *profile.SandboxProfile, out io.Writer) error` is a no-op unless `IsResolvableAMISlug(p.Spec.Runtime.AMI)`. Otherwise it replaces it with the raw id and prints `  AMI: dlami-ubuntu-24.04 → ami-… (<region>)`. A var seam `NewAMIResolverEC2Func func(aws.Config) awspkg.EC2AMIAPI` is set in `TestMain` to a failing fake, like the other seams.

- [ ] **Step 1: Write failing tests**
  - `TestResolveAMISlug_PicksNewest`: fake returns 3 images with CreationDates → newest id; asserts the filters sent (owner `amazon`, the name pattern, state available).
  - `TestResolveAMISlug_NoImageIsError`: empty → error containing `dlami-ubuntu-24.04`.
  - `TestResolveProfileAMI_RawIDUntouched`: `ami-0123456789abcdef0` → unchanged, zero client calls.
  - `TestResolveProfileAMI_SlugReplaced`: slug → raw id; output line printed.
  - `TestCompile_UnresolvedResolvableSlugErrors` (compiler pkg): a profile with `ami: dlami-ubuntu-24.04` → compile error mentioning `resolved at km create`.
  - Schema test: a profile with `ami: dlami-ubuntu-24.04` validates through `ValidateSchema`. Desktop + slug yields no "not an Ubuntu slug" error.
- [ ] **Step 2: Run** `cd pkg/aws && go test -run AMISlug .`, `cd pkg/compiler && go test -run UnresolvedResolvableSlug .`, `cd internal/app/cmd && go test -run ResolveProfileAMI .`. Expect FAIL.
- [ ] **Step 3: Implement** the pieces above. Wire `resolveProfileAMI` immediately before each BDM block in `create.go` (local and remote). Both the resolver and `AMIBDMDeviceNames` take a client built from the launch-scoped config. A `buildCapacityAWSConfig` error aborts the create, as the capacity gate already does. The docker substrate path does not resolve; the compiler guard catches it.
- [ ] **Step 4: Run** the three package test commands, then `bash scripts/validate-all-profiles.sh`. Expect PASS, with every profile still validating.
- [ ] **Step 5: Commit** by pathspec: `feat(create): dlami-ubuntu-24.04 resolves per launch region; GPU profiles drop raw AMI ids`.

### Task 3: Revision replication in `pkg/modellib`

**Files:**
- Modify: `pkg/modellib/store.go`. Generalize `multipartCopy` to `(ctx, dst *Store, srcBucket, srcKey, dstKey string, size int64, etag *string, meta map[string]string)`; promotion keeps calling it with `dst == s`, `meta == nil`.
- Create: `pkg/modellib/replicate.go`, `pkg/modellib/replicate_test.go`

**Interfaces:**
- Consumes: `Store.Manifest`, `Store.Current`, `Store.ModelKey`, `Store.manifestKey`, `Store.currentKey`, `CopyPartSize`, `CopyPartConcurrency`.
- Produces:
  - `type ReplicateResult struct{ Copied, Skipped int; Bytes int64 }`
  - `func Replicate(ctx context.Context, src, dst *Store, slug, commit string, setCurrent bool, onFile func(n, total int, path string, skipped bool)) (ReplicateResult, error)`. It processes every manifest file: HeadObject on dst; skip when size matches and `Metadata["km-source-etag"]` equals src HeadObject's ETag; else copy. Objects ≤ `CopyPartSize` use CopyObject with `MetadataDirective: REPLACE` and `CopySourceIfMatch`; larger ones use multipart with `Metadata`. Then it writes the manifest and, when `setCurrent`, the `current` pointer, both via putText on dst. Any error before that returns without writing either.
  - `func Extras(ctx context.Context, primary, regional *Store) ([]Entry, error)` lists slugs/commits present in regional but absent from primary.
  - `dst.S3` is a client for the destination bucket's region. CopySource names the source bucket, and S3 copies cross-region server-side.

- [ ] **Step 1: Write failing tests** using a two-bucket version of the existing `modelsFakeS3` pattern (fake keyed by bucket, records `MetadataDirective`, `Metadata`, and write order):
  - `TestReplicate_CopiesFilesThenManifestThenCurrent`: write order has every file key before the manifest key, and the manifest before `current`.
  - `TestReplicate_SkipsSameSizeSameSourceETag`
  - `TestReplicate_RecopiesWhenSourceETagChanged` (Review Focus 4)
  - `TestReplicate_FailureMidwayWritesNoPointer` (Review Focus 2): the 2nd file copy errors, so neither manifest nor current exists on dst. A re-run with the error cleared copies only the missing files and writes current.
  - `TestReplicate_LargeFileUsesMultipartWithMetadata`: size > CopyPartSize → CreateMultipartUpload carries `km-source-etag`.
  - `TestExtras_ReportsRegionalOnly`
  - The existing promote tests stay green.
- [ ] **Step 2: Run** `cd pkg/modellib && go test .`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `cd pkg/modellib && go test .`. Expect PASS.
- [ ] **Step 5: Commit**: `feat(modellib): replicate a revision between buckets, resumable by source ETag`.

### Task 4: `km models sync`, regional copy on `add`, regional delete on `rm`

**Files:**
- Modify: `internal/app/cmd/models.go`
- Create: `internal/app/cmd/models_sync.go`, `internal/app/cmd/models_sync_test.go`
- Modify: `internal/app/cmd/main_test.go` (seam signature)

**Interfaces:**
- Consumes: Task 1 `ModelLibraryRegions`, `GetModelLibraryRegionalBucket`; Task 3 `Replicate`, `Extras`.
- Produces:
  - Seam: `NewModelLibraryS3Func func(ctx context.Context, cfg *config.Config, region string) (modellib.S3API, error)`, where region `""` means the home region. Update every caller and fake.
  - `func regionalStores(ctx context.Context, cfg *config.Config) (map[string]*modellib.Store, error)` maps each region in `ModelLibraryRegions()` to a store whose bucket passes HeadBucket. Missing buckets are reported to the caller via a returned `missing []string`. Signature: `(stores map[string]*modellib.Store, missing []string, err error)`.
  - `km models sync [model] [--region R] [--prune]`: for each (region, model) it syncs the primary's `current` revision with `setCurrent=true` and prints per-file progress plus a summary line per region. `--prune` removes `Extras`, otherwise they are listed. A missing regional bucket prints `run km models region add R`. Ctrl-C uses `modelsSignalContext`.
  - `km models add`: after the primary promotion sets `current`, it calls the same per-region sync. A regional error becomes a warning: `  [warn] <region>: <err> — run km models sync --region <region>`. The exit status still comes from the primary.
  - `km models rm`: deletes from every regional store first (`Store.Remove`), then the primary. A regional failure aborts before the primary, with the error naming the region.

- [ ] **Step 1: Write failing tests** (fakes per region via the new seam):
  - `TestModelsSync_CopiesCurrentToEachRegion`
  - `TestModelsSync_MissingRegionalBucketNamesRegionAdd`
  - `TestModelsSync_PruneRemovesExtrasOnlyWithFlag`
  - `TestModelsAdd_RegionalFailureWarnsExitZero`
  - `TestModelsRm_RegionalBeforePrimary`: a failing regional remove leaves the primary intact.
  - `TestModelsSync_DormantNoRegionsNoCalls`: no regions → "no library regions configured", zero S3 calls.
- [ ] **Step 2: Run** `cd internal/app/cmd && go test -run 'Models' .`. Expect FAIL.
- [ ] **Step 3: Implement**; register `sync` in `NewModelsCmd`.
- [ ] **Step 4: Run** `cd internal/app/cmd && go test -run 'Models' .`. Expect PASS.
- [ ] **Step 5: Commit**: `feat(models): km models sync; add copies to library regions; rm clears them first`.

### Task 5: `km models region add <region>`

**Files:**
- Create: `internal/app/cmd/models_region.go`, `internal/app/cmd/models_region_test.go`
- Modify: `internal/app/cmd/models.go` (register the `region` parent + `add`)

**Interfaces:**
- Consumes: `infra/modules/model-library/v1.0.0` (unchanged); the terragrunt runner and unit-writing pattern `RunAccountAdd` uses (`accountLinkUnitDir`, `GenerateAccountLinkHCL`, runner apply); Task 1 helpers; `UpsertArtifactsReadGrant`, `modelLibraryGrantSid`.
- Produces:
  - `func modelLibraryRegionUnitDir(regionLabel string) (string, error)` → `~/.km/model-library/<label>`
  - `func GenerateModelLibraryRegionHCL(p ModelLibraryRegionHCLParams) string`, where params are `{RepoRoot, ModuleSource, Region, RegionLabel, BucketName, StateBucket, StateRegion, LockTable, StateKey, Tags map[string]string}`. It renders a self-contained terragrunt.hcl: a provider in `Region`; remote_state on the HOME state bucket and lock table with key `{tf_state_prefix}/{label}/model-library/terraform.tfstate`; `terraform.source = ModuleSource`; `inputs.bucket_name`.
  - `func RunModelsRegionAdd(cfg *config.Config, region string, dryRun bool, repoRoot string, out io.Writer) error`. It refuses a malformed region and the primary region (Review Focus 5). It writes the unit and runs `terragrunt plan` (dry run, the default) or `apply`. After an apply, it writes `UpsertArtifactsReadGrant` on the new bucket for every link whose `Region == region` and whose `GPULauncherModuleVersion` ≥ v1.3.0. It then prints `next: km models sync --region <region>`.
  - Flags: `--dry-run` (default true), mirroring `km account add`.

- [ ] **Step 1: Write failing tests**
  - `TestGenerateModelLibraryRegionHCL_ProviderRegionAndHomeBackend`: provider region `us-east-2`; backend bucket/region/lock table are the home values; key contains `/use2/model-library/`.
  - `TestRunModelsRegionAdd_RefusesPrimaryRegion`, `TestRunModelsRegionAdd_RefusesMalformedRegion`
  - `TestRunModelsRegionAdd_GrantsOnlyV13LinksInRegion` (runner faked): a link in us-east-2 on v1.3.0 gets a grant; the same link on v1.2.0 and a link in us-east-1 get none.
  - `TestRunModelsRegionAdd_DryRunAppliesNothing`
- [ ] **Step 2: Run** `cd internal/app/cmd && go test -run 'ModelsRegion|ModelLibraryRegionHCL' .`. Expect FAIL.
- [ ] **Step 3: Implement.** Render the generated HCL in a test and, where the existing account tests do so, also run it through the pinned terragrunt's `hclfmt --check` or render path.
- [ ] **Step 4: Run** the same tests. Expect PASS.
- [ ] **Step 5: Commit**: `feat(models): km models region add creates a regional model-library bucket`.

### Task 6: Links read their region's bucket (gpu-launcher-account v1.3.0)

**Files:**
- Create: `infra/modules/gpu-launcher-account/v1.3.0/` (copy v1.2.0). Add `variable "model_library_regional_bucket_arn" { default = "" }`; `box_library_statements` Resources become the non-empty list of `[primary, regional]` (`/*` for GetObject, bare for ListBucket), still feeding both the identity policy and the boundary. Update the header comment.
- Modify: `internal/app/cmd/account.go`: `gpuLauncherModuleVersion = "v1.3.0"`; `AccountLinkHCLParams` gains `ModelLibraryRegionalBucketARN`; set from `cfg.GetModelLibraryRegionalBucket(link region)` (`""` when the link region is primary).
- Modify: `internal/app/cmd/account_register.go`. On register, also upsert the grant on the regional bucket in the link's region when it exists (HeadBucket with a regional client) and the link records ≥ v1.3.0. On rm, remove it from the regional bucket, tolerating a missing bucket.
- Modify: `internal/app/cmd/model_library_export.go`: `modelLibraryBucketForLaunch` picks the regional bucket for a linked launch when `launcherVersionAtLeast(target.GPULauncherModuleVersion, "v1.3.0")`. Otherwise it keeps the primary with the existing info line, reworded to name v1.3.0 and `km account add <link> --force`.
- Tests: `internal/app/cmd/account_model_library_test.go` (extend the HCL-parsing tests to v1.3.0), `internal/app/cmd/model_library_export_test.go`, `internal/app/cmd/account_register` tests.

**Interfaces:**
- Consumes: Task 1 `GetModelLibraryRegionalBucket`.
- Produces: link fragments record `gpu_launcher_module_version: v1.3.0`.

- [ ] **Step 1: Write failing tests**
  - `TestGPULauncherV130_LibraryStatementsCoverBothBuckets`: parse v1.3.0's main.tf; both ARNs appear in the GetObject and ListBucket resources; the same local feeds the boundary.
  - `TestGPULauncherV130_EmptyRegionalIsV120Shape`: with an empty regional var, the statements equal v1.2.0's.
  - `TestGPULauncherV130_NoResourceRenamed`: the set of `resource "…" "…"` addresses equals v1.2.0's, so the change is in-place.
  - `TestModelLibraryBucketForLaunch_V120LinkKeepsPrimary` (Review Focus 1), `TestModelLibraryBucketForLaunch_V130LinkUsesRegional`
  - `TestAccountRegister_WritesRegionalGrantWhenBucketExists`, `TestAccountRegister_SkipsRegionalGrantWhenMissing`, `TestAccountRm_RemovesRegionalGrant`
  - Update the existing assertions that pin `v1.2.0` as current (`account_multiregion_test.go`, `account_test.go:808`) to v1.3.0. Keep v1.2.0's own module tests.
- [ ] **Step 2: Run** `cd internal/app/cmd && go test -run 'GPULauncher|ModelLibraryBucketForLaunch|AccountRegister|AccountRm|AccountLink' .`. Expect FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** the same tests. Expect PASS.
- [ ] **Step 5: Commit**: `feat(account): gpu-launcher-account v1.3.0 — link boxes read their region's model library`.

### Task 7: Doctor checks

**Files:**
- Modify: `internal/app/cmd/doctor_model_library.go` and its wiring in `doctor.go`
- Test: `internal/app/cmd/doctor_model_library_test.go`

**Interfaces:**
- Produces three checks, skipped with zero AWS calls when `ModelLibraryRegions()` is empty:
  - `checkModelLibraryRegionalBuckets`: WARN per region with no bucket, naming `km models region add <region>`.
  - `checkModelLibraryRegionalCurrency`: WARN per region whose `current` pointers differ from the primary's or lack a model, naming `km models sync --region <region>`. Pointer reads only; no object reads.
  - `checkModelLibraryRegionalGrants`: WARN per link in a region with a bucket whose grant is missing (when the link is on v1.3.0, naming `km account register <link>`) or that is still on v1.2.0 (naming `km account add <link> --force`).

- [ ] **Step 1: Write failing tests**, one per check plus `…_DormantSkips` asserting zero API calls.
- [ ] **Step 2: Run** `cd internal/app/cmd && go test -run 'ModelLibraryRegional' .`. Expect FAIL.
- [ ] **Step 3: Implement**; wire into the Model Library doctor group.
- [ ] **Step 4: Run** the same tests, then the full `cd internal/app/cmd && go test .`. The only failures should be the 5 known ones.
- [ ] **Step 5: Commit**: `feat(doctor): regional model-library buckets, currency and link grants`.

### Task 8: Docs, CLAUDE.md, full suite

**Files:**
- Modify: `docs/heretic.md` (model library regions section: replace the "does not create it / replication not wired" text with region add / sync / doctor; GPU profiles now portable), `docs/cross-account-capacity-borrowing.md` (v1.3.0, the upgrade order: `--force` with no running boxes, then `register`), `docs/gpu-model-serving.md` (the AMI slug replaces the "re-resolve monthly" recipe), `CLAUDE.md` (one new dated block at the top of the phase list: what shipped, deploy surface, rollout order), `OPERATOR-GUIDE.md` (where AMI slugs are listed).

- [ ] **Step 1:** Write the docs. Use generic account ids.
- [ ] **Step 2: Run** `go build ./... && go vet ./... && go test ./...`. Expected: the only FAILs are the 5 known ones. Then run `bash scripts/validate-all-profiles.sh`.
- [ ] **Step 3: Commit**: `docs: regional model library and the portable GPU AMI`.

### Task 9: Deploy and live UAT (controller, not a subagent)

- [ ] `make build && make build-lambdas && ./km init --dry-run=false` (log to the scratchpad; exit 0).
- [ ] `./km account add mgmt-use2 … --force --dry-run=false` (no running boxes), then `./km account register mgmt-use2 …`. The link records v1.3.0.
- [ ] `./km models region add us-east-2 --dry-run=false`, then `./km models sync`. The ARA model is copied; a re-run reports every file skipped.
- [ ] `./km doctor`: Model Library regional checks are green.
- [ ] Remote create `profiles/gpu-heretic-4x-use2.yaml` (now without `ami:`). Confirm:
  - the resolved AMI line names a us-east-2 id, and there is no BDM warning;
  - after the create-handler prints `created successfully`, the box's `KM_MODEL_LIBRARY_BUCKET` is the `-use2` bucket;
  - `km-serve --library` lists the model.
- [ ] Remote destroy; confirm termination in mgmt us-east-2 and no unattached volumes.
