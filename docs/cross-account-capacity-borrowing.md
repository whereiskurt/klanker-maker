# Cross-account capacity borrowing

**Phase 126.** Let a SandboxProfile launch its EC2 box into a *different*, pre-linked AWS
account to borrow that account's vCPU quota, while the one km control plane — state,
DynamoDB, budget, `km list`, every bridge — stays in the home account. Motivating fact: a
GPU vCPU quota (`L-DB2E81BA`, "Running On-Demand G and VT instances") can be radically larger
in one account than in the account km actually runs in — enough to fit a `g6e.48xlarge`
that is simply impossible under a smaller home-account quota.

Dormant by default: a profile with no `spec.runtime.launchAccount` is byte-identical to
Phase 125. Nothing about this feature is GPU-specific — the launcher role's
`--instance-types` allowlist is the only thing that scopes a given link to GPU families.

## What this buys, and what it deliberately does not

**Buys:**
- One command pair (`km account add` + `km account register`) turns a second AWS account
  into a bounded landing zone for sandbox EC2 instances.
- A profile opts in with one field (`spec.runtime.launchAccount: <link-name>`); everything
  else — creation, capacity checking, destroy, TTL expiry, `km doctor` — follows the link
  automatically.
- The launcher role in the target account is deliberately narrow: it can launch an
  allowlisted instance type into a pre-provisioned subnet with a required tag, and do
  essentially nothing else. See Security model below.

**Does not buy — do not reach for this feature expecting these:**
- **No second control plane.** There is no second `km init`, no second set of DynamoDB
  tables, Lambdas, bridges, or SES setup in the linked account. `km list`, budget metering,
  Slack/GitHub/HackerOne bridges, and email all continue to operate against the home
  account only.
- **A link is single-region; an account can hold several links.** Each link
  targets one region. To borrow capacity from the same account in a second
  region, enroll a second link (`km account add mgmt-use2 --region us-east-2
  ...`). Links enrolled since `gpu-launcher-account` v1.1.0 carry the link
  name in every resource name; see [Several links in one account](#several-links-in-one-account).
- **No home-account metering on a linked box.** A linked sandbox's Bedrock calls (if
  `--enable-bedrock` was set at enrollment) are **not** metered into the home account's
  budget tables — this is explicit and documented, not an oversight.
- **A linked box runs with a narrower instance role, and loses the integrations that
  depend on it.** A same-account sandbox gets a *per-sandbox* IAM role carrying twelve
  grants. A linked sandbox instead reuses the pre-baked `{prefix}-gpu-box` role that
  `km account add` provisioned, which carries four: read the home artifacts bucket, read/write
  its own results bucket, read its own instance tags, and optional Bedrock. Concretely, on a
  linked box these do **not** work: budget metering, GitHub token fetch, Slack inbound,
  GitHub inbound, Slack transcript upload, sandbox secrets (SOPS), and EventBridge.
  `km shell`, artifact fetch, results upload and model serving all work normally.

  This is not a temporary gap that a wider policy would close. Most of those grants target
  **home-account** resources, and cross-account access needs a resource-based policy on the
  home side — which SQS, S3 and KMS support, but **SSM Parameter Store and DynamoDB do
  not**. The GitHub token (SSM) and the budget/transcript tables (DynamoDB) therefore
  cannot be reached from an account-B role by IAM alone at all. Restoring parity requires
  the box to assume a role back into the home account, which is deliberately out of scope
  for this phase.

  Nor is reuse merely a convention: the launcher role holds neither
  `ec2:CreateSecurityGroup` nor `iam:CreateRole` — its `PassOnlyBoxRole` statement is
  explicit that "the launcher never needs any role-creation permission at all" — so a
  sandbox that tried to create its own pair would fail the apply outright.
- **No Go-side `RunInstances`.** The actual launch stays terragrunt-driven, exactly like
  every other sandbox — a generated Terraform provider `assume_role` block does the
  cross-account work, not a hand-rolled AWS SDK call.

## Enrollment — two commands, two credential sets

Enrollment is deliberately split into two steps because it crosses a trust boundary: the
first step must run with credentials that already exist inside the target account (nothing
in the home account can create a role in an account that doesn't yet trust it); the second
step runs with the home account's own credentials and only ever reads a fragment the first
step already wrote.

### Step 1 — `km account add` (target account's admin credentials)

```bash
km account add mgmt-gpu \
  --aws-profile <target-account-admin-profile> \
  --trust <home-account-id> \
  --instance-types g6e.12xlarge,g6e.48xlarge \
  --provision-network --az-count 2 \
  --dry-run=false
```

This provisions the entire target-account footprint via real Terraform (`terraform apply`,
not a print-only wizard) run with the target account's own admin credentials:

- a bounded **launcher role**, trusted by the three home-account principals that ever need
  to assume it (the operator/local-create identity, the `*-create-handler` Lambda role, and
  the `*-ttl-handler` Lambda role), each trust statement conditioned on `sts:ExternalId`;
- a **permissions-boundaried box role** for the sandbox instance itself;
- a **results bucket** (bucket-owner-enforced, versioned, encrypted) — the box can read and
  write it; the home account can only read it;
- optionally, `--provision-network` — one public subnet **per availability zone** (never a
  single subnet — see below) plus a security group;
- optionally, `--provision-efs` — a target-account-local EFS filesystem for a shared weights
  cache.

`--dry-run` **defaults to true**. A dry run performs `terragrunt init -backend=false` +
`terragrunt validate` against the rendered unit — a real syntactic validation, not a
resource-level plan, because the dry-run path deliberately does not create the state
backend that a real plan would need. Pass `--dry-run=false` to actually apply.

**Why one subnet per AZ, never one subnet total:** a link with a single subnet collapses
the Phase 124 AZ-failover sweep to exactly one attempt, which disables AZ rotation exactly
where GPU capacity exhaustion is worst. `--provision-network --az-count N` always produces
a subnet list, and the link record stores that list — never a single ID.

`km account add` writes a **handoff fragment** to `~/.km/account-links/<name>.link.yaml`
(owner-only permissions, `0600`) carrying every value the second step needs, including the
`ExternalId` in cleartext. Treat this file like a credential — it is one, briefly, until it
is consumed by registration.

**This command's own Terraform state lives in the target account, not the home account.**
`km account add` creates (via the AWS API, before any terragrunt call) an S3 bucket
`tf-{prefix}-linkstate-{target-account-id}-{region-label}` and a DynamoDB lock table
`tf-{prefix}-linklocks-{region-label}`, both in the target account, and stores this link's
state at key `account-links/{name}/terraform.tfstate`. There is **no local Terraform state
anywhere in this project** — enrolling a second link into the same target account reuses the
same bucket and table under a different key. The generated unit directory under
`~/.km/account-links/<name>/` is a regenerable artifact, not the source of truth; the link
record itself carries the backend identifiers, so teardown works even from a fresh clone
with no local unit directory present.

#### If you sign in with IAM Identity Center (SSO), you must pass `--trust-principal`

`km account add` derives the third trusted principal — you, the operator — from the caller
identity it resolves in the target account, re-homing that role name into the home account.
That works for a plain IAM role. It **cannot** work for an IAM Identity Center role, and
enrollment fails fast rather than guessing:

```
cannot derive the operator's principal in account <home>: caller is an IAM Identity Center
(SSO) role (AWSReservedSSO_AdministratorAccess_574bfc731f4810d3); its per-account name hash
and /aws-reserved/sso.amazonaws.com/ path cannot be re-homed into account <home>
```

Two independent reasons, either fatal alone:

1. **The trailing hash is per-account.** The same permission set provisions
   `AWSReservedSSO_AdministratorAccess_<hash>` with a *different* hash in every account, so
   the target account's hash never names a real role in the home account.
2. **The path is dropped.** SSO roles live under `/aws-reserved/sso.amazonaws.com/`; the
   bare `role/<name>` form omits it.

IAM validates principal existence at `CreateRole`, so a guessed ARN doesn't degrade
gracefully — it fails the whole trust policy with `MalformedPolicyDocument`, *after* the
state backend has been provisioned. Hence the fail-fast.

Look up your real home-account ARN:

```bash
aws iam list-roles --profile <home-profile> \
  --path-prefix /aws-reserved/sso.amazonaws.com/ \
  --query "Roles[?starts_with(RoleName,'AWSReservedSSO_<PermissionSet>')].Arn" --output text
```

then add it to the `km account add` invocation:

```bash
--trust-principal arn:aws:iam::<home>:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdministratorAccess_<home-hash>
```

`--trust-principal` replaces **only** the derived operator entry — `{prefix}-create-handler`
and `{prefix}-ttl-handler` are still trusted automatically, so you still get all three. It is
repeatable if more than one operator principal needs access.

If your SSO role names are not stable across permission-set changes, use
`--trust-principal-pattern` instead for an `ArnLike` glob (e.g.
`arn:aws:iam::<home>:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_AdministratorAccess_*`).
That is looser than an exact ARN — it delegates to the account root under an `ArnLike`
condition — so prefer the exact ARN when you can.

**Why this is a hard error and not a warning:** dropping the operator principal would still
leave a link a *remote* create could use, because `{prefix}-create-handler` is trusted
independently. Enrollment would look like it worked. But `km create --local` and — far worse
— `km destroy` run as you, and neither could assume the launcher. A link that cannot be torn
down is precisely the failure this feature exists to avoid.

### Step 2 — `km account register` (home account's credentials)

```bash
km account register mgmt-gpu --aws-profile <home-account-profile>
```

By default this reads `~/.km/account-links/mgmt-gpu.link.yaml` (the fragment `km account
add` just wrote). Run entirely with home-account credentials, it:

- writes the `launch_accounts.mgmt-gpu:` entry into `km-config.yaml`;
- stores the external id as an **SSM SecureString** at
  `/{prefix}/launch-accounts/mgmt-gpu/external-id` — the plaintext value never touches
  `km-config.yaml`, only the parameter *path* does;
- appends **exactly one** read-only statement (`s3:GetObject`, `s3:ListBucket` — never
  `s3:PutObject` or any other write action) to the home artifacts bucket policy, scoped to
  the target account's box role, so a linked sandbox can pull sidecars from home.

If the fragment file is lost, `km account register` also accepts every field as an explicit
flag (`--account-id`, `--launcher-arn`, `--box-role-arn`, `--region`, `--subnet` (repeatable),
`--results-bucket`, `--external-id`, `--efs-id`, `--sg`) as a recovery path — but that path
has no `--az` flag, so a link registered this way needs `availabilityZones` filled in by
hand before it satisfies the create-path's subnet/AZ length-parity check. The primary
`--from-fragment` path is always fully populated.

### Several links in one account

`gpu-launcher-account` v1.0.0 named its resources per account
(`{prefix}-gpu-launcher`, `{prefix}-gpu-box`, `{prefix}-results-<account-id>`),
and the launcher policy is pinned to the link's region, so a target account
could hold one link in one region. A second `km account add` into the same
account failed with `EntityAlreadyExists` on the launcher role and
`BucketAlreadyOwnedByYou` on the results bucket, after its network had already
been built.

Since v1.1.0 a new link's names carry its link name:
`km-gpu-launcher-mgmt-use2`, `km-gpu-box-mgmt-use2`,
`km-results-<account-id>-mgmt-use2`. So one account can hold a link per region,
or several in one region. Because the name lands in IAM and S3 names, a new
link's name must be 1–24 lowercase letters, digits or dashes; `km account add`
rejects anything else before touching AWS.

**Links enrolled under v1.0.0 keep their names.** `km account add --force` and
`km account rm` recognise one by its recorded launcher role ARN, which ends in
exactly `role/{prefix}-gpu-launcher`, and render the unit with an empty suffix.
v1.1.0 with an empty suffix produces v1.0.0's names exactly, so the old link
moves onto v1.1.0 with no resource replaced. It still occupies the
unsuffixed names, so it never collides with a new link.

The home side needs nothing: the create-handler and ttl-handler
`sts:AssumeRole` grants, the artifacts-bucket grant and the create path all
read role ARNs from each link's record, never from a naming pattern.

**Model library (v1.2.0).** `gpu-launcher-account` v1.2.0 adds a read-only
grant on the home model-library bucket, so boxes in a link can load models
from the library (`docs/heretic.md` § Model library). An existing link picks
it up with `km account add <link> ... --force`, then `km account register <link>`;
re-register after every `km init`.

**A link may sit in a different region from the install.** The sandbox
template's provider uses the link's region (`service.hcl` `region_full`, resolved
from the link record) whenever a launch account is set, and the install's own
region otherwise. Until 2026-12-11 it always used the install's region, so a
`mgmt-use2` launch from a us-east-1 install applied against us-east-1 and failed
with `InvalidAMIID.NotFound` / "The zone 'us-east-2a' does not exist". Verified
live with `mgmt-use1` (us-east-1) and `mgmt-use2` (us-east-2) in one account,
one box through each, both reading the home model library.

**No budget enforcer on a linked launch.** `km create` skips the per-sandbox
budget-enforcer Lambda for a linked launch and says so: it is a home-account
Lambda that stops the instance and revokes the sandbox's home role, and a linked
sandbox has neither. (Deploying it anyway failed with `MalformedPolicyDocument`
on the empty role ARN.)

### `km account list` / `km account rm`

```bash
km account list
```

Renders every configured link (name, account id, region, subnet count, results bucket,
external-id **parameter path**) — never the secret value itself.

```bash
km account rm mgmt-gpu --aws-profile <home-account-profile>
```

Home-only by default: removes the artifacts-bucket grant, the SSM parameter, and the
`km-config.yaml` entry, idempotently. It prints a self-contained, pasteable
`terragrunt destroy` command for finishing target-account teardown by hand.

```bash
km account rm mgmt-gpu \
  --aws-profile <home-account-profile> \
  --target-aws-profile <target-account-admin-profile>
```

Adding `--target-aws-profile` also destroys the target-account footprint (launcher role, box
role, network, results bucket) in the same invocation, regenerating the unit directory from
the link record if it's missing locally.

```bash
km account rm mgmt-gpu \
  --aws-profile <home-account-profile> \
  --target-aws-profile <target-account-admin-profile> \
  --purge-backend
```

`--purge-backend` additionally deletes the shared state bucket and lock table — but only
after confirming no *other* configured link still shares them; it refuses and names the
conflicting link otherwise. Reversal (removing a link entirely) is therefore this one
command, run twice at most (once per credential set) if `--target-aws-profile` isn't
supplied up front.

## What the link record contains, and where the external id lives

`km-config.yaml`'s `launch_accounts.<name>:` entry carries only non-secret fields: account
id, region, launcher/box role ARNs, subnet ids + availability zones (index-paired), security
group id, results bucket, EFS id, and the SSM **parameter path** for the external id — never
the external id's value. The value lives exactly one place: an SSM SecureString in the home
account, read at the moment a link is resolved (create, capacity check, destroy, doctor) and
never persisted anywhere else. The handoff fragment `km account add` writes is the one
place the plaintext value ever briefly touches disk, and it is owner-only-permissioned.

## The profile field and the create-time override

```yaml
spec:
  runtime:
    launchAccount: mgmt-gpu
```

`km validate` rejects an unknown link name (naming `km account register`) and rejects
`launchAccount` combined with `spec.network.privateSubnet` in the same profile — a linked
launch's placement always comes from the link, never from the home network's private-subnet
machinery.

```bash
km create profiles/gpu-glm46-48x.yaml --launch-account mgmt-gpu   # override, any name registered
km create profiles/gpu-glm46-48x.yaml --launch-account ""         # explicit empty forces home,
                                                                    # even if the profile names a link
```

`--launch-account` on `km create` and `km capacity` overrides the profile's field; an
explicit empty string forces home placement even against a profile that names a link
(distinguished from the flag simply being absent, which defers to the profile).

## Region, subnets, and security group all come from the link

When `launchAccount` is set, the sandbox's region, subnet list, and availability zones all
come from the link record — **not** from `spec.runtime.region` or the home network's own
subnet resolution. The linked account's VPC id is resolved once per launch (a single
`DescribeSubnets` call against the link's first subnet, using the assumed launcher-role
credentials) so the sandbox's ENI lands in the linked account's real VPC rather than a
disconnected one the launch module would otherwise self-provision.

**Known residual gap:** the link's `SecurityGroupID` (from `km account add
--provision-network`) is not currently reused by the launch path — the EC2 module always
creates its own per-sandbox security group inside whatever VPC it's given, for both home and
linked launches. This is a pre-existing behavior for home launches too (there is no "reuse an
existing SG" input anywhere), so a linked launch behaves consistently, but an operator who
goes looking for their pre-provisioned SG being reused will not find it in use. Non-blocking;
flagged for a future plan.

## Capacity and quota — the gate reads the linked account

`km capacity <profile> --launch-account mgmt-gpu` and the `km create` AZ-ranking sweep both
build a **second**, assumed-role AWS config scoped to the linked account and check *that*
account's GPU vCPU quota and instance-type offerings — not the home account's. A failed
role-assume aborts the check entirely; it never silently falls back to reporting the home
account's headroom. The `km capacity` report header always names which account it checked
(`"home"` or `"<link> (<account-id>)"`), so a linked report can never be misread as a home
one.

The `{prefix}-capacity` DynamoDB table (sticky-AZ history, ICE tracking) stays in the home
account for every launch, home or linked — only the row *key* is namespaced by account id
for a linked launch. Home rows keep their pre-Phase-126 bare key forever; this is
deliberate, because success rows carry no TTL and re-namespacing home "for symmetry" would
orphan months of accumulated AZ-preference history with no way to recover it.

## Teardown — both paths are account-aware

**Operator-initiated (`km destroy`):** before running the home account's own resource-tag
discovery (which structurally cannot see a resource in a different account), `km destroy`
reads the sandbox's DynamoDB row for its `launch_account`. For a linked sandbox, an empty
result from the home-account tag scan is expected, not fatal; the cold-clone fallback path
(used when the local sandbox directory is missing) synthesizes its minimal Terraform
configuration with the link's `assume_role` locals so the destroy still reaches the linked
account. Use `km destroy <id> --remote --yes` — there is no `--force` flag on this command.

**Unattended (TTL expiry):** the expiry Lambda reads the same DynamoDB row and, for a linked
sandbox, renders its destroy-time `main.tf` with a conditional `assume_role` provider block
sourced from the link's own region and the SSM-stored external id — never from the Lambda's
own cold-start environment variables, which are instance-wide and cannot carry a per-sandbox
linked region.

Both paths fail closed on an unknown link name or a failed external-id read (a hard,
logged error) rather than silently rendering a home-account provider that would report
success while the linked instance kept running and billing.

### Teardown refuses rather than reporting a false success

The expiry Lambda destroys with `-lock=false` and learns the account from the sandbox's row, so
three situations used to end in "sandbox resources destroyed" while the instance kept running (all
three found live on 2026-12-11 through a capacity link). Each is now refused:

- **A create is still applying.** The `--remote` starting row carries `status: starting`; until the
  create finishes (or 20 minutes pass, for a create that died) both `km destroy` and the Lambda
  refuse. `km list` shows a box as running as soon as its instance exists, before the apply is done,
  so wait for the create-handler's `created successfully` line.
- **The row cannot be read.** The Lambda no longer falls back to a home-account destroy; it fails,
  and EventBridge retries.
- **The row is gone, but a link's region holds live state for the sandbox**
  (`{prefix}/{link-label}/sandboxes/<id>/terraform.tfstate` with resources). The error names the
  key and the link. A link in the home region shares the home label, so this case cannot catch it.

Recovery in every case: `km destroy <id> --remote=false --yes` from the laptop, or restore the row
with `launch_account` set (and a `created_at`) and destroy again.

## `km doctor` — four new checks

All four are read-only, and all four **skip silently with zero AWS calls** when no
`launch_accounts` links are configured:

| Check | What it means when it fails |
|---|---|
| **Launch Account Links** | A configured link is structurally incomplete (missing launcher ARN, region, subnets, external-id parameter path, box role ARN, or results bucket), or has a subnet/AZ list length mismatch, or has exactly one subnet (which collapses AZ rotation to a single attempt). Pure config check, no AWS call. |
| **Launch Account Assumable** | The launcher role in the target account cannot actually be assumed — a broken trust policy, an expired/rotated external id, or a deleted role. This check forces real credential resolution (not just config construction) so a lazily-cached, never-actually-contacted credentials provider can't report a false healthy. A failed external-id SSM read is reported distinctly from a failed role-assume, so an operator can immediately tell which one to fix. |
| **Launch Account Artifacts Grant** | The home artifacts bucket's read-only grant for a link's box role is missing, or — more seriously — has been widened beyond exactly `s3:GetObject`/`s3:ListBucket`. Any other action present on that statement is flagged, whether or not it looks like an obvious write verb. |
| **Launch Account Orphan Instances** | A linked-account EC2 instance carrying the `km:sandbox-id` tag has no matching row in the home account's sandbox inventory — a leaked/unreaped instance that `km list` cannot see and that is billing silently. A link that can't be reached (broken assume, describe failure) is reported as its own distinct "could not check" case, never folded into a false "no orphans found." |

## Security model, stated plainly

- **The target account is exempt from Service Control Policies.** SCPs attach at the
  organization or organizational-unit level and simply do not apply to an org **management**
  account, and in general do not constrain a designated target account the way they would a
  normal member account under an SCP-enforcing OU. km's own SCP guardrails (`km bootstrap
  --shared-secrets-key`-style protections, the `--include-scp` machinery elsewhere in this
  project) provide **zero** additional containment here.
- **The launcher role's own IAM policy is therefore the entire security boundary.** There is
  no second layer to catch a policy defect — this is the single most important fact about
  this feature's security posture. The policy is deliberately narrow: it can launch an
  allowlisted instance type into a specific tagged subnet with a required resource tag, pass
  only the box role, and manage the lifecycle only of resources it tagged itself. It has no
  `iam:CreateRole`/`iam:PutRolePolicy` (cannot self-escalate), no `organizations:*` access
  (relevant specifically because a management-account target has that API surface to
  accidentally grant), and no S3 access beyond the one narrow cross-account artifacts grant
  (which lives on the home bucket's policy, not the launcher's own policy).
- **The external id is the confused-deputy protection**, required on every `AssumeRole`
  call into the launcher role, exactly matching AWS's documented purpose for it.
- **The box role is capped by a permissions boundary** that shares its statement list with
  the role's own inline policy by construction, so the boundary cannot silently drift looser
  or tighter than the policy it's meant to cap.
- **Every cross-account data path is read-only in both directions.** Box → home: read-only
  on the artifacts bucket (no `PutObject`). Home → box: read-only on the linked account's
  results bucket. The only read-write path is box → its own results bucket, entirely within
  the linked account.

### Operator-safety note: avoid enrolling an organization management account

Enrolling an organization **management** account as the target is technically possible but
**discouraged**. Because SCPs never apply to the management account, the "SCP is a second
containment layer" assumption that holds elsewhere in this project's threat model does not
hold here at all — the launcher role's own policy becomes not just *the* primary boundary
but the *only* one, with no structural backstop if that policy is ever widened by mistake.
AWS's own guidance is to keep workloads out of the management account entirely. km's current
self-enrollment guard only catches the degenerate case of `--trust` naming the same account
`km account add` is being run against; nothing today warns an operator that their chosen
target happens to be the management account. **Prefer a dedicated member account** for
capacity borrowing whenever one is available. This is documented here as an explicit
operator caveat, not resolved in code by this phase — a follow-up warning in `km account
add`/`km doctor` is a reasonable future addition.

## How km refuses to build in the wrong account

The sandbox terragrunt template decides whether to assume the launcher role by reading a
single local:

```hcl
launch_account    = try(local.svc_config.locals.launch_account, "")
assume_role_block = local.launch_account != "" ? "...assume_role..." : ""
```

That `try(..., "")` is what makes the feature dormant for every pre-126 profile — but it is
also structurally **fail-open**. It cannot distinguish *"no launch account was requested"*
from *"a launch account was requested and went missing somewhere in the pipeline."* Both
evaluate to the empty string, and the empty string means **use the home account's
credentials**.

For a feature whose whole purpose is placing an expensive instance in one specific account,
a silent home-account fallback is worse than any error: `km create` reports success,
`km list` shows a healthy sandbox, and the only way to notice is to audit resources by hand.

Live UAT hit precisely this. `--launch-account` is a CLI override that lived only in the
resolved launch target and was never written back onto the profile, so the profile uploaded
to S3 carried no `launchAccount`. The create-handler Lambda re-compiles from that profile,
produced a `service.hcl` with none of the three locals, and every resource was built in the
home account while both `km create` and `km destroy` reported success.

Two guards now close this:

1. **The resolved link name is persisted onto the profile** before serialization, and the
   presence of a launch account forces the merged-marshal upload path. The raw-bytes
   shortcut can no longer drop a flag-supplied link.
2. **`km create` asserts the emitted `service.hcl` actually declares the resolved link**, on
   both the local and remote paths, and aborts before any apply if it does not. Because the
   create-handler Lambda runs `km create` internally, it inherits the same guard.

If you ever see that assertion fire, it is a bug in km rather than a misconfiguration —
please report it with the profile used. What it is protecting you from is a sandbox built
in the wrong account that looks entirely healthy.

## Cost

An unreaped GPU box in the linked account bills continuously in an account the home
inventory's `km list` does not enumerate at all — this is exactly what the **Launch Account
Orphan Instances** doctor check exists to catch, and exactly why REQ-126-TEARDOWN (both the
operator destroy path and unattended TTL expiry being fully account-aware) is treated in this
project as non-optional rather than a nice-to-have. There is no cost surfaced by `km status`
or budget tooling for a linked box today — home-account budget metering explicitly does not
extend across the account boundary — so `km doctor`'s orphan check and disciplined TTLs are
the only safety nets.

## Deploy surface

Get this right — deploy-surface mistakes are this project's single most common source of
"code is correct but the running install doesn't reflect it" incidents.

| Change | Command(s) | Why |
|---|---|---|
| `km account add/register/list/rm`, the `--launch-account` flags, and the create-flow wiring | `make build` | Pure operator-binary changes — no Lambda, no schema-on-write DDB change, no Terraform module change to apply from the home side. |
| `spec.runtime.launchAccount` reaching a **remote** `km create` | `make build` **then** `make build-lambdas` **then** `km init --dry-run=false` | The create-handler Lambda validates and compiles the profile using its own bundled `toolchain/km` binary — a stale bundle silently rejects or ignores the new field on remote creates even though local creates already work. This is a full apply, not `--sidecars` (which does not refresh the create-handler's bundled toolchain). |
| The expiry-Lambda cross-account teardown path (`KM_LAUNCH_ACCOUNTS`, the `sts:AssumeRole` and `ssm:GetParameter`/`kms:Decrypt` grants) | `make build-lambdas` **then** `km init --dry-run=false` | This changes both a Lambda environment block and an IAM policy on the ttl-handler role — both require a full terragrunt apply. `--sidecars` updates neither. |
| The **create-handler**'s matching `sts:AssumeRole` + external-id grants | `km init --dry-run=false` (or `km init --only create-handler`) | Cross-account assume needs BOTH sides. `km account add` writes account B's launcher **trust** policy naming the create-handler; this is the account-A **permission** half. Without it every remote cross-account create fails with `AccessDenied ... not authorized to perform: sts:AssumeRole`. Both policies are `count`-gated on `launch_accounts_json`, so a dormant install emits nothing. |
| The target account's launcher/box roles, network, and results bucket | `km account add ... --dry-run=false` (run once, at enrollment) | Provisioned by terraform running directly against the target account, driven entirely by `km account add` — **never** by `km init`, which never touches the target account at all. This is the same standalone-provisioning shape `km cluster add` already uses. |

**Ordering constraint:** rebuild the operator binary (`make build`) before running any
`km init` apply in this phase — `km init` itself is driven by the operator binary, so a
stale binary silently skips whatever it doesn't yet know to emit.

**Ordering constraint — re-run `km account register` after every `km init`.** The
launch-account read grant on the home artifacts bucket is added *imperatively* by
`km account register`, but that bucket's policy is owned *declaratively* by
`infra/modules/ses/v2.0.0` (whose own comment notes only one `aws_s3_bucket_policy` can
exist per bucket). Any `km init` therefore reconciles the policy and **erases the grant**,
after which a cross-account box cannot read its profile or sidecars from the home bucket at
boot. `km doctor`'s "Launch Account Artifacts Grant" check catches it, and re-running
`km account register <name>` restores it idempotently. The durable fix is to move the grant
into that policy document; until then the correct sequence is always:

```bash
km init --dry-run=false
km account register <name> --from-fragment ~/.km/account-links/<name>.link.yaml
km doctor 2>&1 | grep "Launch Account"     # expect all four green
km create ... --launch-account <name>
```

**Regional model library (`gpu-launcher-account` v1.3.0).** v1.3.0 lets a link's boxes
read the model library bucket in the link's region. Upgrading a link: with no running
boxes on it, `km account add <link> --force`, then `km account register <link>` (which
writes the link's grant on the regional bucket; `km account rm` revokes it). A linked
launch uses the regional bucket only when the link is v1.3.0 or later, the bucket exists
and is owned by the application account, and its policy carries the link's grant;
otherwise it reads the primary and warns with the fix. After upgrading and registering
the links, run `km init --dry-run=false` again: a remote `km create` decides from
`toolchain/km-config.yaml`, which only a full `km init` uploads, so a `km init` that ran
before `km account register` leaves the create-handler seeing the link at its old version,
and remote linked creates keep reading the primary. On an install that already has a link,
the link's region is a library region as soon as the new `km` runs; until
`km models region add <region>` creates its bucket, `km doctor` WARNs, `km models add/use`
print a regional warning, and home creates in that region make one HeadBucket and warn.
That is expected: run `km models region add <region> --dry-run=false`, or ignore it. See
`docs/heretic.md` § Regions.

**Sidecar-only (`km init --sidecars`) is not sufficient for any of the above.** Nothing in
this phase changed a sandbox-side helper binary; every change here is either operator-binary,
Lambda + IAM, or target-account Terraform.

Existing sandboxes are unaffected by any of the above — this phase only changes what a
**new** `km create`/`km destroy` does, not anything about an already-running box.

## See also

- `docs/superpowers/specs/2026-06-29-cross-account-gpu-launch-design.md` — the original design
  spec and its 2026-08-22 re-verification (corrections C1–C5).
- `.planning/phases/126-cross-account-capacity-borrowing-launch-sandboxes-into-a-lin/126-UAT.md`
  — the pre-flight gate record and the live verification checklist/results.
- `docs/operational-gotchas.md` § AZ failover + capacity feasibility — the Phase 124 sweep
  this phase's capacity gate reuses.
