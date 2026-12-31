<!--
  MAINTAINER NOTE — update this file BEFORE tagging each release.

  Its contents are injected VERBATIM into every GitHub release's notes,
  between the install header and goreleaser's auto-generated changelog.
  Wiring: .github/workflows/release.yml ("Load release highlights" step) →
  $KM_RELEASE_HIGHLIGHTS → .goreleaser.yaml `release.header` template.

  Keep it to the few MAJOR, human-curated additions for THIS release (the
  auto-changelog already lists every commit). HTML comments like this one
  are hidden in GitHub's rendered view. If this file is empty/absent the
  section is omitted gracefully.

  Curated by hand for v0.11.0: PR #165 (SCP from config), #166-#168 (Wiz
  Outpost), #169-#171 (Heretic, capacity links, model library), #172 (destroy
  guards) and swap by default. v0.10.0's notes (km hermes) are in that
  release on GitHub.
-->

## ⚠️ Upgrade notes — read before deploying

Run these in order. Skip the steps marked for features you don't use.

```bash
make build
make build-lambdas
km init --dry-run=false                        # Lambdas, model library, ec2spot v1.11.0, Wiz (if configured)

km bootstrap --scp-only --plan                 # read the statement diff first
km bootstrap --scp-only --dry-run=false        # takes effect immediately

# capacity links only, for each link (read the warning below first):
km account add <link> <every flag from enrolment> --external-id <current id> --force --dry-run=false
km account register <link> --aws-profile <home>
km init --dry-run=false                        # only if register changed km-config.yaml

km doctor
```

- **`km account add --force` does not remember the first run.** Repeat every flag you enrolled
  with. Leaving out `--provision-network --az-count N` plans the removal of the link's network,
  and leaving out `--external-id` mints a new one, which breaks the link until you run
  `register`. Run it without `--dry-run=false` first. Skip this step if linked sandboxes don't
  need the model library.
- **No sidecar-only step and no Slack App change.** `km init --sidecars` is not enough.
- **Recreate sandboxes** to get swap and model-library access. Running boxes keep their
  current setup.

**Behaviour changes**

- **The SCP is now rendered from `km-config.yaml`.** Exemptions added by hand in the
  console, or edits to `trusted_role_arns` in the live terragrunt unit, are lost on apply.
  Move them to the `scp:` block first. Operators using plain IAM roles (not SSO) need
  `scp.trusted_roles`, plus `scp.trusted_ssm_roles` for `km shell`.
- The policy drops the `*-provisioner-*`, `*-lifecycle-*` and `*-ecs-spot-handler`
  exemptions and now also denies `ec2:DeleteSnapshot` and `ec2:DeregisterImage`.
- **New sandboxes get swap, and on stock AMIs a larger root volume** (see below).
- **`km destroy` now refuses** while a remote create is still in progress (at most 20 minutes),
  instead of reporting success with the instance still running.

## 🧠 Swap by default

Every new EC2 sandbox gets a 4 GB swapfile at `/km-swapfile`.

- `spec.runtime.swapSize: <GB>` changes the size; `0` disables it.
- With `rootVolumeSize` unset on a stock Amazon Linux 2023 or Ubuntu AMI, the root volume
  grows by the swap size (8 GB becomes 12 GB by default).
- With an explicit `rootVolumeSize` or a raw AMI ID, the boot script shrinks or skips swap
  rather than leave under 4 GB free (plus room for RAM on hibernating boxes), and says so
  in the cloud-init output. Hibernating profiles should set `rootVolumeSize`.
- See `OPERATOR-GUIDE.md` § Swap.

## 🔏 The containment SCP comes from `km-config.yaml`

- The preview, the deployed policy and `km doctor` "SCP content" are now the same document.
- Optional `scp:` block: `trusted_roles`, `trusted_iam_roles`, `trusted_ssm_roles`,
  `extra_regions`. A pattern that a sandbox role could match is rejected.
- `km bootstrap --scp-only` acts on the SCP alone. Run it with application-account SSO
  credentials. See `OPERATOR-GUIDE.md` § Regenerating the SCP.

## 🔎 Wiz Outpost account connector

Connect the install's AWS account to your existing Wiz Outpost from a `wiz.outpost:` block.

```
km init --wiz --dry-run=false    create the stack and print the three values to paste into Wiz
km wiz status                    stack state, template version, the same values again
km uninit --wiz                  remove only the connector
```

- Deploys Wiz's CloudFormation template unmodified. Off unless the block is present.
- The applying credentials need CloudFormation and IAM role permissions, which km's
  operator policy does not grant.
- `km doctor` checks both trust policies, and its EBS sweeps leave Wiz scan volumes alone.
- Not yet verified against a real Wiz tenant. See `docs/wiz-outpost-connector.md`.

## 🧪 Heretic workbench — `gpu-heretic-4x`

A one-L40S GPU sandbox for abliterating models with [Heretic](https://heretic-project.org)
and testing the result: `km-serve`, `heretic`, `km-refusal-test` and `claude-local`.

- Re-encrypt the profile's secrets bundle with your own key before using it.
- The `-use2` and `-mgmt-use1` variants need capacity links with those names, and their
  region's GPU quota and capacity. See `docs/heretic.md`.

## 📦 Model library

Keep your own S3 copy of Hugging Face models, at exactly the revision you vetted.

```
km models add <hf-repo>          a running gpu-heretic box downloads; your laptop verifies and promotes
km models list | show | use | rm
km-serve <name>                  on the box: library first, every file checked against the manifest
```

- `km init` creates a versioned `{prefix}-models-…` bucket; `km uninit` never deletes it.
- Boxes can stage downloads but cannot write or delete published models.
- Files over 5 GiB are checked by size at promotion and by SHA-256 when served.
- `model_library.replica_regions` selects a per-region bucket that you create and
  replicate yourself. See `docs/heretic.md` § Model library.

## 🌎 Capacity links in several regions

- One target account can now hold several links (`gpu-launcher-account` v1.1.0+).
  Existing links keep their resource names.
- Fixed: a link outside the install's region applied against the wrong region, and its
  `km destroy --remote` failed silently.
- Linked launches no longer create a budget enforcer (it made the create fail), so they
  have no budget enforcement. See `docs/cross-account-capacity-borrowing.md`.
