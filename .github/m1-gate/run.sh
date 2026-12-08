#!/usr/bin/env bash
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
# Runs the validator catalog's acceptance matrix through `bin/nvkr validators
# run` on this host: both shipped nvkectl suites from build-first and from an
# existing Run, then each failure case. Every case keeps its ValidationResult
# (record.json), output (output.log), exit status and leftovers under
# .nvkr/m1-gate/results/<case>/, and is checked against its expected exit
# status, result status and cleanup. The summary goes to summary.md and, in
# GitHub Actions, to the job summary. Exits 1 if any case differs.
#
# Inputs: NVKE_COMMIT, NVKE_TREE and NVKE_SOURCE_DATE_EPOCH select the NVKE
# source to build and test. The catalog under test is a generated copy; the
# maintained catalog is not modified.
set -uo pipefail

cd "$(dirname "$0")/../.." || exit 2
[[ $NVKE_COMMIT =~ ^[0-9a-f]{40}$ && $NVKE_TREE =~ ^[0-9a-f]{40}$ && $NVKE_SOURCE_DATE_EPOCH =~ ^[0-9]+$ ]] || {
  echo "NVKE_COMMIT and NVKE_TREE must be 40-hex object names and NVKE_SOURCE_DATE_EPOCH an integer" >&2
  exit 2
}
ARCH=$(go env GOARCH)
PLATFORM=linux/$ARCH
TOOLCHAIN=golang@sha256:6c84d962396dfb090cedb41e7ec9e9f979888641bb159a317a2bcb11c4f99bd5 # golang 1.27.4
UTILITY=golang@sha256:5bc7f572bbaa98885a3a1fd9c0aa76b59e3e14e8628bfc316bbfd0c701e4818c   # golang 1.27.2
# Paths stay relative to the checkout: NVKR refuses absolute Definition and
# Environment paths.
W=.nvkr/m1-gate
R=$W/results
SHIPPED=inputs/testing/validator-catalog
mkdir -p "$R"

{
  echo "nvkr: $(git rev-parse HEAD)"
  echo "nvke: $NVKE_COMMIT (tree $NVKE_TREE)"
  echo "platform: $PLATFORM"
  echo "runner: ${RUNNER_NAME:-local} $(uname -srm)"
  docker version --format 'docker: client {{.Client.Version}}, server {{.Server.Version}}'
  df -h . | tail -1
} | tee "$R/environment.txt"

# inputs <dir> <commit> <tree> <epoch> writes a Definition, Environment and
# source catalog that build nvkectl for this platform from one NVKE commit.
inputs() {
  local dir=$1 commit=$2 tree=$3 epoch=$4
  mkdir -p "$dir/catalog"
  cat >"$dir/definition.json" <<EOF
{"apiVersion":"nvkr.dev/definition/v5","kind":"Definition","metadata":{"name":"m1-gate"},
 "catalog":{"base":"./catalog"},
 "outputs":[{"name":"nvkectl","components":["nvkectl"],"format":"executable","platform":"$PLATFORM"}]}
EOF
  cat >"$dir/environment.json" <<EOF
{"apiVersion":"nvkr.dev/environment/v1","kind":"Environment","metadata":{"name":"m1-gate"},
 "toolchainAccess":{"publicRoots":["docker.io/library/golang"]},
 "utilityContainer":"$UTILITY","utilityPlatform":"$PLATFORM","runtime":{"runtime":"docker"}}
EOF
  cat >"$dir/catalog/pins.lock.yaml" <<EOF
apiVersion: nvkr.dev/lock/v1
kind: PinLock
pins:
  nvke-cli:
    commit: $commit
    sourceDateEpoch: $epoch
    tag: $commit
    treeHash: $tree
EOF
  cat >"$dir/catalog/registry.yaml" <<EOF
{"apiVersion":"nvkr.dev/catalog/v3","kind":"SourceBuildRegistry","metadata":{"name":"m1-gate"},
 "sources":{"nvke-cli":{"repo":"https://github.com/dsx-ai-factory/nvke","toolchainImage":"$TOOLCHAIN",
  "vendorCommand":["bash","-euc","export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=; cd cli; timeout --kill-after=10s 540s go mod download; GOPROXY=off timeout --kill-after=10s 60s go mod verify; GOPROXY=off timeout --kill-after=10s 180s go mod vendor"]}},
 "components":{"nvkectl":{"fromSource":true,"source":"nvke-cli","cgo":false,"platforms":["$PLATFORM"],
  "outputType":"host-package","artifactPath":"cli/bin/nvkectl","writeDir":"cli/bin",
  "versionStamp":{"NKECTL_VERSION":"{{.Commit}}","NKECTL_COMMIT":"{{.Commit}}","NKECTL_DATE":"{{.Date}}"},
  "buildCommand":["bash","-euc","export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=-mod=vendor; export NVKECTL_VERSION=\$NKECTL_VERSION NVKECTL_COMMIT=\$NKECTL_COMMIT NVKECTL_DATE=\$NKECTL_DATE; make -C cli build NVKECTL_TREE=clean"]}}}
EOF
}

# catalog <name> <sed expression> copies the shipped registrations and edits
# the contract registration, for one failure case.
catalog() {
  local dir=$W/catalogs/$1
  mkdir -p "$dir"
  cp -R "$SHIPPED/nvke" "$dir/"
  sed -i -e "$2" "$dir/nvke/nvkectl/contract.yaml"
  if cmp -s "$SHIPPED/nvke/nvkectl/contract.yaml" "$dir/nvke/nvkectl/contract.yaml"; then
    echo "catalog $1: the edit changed nothing" >&2
    exit 2
  fi
  echo "$dir"
}

inputs "$W/inputs" "$NVKE_COMMIT" "$NVKE_TREE" "$NVKE_SOURCE_DATE_EPOCH"

# A broken executable: the same NVKE commit plus one commit whose nvkectl exits
# 7 at once. Fixed author and dates make that commit reproducible. A Git
# insteadOf override serves it from a local clone, as the local demo does;
# the catalog names the public repository unchanged.
# The insteadOf override needs an absolute path.
BROKEN=$PWD/$W/nvke-broken
BROKEN_EPOCH=1796169600
git clone -q --filter=blob:none --no-checkout https://github.com/dsx-ai-factory/nvke "$BROKEN"
git -C "$BROKEN" checkout -q "$NVKE_COMMIT"
sed -i 's/^func main() {$/func main() {\n\tos.Exit(7)/' "$BROKEN/cli/cmd/nvkectl/main.go"
grep -q 'os.Exit(7)' "$BROKEN/cli/cmd/nvkectl/main.go" || { echo "could not break nvkectl" >&2; exit 2; }
GIT_AUTHOR_NAME=m1-gate GIT_AUTHOR_EMAIL=m1-gate@example.invalid GIT_AUTHOR_DATE="@$BROKEN_EPOCH +0000" \
  GIT_COMMITTER_NAME=m1-gate GIT_COMMITTER_EMAIL=m1-gate@example.invalid GIT_COMMITTER_DATE="@$BROKEN_EPOCH +0000" \
  git -C "$BROKEN" -c commit.gpgsign=false commit -q -am "test: nvkectl exits 7"
inputs "$W/inputs-broken" "$(git -C "$BROKEN" rev-parse HEAD)" "$(git -C "$BROKEN" rev-parse 'HEAD^{tree}')" "$BROKEN_EPOCH"

# Failure-case registrations, each one edit of the shipped contract suite.
WRONG_VERSION=$(catalog wrong-version 's/NVKECTL_EXPECTED_VERSION: .*/NVKECTL_EXPECTED_VERSION: v9.9.9-negative/')
MISSING_ENTRYPOINT=$(catalog missing-entrypoint 's/^  - test-artifact$/  - test-artifact-missing/')
UNKNOWN_OUTPUT=$(catalog unknown-output 's/^    output: nvkectl$/    output: nvkectl-missing/')
UNSUPPORTED=$(catalog unsupported-capability 's/capabilities: \[docker\]/capabilities: [docker, gpu]/')
TIMEOUT=$(catalog timeout 's/^timeout: .*/timeout: 2s/')
LAUNCH_ERROR=$(catalog launch-error '/^command:$/,/^environment:$/c\command: [nvkr-no-such-command]\nenvironment:')
NO_TESTS=$(catalog no-tests 's/GO_TEST_FLAGS=\(.*\)$/GO_TEST_FLAGS=\1 -run=^$/')

DEF=(--definition "$W/inputs/definition.json" --environment "$W/inputs/environment.json")
RUN=.nvkr/runs/m1-gate-build
results=()

# run <case> <args...> runs validators run, keeping its record, output, exit
# status and the inspect of every validation container it starts.
run() {
  local name=$1 out=$R/$1
  shift
  mkdir -p "$out"
  bin/nvkr validators run "$@" >"$out/record.json" 2>"$out/output.log" &
  local nvkr=$!
  echo "$nvkr" >"$out/pid"
  while kill -0 "$nvkr" 2>/dev/null; do
    for c in $(docker ps --filter name=-validation --format '{{.Names}}'); do
      [ -f "$out/inspect-$c.json" ] || docker inspect "$c" >"$out/inspect-$c.json" 2>/dev/null
    done
    sleep 1
  done
  wait "$nvkr"
  echo $? >"$out/exit"
  docker ps -a --filter name=-validation --format '{{.Names}} {{.Status}}' >"$out/leftover-containers"
  ls -A .nvkr/validations 2>/dev/null >"$out/leftover-workspaces"
}

# triggered <case> <action> <args...> runs validators run and, once the first
# suite's offline test container is running, interrupts it or changes the
# staged executable.
triggered() {
  local name=$1 action=$2 c=
  shift 2
  run "$name" "$@" &
  local runner=$!
  for _ in $(seq 1200); do
    c=$(docker ps --filter name=-validation --filter network=none --format '{{.Names}}' | head -1)
    [ -n "$c" ] && break
    sleep 0.5
  done
  sleep 3
  echo "trigger $action on ${c:-no container} at $(date -u +%T)" >"$R/$name.trigger"
  case $action in
    sigint) kill -INT "$(cat "$R/$name/pid")" ;;
    sigterm) kill -TERM "$(cat "$R/$name/pid")" ;;
    change)
      f=$(find .nvkr/validations -path "*/inputs/executable/nvkectl" -type f | head -1)
      chmod u+w "$f" && printf x >>"$f" && echo "changed $f" >>"$R/$name.trigger" ;;
  esac
  wait "$runner"
}

# expect <case> <exit> <status> <suite statuses> checks a case: its exit
# status, the record's overall status ("none" when no record is printed), each
# suite's status in order, that every started suite cleaned up, and that no
# container or workspace was left.
expect() {
  local name=$1 want_exit=$2 want_status=$3 want_suites=$4 out=$R/$1 got
  got=$(python3 -I - "$out" <<'EOF'
import json, sys
out = sys.argv[1]
code = open(out + "/exit").read().strip()
try:
    record = json.load(open(out + "/record.json"))
except (OSError, ValueError):
    print(code, "none", "-", "-")
    raise SystemExit
suites = record.get("suites") or []
statuses = ",".join(str((s.get("results") or {}).get("status")) for s in suites) or "-"
cleanup = "ok" if all((s.get("cleanup") or {}).get("state") in ("complete", "not-required") for s in suites) else "incomplete"
print(code, record.get("status"), statuses, cleanup)
EOF
)
  read -r code status suites cleanup <<<"$got"
  local verdict=pass
  [ "$code" = "$want_exit" ] && [ "$status" = "$want_status" ] && [ "$suites" = "$want_suites" ] || verdict=FAIL
  [ "$cleanup" = ok ] || [ "$cleanup" = - ] || verdict=FAIL
  [ -s "$out/leftover-containers" ] && verdict=FAIL
  [ -s "$out/leftover-workspaces" ] && verdict=FAIL
  results+=("| $name | $verdict | $code (want $want_exit) | $status (want $want_status) | $suites (want $want_suites) | $cleanup |")
}

# Passing routes: build first, then the same Run again.
run build-first "${DEF[@]}" --attempt m1-gate-build nvke/nvkectl
expect build-first 0 passed passed,passed
run existing-run --run "$RUN" nvke/nvkectl
expect existing-run 0 passed passed,passed

# Broken executable, built from the broken commit.
GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0="url.$BROKEN.insteadOf" GIT_CONFIG_VALUE_0=https://github.com/dsx-ai-factory/nvke \
  run broken-executable --definition "$W/inputs-broken/definition.json" --environment "$W/inputs-broken/environment.json" \
  --attempt m1-gate-broken nvke/nvkectl/contract
expect broken-executable 21 failed failed

# Registration-driven failures against the existing Run.
run wrong-version --validator-catalog "$WRONG_VERSION" --run "$RUN" nvke/nvkectl/contract
expect wrong-version 21 failed failed
run missing-entrypoint --validator-catalog "$MISSING_ENTRYPOINT" --run "$RUN" nvke/nvkectl/contract
expect missing-entrypoint 21 failed failed
run unknown-output --validator-catalog "$UNKNOWN_OUTPUT" --run "$RUN" nvke/nvkectl/contract
expect unknown-output 22 none -
run launch-error --validator-catalog "$LAUNCH_ERROR" --run "$RUN" nvke/nvkectl/contract
expect launch-error 21 execution-error execution-error
run no-tests --validator-catalog "$NO_TESTS" --run "$RUN" nvke/nvkectl/contract
expect no-tests 21 failed failed
run timeout --validator-catalog "$TIMEOUT" --run "$RUN" nvke/nvkectl/contract
expect timeout 31 execution-error execution-error

# An unsupported capability is refused before any build: no Run is created.
run unsupported-capability --validator-catalog "$UNSUPPORTED" "${DEF[@]}" --attempt m1-gate-unsupported nvke/nvkectl/contract
expect unsupported-capability 29 none -
if [ -e .nvkr/runs/m1-gate-unsupported ]; then
  results+=("| unsupported-capability-no-build | FAIL | a Run was created | | | |")
else
  results+=("| unsupported-capability-no-build | pass | no Run created | | | |")
fi

# Interruption and changed bytes while the first suite's test container runs.
triggered sigint sigint --run "$RUN" nvke/nvkectl/contract nvke/nvkectl/cli
expect sigint 31 canceled execution-error,None
triggered sigterm sigterm --run "$RUN" nvke/nvkectl/contract
expect sigterm 31 canceled execution-error
triggered changed-bytes change --run "$RUN" nvke/nvkectl/contract
expect changed-bytes 22 execution-error execution-error

{
  echo "## M1 gate: $PLATFORM"
  echo
  echo "NVKE \`$NVKE_COMMIT\`, NVKR \`$(git rev-parse --short HEAD)\`."
  echo
  echo "| Case | Verdict | Exit | Status | Suites | Cleanup |"
  echo "|---|---|---|---|---|---|"
  printf '%s\n' "${results[@]}"
} >"$R/summary.md"
cat "$R/summary.md"
[ -n "${GITHUB_STEP_SUMMARY:-}" ] && cat "$R/summary.md" >>"$GITHUB_STEP_SUMMARY"
! printf '%s\n' "${results[@]}" | grep -q '| FAIL |'
