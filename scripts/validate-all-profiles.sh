#!/usr/bin/env bash
# scripts/validate-all-profiles.sh — Phase 92 hard gate (updated Phase 122 Plan 02).
#
# Validates every concrete leaf profile in the 28-entry Profile Inventory using
# `km validate`. Exits non-zero on any failure. Single source of truth for the
# inventory: 5 composed leaves (learner/desktop/github/h1/spot) + 1 Phase 125
# private-subnet demo leaf + 1 egress-deny-lists demo leaf + 1 Wiz Sensor demo
# leaf + 1 Phase 127 MITM intercepts demo leaf + 1 Phase 132 exec-capture UAT
# leaf (vulnhunt) + 8 pkg/profile/builtins entries + 10 GPU leaves (7 serving
# profiles + 3 Qwen3.8-oblit variants).
#
# profiles/base/** is intentionally EXCLUDED (recursive): abstract base fragments
# live there (including the new profiles/base/os/ and profiles/base/gpu/ subdirs)
# and deliberately omit required fields that concrete leaves supply via extends.
# km validate already prints a "SKIP" message for metadata.abstract:true files;
# this script skips them entirely to keep output clean and avoid false failures.
# (The base/ directory is created by Phase 117 Plan 04; base/os/ by Phase 120 Plan 01;
#  base/gpu/ by Phase 122 Plan 02.)
#
# Usage: bash scripts/validate-all-profiles.sh
# Requires: km binary built (./km) — call `make build` first if needed.

set -euo pipefail

KM_BIN="${KM_BIN:-./km}"
if [[ ! -x "$KM_BIN" ]]; then
  echo "ERROR: km binary not found at $KM_BIN. Run 'make build' first." >&2
  exit 2
fi

# Print skip lines for all profiles/base/**/*.yaml fragments (recursive).
# This covers both profiles/base/*.yaml (existing knob fragments) AND the new
# profiles/base/os/*.yaml subdir introduced in Phase 120 Plan 01.
# These are abstract base definitions (metadata.abstract: true) that must NOT
# be validated standalone — they are only valid when merged into a leaf profile.
# Guard: the profiles/base/ directory may not exist yet on fresh checkouts.
if [ -d profiles/base ]; then
  while IFS= read -r frag; do
    printf '  skip  %s (base fragment — validated only when merged into a leaf)\n' "$frag"
  done < <(find profiles/base -name '*.yaml' | sort)
fi

PROFILES=(
  profiles/learner.yaml
  profiles/desktop.yaml
  profiles/github.yaml
  profiles/h1.yaml
  profiles/spot.yaml
  profiles/dc35-k8build.yaml
  profiles/private-subnet.yaml  # Phase 125
  profiles/deny-layered.yaml    # egress deny lists
  profiles/wiz-demo.yaml        # Wiz Runtime Sensor demo (base/security/wiz)
  profiles/mitm-demo.yaml       # Phase 127/129 MITM intercepts demo (base/mitm-rickroll)
  profiles/vulnhunt.yaml        # Phase 132 exec-capture UAT leaf (VulnHunter vs defcon.run.34)
  profiles/brokered-secrets-demo.yaml         # Phase 133 brokered secrets: per-consumer grants
  profiles/brokered-secrets-initcmd-demo.yaml # Phase 133 brokered secrets: non-agent consumer via km-env --only
  pkg/profile/builtins/ao.yaml
  pkg/profile/builtins/codex.yaml
  pkg/profile/builtins/hardened.yaml
  pkg/profile/builtins/learn.yaml
  pkg/profile/builtins/open-dev.yaml
  pkg/profile/builtins/restricted-dev.yaml
  pkg/profile/builtins/sealed.yaml
  # Phase 122 Plan 02: 7 GPU serving leaves (profiles/base/gpu/serve abstract fragment excluded)
  profiles/gpu-qwen-12x.yaml
  profiles/gpu-llama-12x.yaml
  profiles/gpu-qwen-48x.yaml
  profiles/gpu-llama-48x.yaml
  profiles/gpu-glmair-12x.yaml
  profiles/gpu-kimidev-12x.yaml
  profiles/gpu-glm46-48x.yaml
  # Qwen3.8-27B-OBLITERATED, S3-staged weights. BF16 needs a 4-GPU shape (g6e
  # primary + L4 fallback); the FP8 repack fits one L40S on g6e.4xlarge.
  profiles/gpu-qwen38-oblit-12x.yaml
  profiles/gpu-qwen38-oblit-12x-l4.yaml
  profiles/gpu-qwen38-oblit-fp8-4x.yaml
  # Heretic abliteration workbench: one L40S, km-serve / heretic / km-refusal-test.
  profiles/gpu-heretic-4x.yaml
)

fail=0
for p in "${PROFILES[@]}"; do
  if "$KM_BIN" validate "$p" >/tmp/km-validate-$$.out 2>&1; then
    printf '  ok    %s\n' "$p"
  else
    printf '  FAIL  %s\n' "$p" >&2
    cat /tmp/km-validate-$$.out >&2
    fail=1
  fi
done
rm -f /tmp/km-validate-$$.out

if [[ $fail -ne 0 ]]; then
  echo "" >&2
  echo "validate-all-profiles: at least one profile failed km validate" >&2
  exit 1
fi
echo "validate-all-profiles: all ${#PROFILES[@]} profiles valid"
