# Model Library Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A versioned S3 archive of Hugging Face models (`km models add <repo>`) that Heretic boxes serve from, verified against Hugging Face's own checksums.

**Architecture:** A new home-region bucket provisioned by `km init`. The operator CLI resolves a repo at a pinned commit through the Hugging Face API, has a running sandbox stream the large (LFS) files into `incoming/` over SSM, verifies each object's S3-stored SHA-256 against Hugging Face's without downloading it, then promotes them server-side into `models/`. Small files (configs, tokenizer, template) go laptop → S3 directly. `km-serve` on the box syncs from the library first and re-verifies every file.

**Tech Stack:** Go (cobra CLI, aws-sdk-go-v2 S3/SSM), Terraform modules + Terragrunt live units, bash embedded in `profiles/base/gpu/heretic.yaml`.

**Spec:** `docs/superpowers/specs/2026-12-09-model-library-design.md`

## Global Constraints

- Bucket name: `{prefix}-models-{application-account-id}-{region-label}` (this install: `km-models-052251888500-use1`), created only in the install's primary region.
- Layout: `models/<owner>--<name>/<commit>/<file>`, `models/<owner>--<name>/<commit>/km-manifest.json`, `models/<owner>--<name>/current`, `incoming/<owner>--<name>/<commit>/<file>`.
- File size: no limit. Files up to 5 GB are verified at promotion by S3's stored SHA-256; larger ones by size at promotion and by full SHA-256 on the box at serve time.
- Mirror filter: include `*.safetensors`, `*.json`, `*.jinja`, `*.txt`, `*.model`, `tokenizer*`; exclude `*.gguf`, `*.bin`, `*.pth`, `original/*`. A filtered set with no `.safetensors` is an error.
- Bucket: versioning on, SSE-S3, public access blocked, `BucketOwnerEnforced`, noncurrent versions expire after 30 days, `prevent_destroy = true`, never destroyed by `km uninit`.
- Home sandbox IAM: `s3:GetObject` + `s3:ListBucket` on the library; `s3:PutObject` on `incoming/*` only; no `s3:DeleteObject`. Every home sandbox, unconditionally.
- `current` is written only on the first add of a repo or with `--set-current` / `km models use`.
- New Terraform = new immutable module version; never edit a released one. ec2spot pin moves at all three sites together.
- Deploy: `make build` → `make build-lambdas` → `km init --dry-run=false` → `km account register <link>` again.

## Review Focus

1. **A repo re-written upstream between `add` resolving and the box downloading.** The box downloads by commit sha, never a branch name, so the bytes match the manifest; covered in Task 6 (`TestMirrorScript_DownloadsByCommitNotBranch`).
2. **A failed or interrupted add.** It leaves `incoming/` objects and no `current`; a re-run must resume (skip objects already in `incoming/` whose checksum matches), not start over. Task 6 (`TestAdd_ResumesFromIncoming`).
3. **An LFS file over 5 GB.** The box uploads it multipart (any size works), but S3 then stores only a composite checksum, so promotion cannot compare it to Hugging Face's SHA-256 without downloading. Promotion checks its size and marks it `verify: "serve"` in the manifest; `km-serve` hashes every file before vLLM loads anything, so a tampered big file is never served. Task 5 (`TestVerifyIncoming_LargeFileChecksSizeAndDefersHash`), Task 8 (`TestKmServe_ManifestMismatchIsFatal`).
4. **Box-side tampering or a corrupted sync.** `km-serve` must refuse to start vLLM on any file whose sha256 differs from `km-manifest.json`; Task 8 (`TestKmServe_ManifestMismatchIsFatal`).
5. **A gated repo with no usable token on the laptop.** Small-file download 401/403 must say which repo, and how to supply a token, before any box work starts; Task 4 (`TestFetchSmallFile_GatedWithoutTokenNamesFix`).

---

### Task 1: Library name contract and env plumbing

**Files:**
- Create: `pkg/aws/model_library.go`, `pkg/aws/model_library_test.go`
- Modify: `internal/app/config/config.go` (add getter), `internal/app/cmd/init.go:2224` (`ExportTerragruntEnvVars`), `internal/app/cmd/create.go:912` (set env like `KM_ARTIFACTS_BUCKET`)

**Interfaces:**
- Produces: `awspkg.ModelLibraryBucketName(prefix, accountID, regionLabel string) string`; `awspkg.ModelSlug(repo string) string` (`"owner/name"` → `"owner--name"`); consts `ModelLibraryModelsPrefix = "models/"`, `ModelLibraryIncomingPrefix = "incoming/"`, `ModelLibraryManifestFile = "km-manifest.json"`, `ModelLibraryCurrentFile = "current"`; `(c *config.Config) GetModelLibraryBucket() string` (`""` when `ApplicationAccountID` is empty); env var `KM_MODEL_LIBRARY_BUCKET`.

- [ ] **Step 1: Failing tests** — `TestModelLibraryBucketName` asserts `ModelLibraryBucketName("km","052251888500","use1") == "km-models-052251888500-use1"`; `TestModelSlug` asserts `orcarouter/Qwen3.8-27B-Uncensored-FP8` → `orcarouter--Qwen3.8-27B-Uncensored-FP8` and rejects (returns `""` for) inputs without exactly one `/`; `TestGetModelLibraryBucket` covers the empty-account case; `TestExportTerragruntEnvVars_SetsModelLibraryBucket`.
- [ ] **Step 2:** `go test ./pkg/aws/ ./internal/app/config/ -run 'ModelLibrary|ModelSlug' -count=1` → FAIL (undefined).
- [ ] **Step 3:** Implement. The region label comes from `cfg.GetRegionLabel()` (primary region).
- [ ] **Step 4:** Same command → PASS; `go test ./internal/app/cmd/ -run ExportTerragrunt -count=1` → PASS.
- [ ] **Step 5:** Commit `feat(models): library bucket name contract + KM_MODEL_LIBRARY_BUCKET`.

### Task 2: `model-library` Terraform module, live unit, init/uninit wiring

**Files:**
- Create: `infra/modules/model-library/v1.0.0/{main.tf,variables.tf,outputs.tf,README.md}`, `infra/live/use1/model-library/terragrunt.hcl`
- Modify: `internal/app/cmd/init.go:559` (`regionalModule` + `regionalModules()`), `internal/app/cmd/uninit.go:445` (destroy loop), the module-order test that hardcodes the module count (`TestRunInitPlan_ModuleOrder`)
- Test: `internal/app/cmd/model_library_module_test.go`

**Interfaces:**
- Consumes: `KM_MODEL_LIBRARY_BUCKET` (Task 1) via `get_env` in the live unit, like `create-handler`'s `KM_ARTIFACTS_BUCKET`.
- Produces: module input `bucket_name`; outputs `bucket_name`, `bucket_arn`; `regionalModule` fields `primaryRegionOnly bool`, `keepOnUninit bool`.

- [ ] **Step 1: Failing tests**
  - `TestModelLibraryModule_BucketHardening`: parses `main.tf` and asserts it contains `prevent_destroy = true`, a versioning `status = "Enabled"`, `BucketOwnerEnforced`, all four public-access-block flags `true`, and a noncurrent-version expiration of `30` days.
  - `TestRegionalModules_ModelLibraryIsPrimaryOnlyAndKept`: the `model-library` entry exists, precedes every module that consumes its ARN (create-handler), and has `primaryRegionOnly` and `keepOnUninit` set.
  - `TestUninit_SkipsKeptModules`: with a recording runner, `RunUninitWithDeps` never calls `Destroy` on `model-library`, and prints a line naming the bucket and how to delete it deliberately (`aws s3 rb` after emptying versions).
  - `TestInit_PrimaryOnlyModuleSkippedInOtherRegion`.
- [ ] **Step 2:** `go test ./internal/app/cmd/ -run 'ModelLibraryModule|RegionalModules_ModelLibrary|Uninit_SkipsKept|PrimaryOnlyModule' -count=1` → FAIL.
- [ ] **Step 3:** Write the module (count-free, single bucket + its config resources), the live unit (state key `.../model-library/terraform.tfstate`), the two struct fields, the init skip (`region != cfg.PrimaryRegion`), and the uninit skip.
- [ ] **Step 4:** Tests PASS; fix the module-count assertion. Validate the module on a scratch copy (do not leave `.terraform` in the module dir): `terraform init -backend=false && terraform validate` → `Success!`.
- [ ] **Step 5:** Commit `feat(models): model-library bucket module, primary-region only, kept on uninit`.

### Task 3: Sandbox access — ec2spot v1.11.0, compiler input, identity export, create-handler env

**Files:**
- Create: `infra/modules/ec2spot/v1.11.0/` (copy of v1.10.0)
- Modify: `infra/templates/sandbox/terragrunt.hcl` (`locals.substrate_module_versions`), `pkg/compiler/ec2spot_timeout_test.go` (`ec2spotModuleDir`), `pkg/terragrunt/substrate_version_pin_test.go`, `pkg/compiler/service_hcl.go:1227`, `pkg/compiler/userdata.go:392` + params struct `:6403` + `:7175`, `infra/modules/create-handler/v1.0.0/{main.tf:116,variables.tf}`, `infra/live/use1/create-handler/terragrunt.hcl:42`
- Test: `infra/modules/ec2spot` scan test in `pkg/terragrunt/`, compiler tests

**Interfaces:**
- Consumes: `KM_MODEL_LIBRARY_BUCKET` (Task 1).
- Produces: ec2spot var `model_library_bucket` (default `""`); `module_inputs.model_library_bucket` emitted only when non-empty; `export KM_MODEL_LIBRARY_BUCKET="..."` in `/etc/profile.d/km-identity.sh` only when non-empty; create-handler Lambda env `KM_MODEL_LIBRARY_BUCKET`.

- [ ] **Step 1: Failing tests**
  - `TestEC2SpotV1110_ModelLibraryGrant`: a policy `count`-gated on `var.model_library_bucket != ""` grants exactly `s3:GetObject`+`s3:ListBucket` on the bucket and `s3:PutObject` on `.../incoming/*`; asserts no `s3:DeleteObject` anywhere in the file.
  - `TestServiceHCL_ModelLibraryBucketInputOnlyWhenSet` (both cases).
  - `TestUserdata_IdentityExportsModelLibraryOnlyWhenSet`; the existing byte-identity goldens must stay unchanged (env unset in fixtures).
  - The three pin tests now expect `v1.11.0`.
- [ ] **Step 2:** `go test ./pkg/compiler/ ./pkg/terragrunt/ -count=1` → FAIL on the new tests and pins.
- [ ] **Step 3:** Implement. The compiler reads `os.Getenv("KM_MODEL_LIBRARY_BUCKET")` where it already reads the artifacts bucket; the create-handler unit passes `get_env("KM_MODEL_LIBRARY_BUCKET", "")`.
- [ ] **Step 4:** `go test ./pkg/... -count=1` → PASS, goldens untouched (`git diff --stat pkg/compiler/testdata` empty).
- [ ] **Step 5:** Commit `feat(models): ec2spot v1.11.0 library read + incoming write; identity + create-handler env`.

### Task 4: Hugging Face resolver (`pkg/hfhub`)

**Files:**
- Create: `pkg/hfhub/{hfhub.go,hfhub_test.go}`, `pkg/hfhub/testdata/revision_orcarouter_fp8.json` (recorded `GET /api/models/orcarouter/Qwen3.8-27B-Uncensored-FP8/revision/main?blobs=true`)

**Interfaces:**
- Produces:
  - `type File struct { Path string; Size int64; LFS bool; SHA256 string /* LFS only */; GitSHA1 string /* non-LFS: blob oid */ }`
  - `type Snapshot struct { Repo, Commit string; Gated bool; Files []File }`
  - `type Client struct { BaseURL string; Token string; HTTP *http.Client }`
  - `func (c *Client) Resolve(ctx context.Context, repo, revision string) (Snapshot, error)` — applies the mirror filter; errors on no `.safetensors`. Files of any size are accepted.
  - `func (c *Client) FetchFile(ctx context.Context, repo, commit, path string) ([]byte, error)` — `resolve/<commit>/<path>`; 401/403 → error naming the repo, the model page URL, and "set HF_TOKEN or pass --sops-file".
  - `func Include(path string) bool` — the filter.
  - `func GitBlobSHA1(content []byte) string` — `sha1("blob " + len + "\x00" + content)` hex.

- [ ] **Step 1: Failing tests** (`httptest.Server` serving the recorded JSON): `TestResolve_PinsCommitAndSplitsLFS` (commit = recorded sha, 7 LFS shards with sha256, `config.json` non-LFS with GitSHA1, no `.gguf`), `TestInclude` (table over the filter), `TestResolve_NoSafetensorsIsError`, `TestGitBlobSHA1` (`GitBlobSHA1([]byte("hello\n")) == "ce013625030ba8dba906f756967f9e9ca394464a"`), `TestFetchSmallFile_GatedWithoutTokenNamesFix`.
- [ ] **Step 2:** `go test ./pkg/hfhub/ -count=1` → FAIL.
- [ ] **Step 3:** Implement with `net/http` only; `Authorization: Bearer` when `Token != ""`.
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat(models): Hugging Face revision resolver with LFS/non-LFS checksums`.

### Task 5: Library store (`pkg/modellib`)

**Files:**
- Create: `pkg/modellib/{store.go,manifest.go,store_test.go}`

**Interfaces:**
- Consumes: `hfhub.Snapshot`, `hfhub.File` (Task 4); name consts (Task 1).
- Produces:
  - `type Manifest struct { Repo, Commit string; MirroredAt time.Time; Files []ManifestFile }`, `type ManifestFile struct { Path string; Size int64; SHA256 string; Verify string /* "s3" | "serve" | "laptop" */ }`; const `SinglePartLimit int64 = 5 * 1024 * 1024 * 1024`
  - `type S3API interface` (HeadObject, CopyObject, PutObject, GetObject, ListObjectsV2, DeleteObject)
  - `type Store struct { S3 S3API; Bucket string }`
  - `(s *Store) IncomingKey(slug, commit, path string) string` / `ModelKey(...)`
  - `(s *Store) VerifyIncoming(ctx, slug string, snap hfhub.Snapshot) (missing []string, err error)` — `HeadObject` with `ChecksumMode: ENABLED`. Files up to `SinglePartLimit`: compare the base64 `ChecksumSHA256` to the hex sha256 (`Verify: "s3"`). Larger files: compare `ContentLength` to the size (`Verify: "serve"`; the box hashes them). Any mismatch is an error naming the file; absent objects are returned as `missing`. Small non-LFS files are `Verify: "laptop"`.
  - `(s *Store) PutSmallFile(ctx, slug, commit, path string, body []byte) error`
  - `(s *Store) Promote(ctx, slug string, m Manifest, setCurrent bool) (wroteCurrent bool, err error)` — CopyObject each LFS file `incoming/→models/`, put manifest, write `current` when `setCurrent` or no `current` exists, delete the `incoming/` objects last.
  - `(s *Store) Current(ctx, slug) (string, error)`, `SetCurrent(ctx, slug, commit) error` (refuses a commit without a manifest), `List(ctx) ([]Entry, error)`, `Manifest(ctx, slug, commit) (Manifest, error)`, `Remove(ctx, slug, commit string) error` (`commit == ""` = whole model).

- [ ] **Step 1: Failing tests** with an in-memory fake S3: `TestVerifyIncoming_MismatchNamesFile`, `TestVerifyIncoming_LargeFileChecksSizeAndDefersHash` (a 6 GB fake object with a composite checksum passes on size, its manifest entry says `serve`, and a wrong size fails), `TestVerifyIncoming_ReportsMissing`, `TestPromote_FirstAddSetsCurrent`, `TestPromote_ReAddKeepsCurrent`, `TestPromote_SetCurrentOverrides`, `TestPromote_DeletesIncomingOnlyAfterCopy` (fake fails the 3rd copy → no incoming deleted, no `current`), `TestSetCurrent_RefusesUnknownCommit`.
- [ ] **Step 2:** `go test ./pkg/modellib/ -count=1` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat(models): library store — verify incoming by S3 checksum, promote, current`.

### Task 6: Box-side mirror over SSM

**Files:**
- Create: `internal/app/cmd/models_mirror.go`, `internal/app/cmd/models_mirror_test.go`

**Interfaces:**
- Consumes: `hfhub.Snapshot` (Task 4), `Store.VerifyIncoming` (Task 5).
- Produces:
  - `func renderMirrorScript(bucket, slug string, snap hfhub.Snapshot, skip map[string]bool) string` — bash. Per LFS file not in `skip`: `hf download <repo> <path> --revision <commit> --local-dir <tmp>` (via `/data/heretic/hfcli/bin/hf`; prefixed by `km-env exec --only HF_TOKEN --` when `km-env list` shows it) → `sha256sum` compare → `aws s3 cp --checksum-algorithm SHA256 <file> s3://<bucket>/incoming/<slug>/<commit>/<path>` (multipart above 5 GB happens automatically) → delete the local file. Writes `<n>/<total>` progress to `/tmp/km-mirror-<slug>.progress`; exits non-zero naming the file on any failure.
  - `func runMirrorOnBox(ctx, ssm SSMSender, instanceID, script string, progress io.Writer) error` — base64 + `bash` (SSM runs dash), `setsid` detach with a `.rc` sentinel, polled every 10s.
  - `func pickMirrorBox(records []SandboxRecord, onFlag string) (SandboxRecord, error)` — `--on` wins; else exactly one running sandbox with no `launch_account`; else an error listing candidates; a linked box is rejected by name.

- [ ] **Step 1: Failing tests:** `TestMirrorScript_DownloadsByCommitNotBranch` (script contains `--revision <commit sha>` and never `--revision main`), `TestMirrorScript_SkipsVerifiedFiles`, `TestMirrorScript_UsesSHA256Checksum`, `TestMirrorScript_RunsUnderBash` (render with a 1-file snapshot, run under `bash` with stub `hf`/`aws`/`sha256sum` on PATH writing to a temp dir; assert the stub `aws` saw the incoming key and the local file is gone), `TestPickMirrorBox` (table: `--on`, single box, none, two boxes, linked only), `TestAdd_ResumesFromIncoming` (files `VerifyIncoming` reports present are passed as `skip`).
- [ ] **Step 2:** `cd internal/app/cmd && go test . -run 'MirrorScript|PickMirrorBox|ResumesFromIncoming' -count=1` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat(models): stream LFS files box → incoming over SSM, one file on disk at a time`.

### Task 7: `km models` commands

**Files:**
- Create: `internal/app/cmd/models.go`, `internal/app/cmd/models_test.go`
- Modify: `internal/app/cmd/root.go` (`root.AddCommand(NewModelsCmd(cfg))`)

**Interfaces:**
- Consumes: Tasks 1, 4, 5, 6.
- Produces: `NewModelsCmd(cfg *config.Config) *cobra.Command` with `add <repo> [--revision] [--on] [--name] [--set-current] [--sops-file] [--yes]`, `list [--json]`, `show <name> [--revision]`, `use <name> <commit>`, `rm <name> [--revision] [--yes]`. Seams: `NewModelLibraryS3Func`, `NewHFClientFunc`, `NewMirrorSSMFunc` (package vars, nil-safe in `TestMain` like `NewSharedCredStoreFunc`).

`add` order: resolve (print repo, commit, files, total GB, gated) → confirm unless `--yes` → token: `HF_TOKEN` env, else `sops -d --extract '["HF_TOKEN"]' <--sops-file>` (default `profiles/secrets/llama-hf.enc.yaml` when it exists) → small files laptop → `models/` → `VerifyIncoming` (resume) → mirror on box → `VerifyIncoming` again (must report nothing missing) → `Promote` → print `km-serve <slug>`.

- [ ] **Step 1: Failing tests:** `TestModelsAdd_EndToEndWithFakes` (fakes for HF, S3, SSM; asserts call order: small files before mirror, verify before promote, `current` written on first add), `TestModelsAdd_SecondCommitLeavesCurrent` (output says how to switch), `TestModelsAdd_GatedWithoutTokenStopsBeforeBox` (no SSM call), `TestModelsUse_SwitchesCurrent`, `TestModelsList_JSON`, `TestModelsRm_RequiresConfirmation`.
- [ ] **Step 2:** `cd internal/app/cmd && go test . -run 'TestModels' -count=1` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** PASS; `./km models --help` lists the five verbs.
- [ ] **Step 5:** Commit `feat(models): km models add/list/show/use/rm`.

### Task 8: `km-serve` reads the library first

**Files:**
- Modify: `profiles/base/gpu/heretic.yaml` (initCommands step 4, the `km-serve` heredoc)
- Test: `internal/app/cmd/heretic_kmserve_test.go` (extracts the heredoc from the YAML, runs it under bash with stubs)

**Interfaces:**
- Consumes: layout + manifest (Tasks 1, 5); `KM_MODEL_LIBRARY_BUCKET` from `/etc/profile.d/km-identity.sh` (Task 3), sourced explicitly because the vllm.service `ExecStartPre` has no login shell.
- Produces: `km-serve <slug|owner/name|/data/hf/models/DIR>`; `km-serve --library` (lists slugs and `current`).

Resolution in `fetch`: when the bucket var is set and `models/<slug>/current` exists → `aws s3 cp` the manifest, `aws s3 sync` the commit prefix into `/data/hf/models/<slug>`, then `sha256sum` every manifest file; any mismatch exits non-zero naming the file. Otherwise the existing Hugging Face path, plus one line: `not in the model library; add it with: km models add <repo>`. A bare `<slug>` (no `/`) that is not in the library is an error.

- [ ] **Step 1: Failing tests:** `TestKmServe_LibraryHitSyncsAndVerifies`, `TestKmServe_ManifestMismatchIsFatal`, `TestKmServe_LibraryMissFallsBackToHF` (stub `hf` invoked, hint printed), `TestKmServe_LibraryListing`.
- [ ] **Step 2:** `cd internal/app/cmd && go test . -run KmServe -count=1` → FAIL.
- [ ] **Step 3:** Implement in the YAML heredoc. Re-check the static default env still equals km-serve's output (the existing fake-model diff from #169).
- [ ] **Step 4:** PASS; `./km validate profiles/gpu-heretic-4x.yaml` → valid.
- [ ] **Step 5:** Commit `feat(heretic): km-serve serves from the model library, verifies every file`.

### Task 9: Linked boxes read the library (after PR #170 merges)

**Precondition:** rebase this branch onto `main` with #170 merged; `gpu-launcher-account/v1.1.0` exists.

**Files:**
- Create: `infra/modules/gpu-launcher-account/v1.2.0/` (copy of v1.1.0)
- Modify: `internal/app/cmd/account.go` (`gpuLauncherModuleVersion = "v1.2.0"`, template input `model_library_bucket_arn`), `internal/app/cmd/account_register.go` (library grant beside the artifacts grant; removed on `rm`)
- Test: `internal/app/cmd/account_model_library_test.go`

**Interfaces:**
- Consumes: `GetModelLibraryBucket()` (Task 1).
- Produces: v1.2.0 var `model_library_bucket_arn` (default `""`); `modelLibraryGrantSid(prefix, link string) string` = `"<prefix>-account-link-<link>-models-read"`.

- [ ] **Step 1: Failing tests:** `TestGPULauncherV120_LibraryReadInPolicyAndBoundary` (both the box policy and `box_boundary` carry `s3:GetObject`/`s3:ListBucket` on the library and nothing wider; absent when the var is empty), `TestAccountRegister_AddsLibraryReadGrant`, `TestAccountRm_RemovesLibraryGrant`, and the existing v1.1.0 name-suffix tests still pass against v1.2.0.
- [ ] **Step 2–4:** FAIL → implement → PASS (`go test ./internal/app/cmd/ -run 'Account|GPULauncher' -count=1`).
- [ ] **Step 5:** Commit `feat(account): linked boxes read the model library (gpu-launcher-account v1.2.0)`.

### Task 10: `km doctor` checks

**Files:**
- Create: `internal/app/cmd/doctor_model_library.go`, `internal/app/cmd/doctor_model_library_test.go`
- Modify: `internal/app/cmd/doctor.go` (register the checks)

**Interfaces:**
- Produces: `checkModelLibraryBucket(ctx, api) CheckResult` (exists + versioning Enabled; SKIP with zero AWS calls when `GetModelLibraryBucket() == ""`), `checkModelLibraryIncoming(ctx, api, now) CheckResult` (WARN listing `incoming/` objects older than 24h with `km models add <repo>` to resume), `checkModelLibraryLinkGrants` (WARN on any link statement with an action beyond `s3:GetObject`/`s3:ListBucket`).

- [ ] **Step 1–4:** tests per result (OK / WARN / SKIP) with fakes → FAIL → implement → PASS.
- [ ] **Step 5:** Commit `feat(doctor): model library bucket, stale incoming, link grants`.

### Task 11: Docs, deploy, live UAT

**Files:**
- Modify: `docs/heretic.md` (§ Model library), `CLAUDE.md` (Where-to-look row + CLI line for `km models`), `OPERATOR-GUIDE.md` (deploy line)

- [ ] **Step 1:** Write the docs: the commands, the trust model in three sentences, the 5 GB limit, the deploy order from Global Constraints, that existing boxes gain access on recreate.
- [ ] **Step 2:** Full suite: `go test ./... -count=1`. Expected: only the five pre-existing `TestBootstrapSCP*`/`TestCluster*` failures.
- [ ] **Step 3:** Deploy: `make build && make build-lambdas && km init --plan` (expect the bucket + IAM adds, 0 destroys) → `km init --dry-run=false` → `km account register mgmt-use2 --aws-profile klanker-application` → `km doctor` (model library checks green).
- [ ] **Step 4:** Live: `km destroy heretic --remote --yes && km create profiles/gpu-heretic-4x.yaml heretic --local`; `km models add id-2/Qwen3.8-27B-Uncensored-FP8`; `km models list`; on the box `km-serve id-2--Qwen3.8-27B-Uncensored-FP8` → serving, log shows the library path; `km-refusal-test` unchanged (23/100).
- [ ] **Step 5:** Commit docs; open the PR stacked on #169/#170 with the UAT results.
