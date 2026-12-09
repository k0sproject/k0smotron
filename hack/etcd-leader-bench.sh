#!/usr/bin/env bash
# Compares how disruptive control plane rollouts are for etcd between two controller builds.
#
# Each ref is built into its own image once. Runs alternate between both builds (base, candidate,
# base, ...) so a slower machine at some point affects both equally. Every run is a plain
# `make e2e TEST_NAME=TestEtcdLeaderBench` from the current tree; only the controller image changes.
#
# Usage: hack/etcd-leader-bench.sh [base-ref] [candidate-ref]
#   RUNS=3          runs per variant
#   ROLLOUTS=2      rollouts measured per run
#   REPLICAS=5      control plane replicas
#   WORST_CASE=true before every removal, move the etcd leadership to the machine an age based
#                   selection removes
#   OUT=_artifacts/etcd-bench   where the results go
set -euo pipefail

BASE_REF=${1:-main}
CANDIDATE_REF=${2:-HEAD}
RUNS=${RUNS:-3}

ROOT=$(git rev-parse --show-toplevel)
OUT=${OUT:-$ROOT/_artifacts/etcd-bench}
# clusterctl needs absolute paths for the artifacts folder.
mkdir -p "$OUT" && OUT=$(cd "$OUT" && pwd)
IMG=quay.io/k0sproject/k0smotron:latest
WORKTREES=$(mktemp -d)

export BENCH_ROLLOUTS=${ROLLOUTS:-2}
export BENCH_REPLICAS=${REPLICAS:-5}
export BENCH_FORCE_LEADER_ON_OLDEST=${WORST_CASE:-false}

cleanup() {
  for v in base candidate; do
    git -C "$ROOT" worktree remove --force "$WORKTREES/$v" 2>/dev/null || true
  done
  rm -rf "$WORKTREES"
}
trap cleanup EXIT

build() {
  local variant=$1 ref=$2
  echo "==> Building $variant image from $ref ($(git -C "$ROOT" rev-parse --short "$ref"))"
  git -C "$ROOT" worktree add --detach "$WORKTREES/$variant" "$ref" >/dev/null
  make -C "$WORKTREES/$variant" docker-build IMG="k0smotron-bench:$variant"
}

build base "$BASE_REF"
build candidate "$CANDIDATE_REF"

for run in $(seq 1 "$RUNS"); do
  for variant in base candidate; do
    echo "==> Run $run/$RUNS: $variant"
    docker tag "k0smotron-bench:$variant" "$IMG"
    artifacts="$OUT/artifacts/$variant-$run"
    mkdir -p "$artifacts"
    before=$(docker ps -aq --filter label=io.x-k8s.kind.cluster)
    BENCH_VARIANT=$variant BENCH_OUTPUT="$OUT/$variant-$run.json" \
      make -C "$ROOT" e2e TEST_NAME=TestEtcdLeaderBench ARTIFACTS="$artifacts" >"$artifacts/test.log" 2>&1 ||
      echo "    run failed, see $artifacts/test.log"
    # A run that fails during setup leaves its kind cluster behind, and the next run cannot bind the same ports.
    for c in $(docker ps -aq --filter label=io.x-k8s.kind.cluster); do
      grep -qx "$c" <<<"$before" || docker rm -f -v "$c" >/dev/null 2>&1 || true
    done
  done
done

if jq -e -s 'any(.[]; .leaderInfoAvailable == false)' "$OUT"/*.json >/dev/null 2>&1; then
  echo "WARNING: some runs had no EtcdMember reporting status.isLeader, check BENCH_K0S_DOWNLOAD_URL"
fi

echo
echo "base=$BASE_REF candidate=$CANDIDATE_REF runs=$RUNS rollouts/run=$BENCH_ROLLOUTS replicas=$BENCH_REPLICAS worst-case=$BENCH_FORCE_LEADER_ON_OLDEST"
echo "Mean per rollout:"
for variant in base candidate; do
  files=("$OUT/$variant"-*.json)
  [ -e "${files[0]}" ] || { echo "  $variant: no results" >&2; continue; }
  jq -s --arg v "$variant" '
    [.[].rollouts[]] as $r | ($r | length) as $n |
    def avg(f): ([$r[] | f] | add / $n * 100 | round / 100);
    {
      variant: $v,
      rollouts: $n,
      elections: avg(.elections),
      forcedTransfers: avg(.forcedTransfers),
      termDelta: avg(.termDelta),
      noLeaderSamples: avg(.noLeaderSamples),
      probeErrors: avg(.probeErrors),
      probeP99Ms: avg(.probeP99Ms),
      probeMaxMs: avg(.probeMaxMs),
      durationSeconds: avg(.durationSeconds)
    }' "${files[@]}"
done | jq -rs '
  select(length > 0) |
  (.[0] | keys_unsorted) as $k |
  ($k | join("\t")), (.[] | [.[$k[]]] | map(tostring) | join("\t"))
' | column -t
