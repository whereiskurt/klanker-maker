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

  Curated by hand for v0.11.1: PR #173 (regional model copies, portable GPU
  AMI). v0.11.0's notes (default swap, SCP from config, Wiz Outpost, model
  library) are in that release on GitHub.
-->

## ⚠️ Upgrade notes — read before deploying

**Coming from v0.10.x or older?** Read the
[v0.11.0 notes](https://github.com/whereiskurt/klanker-maker/releases/tag/v0.11.0) first. They
cover default swap, the SCP change and the model library, all included here.

```bash
make build
make build-lambdas
km init --dry-run=false

# only if you use capacity links in another region, with no boxes running on them:
km account add <link> <every flag from enrolment> --external-id <current id> --force --dry-run=false
km account register <link> --aws-profile <home>
km models region add <region> --dry-run=false
km models sync
km init --dry-run=false      # again: remote creates read the link's new version from here
```

- **`km account add --force` does not remember the first run.** Leaving out
  `--provision-network --az-count N` removes the link's network, and leaving out `--external-id`
  mints a new one. Run it without `--dry-run=false` first.
- **Expect warnings if you already have a link in another region.** Its region now counts as a
  library region, so `km doctor`, `km models add` and `km models use` warn until you run
  `km models region add`. Boxes there keep reading the primary library meanwhile.
- No Slack App change, and existing sandboxes are unaffected.

## 🌍 Models waiting in every region you launch in

A GPU box launched through a capacity link now reads the model library from a bucket in its own
region instead of across regions.

```
km models region add <region>     create the regional bucket (dry run by default)
km models sync [model]            copy current models there; a re-run resumes
km models add | use | rm          now keep the regional copies in step
```

- A linked box uses the regional bucket only when the link is on `gpu-launcher-account` v1.3.0,
  and the bucket exists, belongs to your account and grants that link. Otherwise it reads the
  primary, with a warning naming the fix.
- Every call to a regional bucket checks its owner, so nobody can feed your boxes models by
  creating the bucket name first.
- `km doctor` reports missing buckets, stale models and missing grants per region.
- Copies between regions are slow: 55.6 GB took 31 minutes in live testing.
- See `docs/heretic.md` § Model library.

## 🖥️ One GPU profile for every region

`ami: dlami-ubuntu-24.04` picks the newest AWS Deep Learning image in the launch region, so GPU
profiles no longer carry a per-region image ID. The shipped GPU profiles use it.
