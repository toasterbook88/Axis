#!/usr/bin/env bash
set -euo pipefail

# Keep the self-hosted skip pattern and required VM cases in the same list.
ownership_tests=(
  TestShellStopMLXGuardMatchesServerNotPythonOrConsole
  TestShellStopUsesFuserWhenAvailable
)
mount_test=TestNetworkWorkerNoexecDoesNotConsumePlan

if [[ "$#" == 1 && "$1" == --skip-pattern ]]; then
  pattern=$(IFS='|'; printf '%s' "${ownership_tests[*]}")
  printf '^(%s|%s)$\n' "$pattern" "$mount_test"
  exit 0
fi
if (($# != 0)); then
  printf 'usage: %s [--skip-pattern]\n' "$0" >&2
  exit 2
fi

repo_root=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo_root"
scratch=$(mktemp -d "${TMPDIR:-/tmp}/axis-hardware-vm.XXXXXX")
mkdir "$scratch/home"

cleanup() {
  rm -f -- "$scratch/lifecycle.test" "$scratch/execution.test"
  for name in "${ownership_tests[@]}" "$mount_test"; do
    rm -f -- "$scratch/$name.log"
  done
  rmdir -- "$scratch/home" "$scratch" || printf 'Test scratch retained at %s\n' "$scratch" >&2
}
trap cleanup EXIT

# Compile as the runner user. Only the mount-dependent test is elevated, in
# a private mount namespace on the disposable Linux VM.
go test -c -o "$scratch/lifecycle.test" ./cmd/axis
go test -c -o "$scratch/execution.test" ./internal/execution

run_required_test() {
  local name=$1
  shift
  local log="$scratch/$name.log"
  "$@" -test.run "^$name$" -test.v -test.count=1 -test.timeout=1m | tee "$log"
  if ! grep -Fq -- "--- PASS: $name (" "$log" || grep -Eq '^[[:space:]]*--- SKIP:' "$log"; then
    printf 'Required VM test did not pass every case: %s\n' "$name" >&2
    return 1
  fi
}

for name in "${ownership_tests[@]}"; do
  run_required_test "$name" env "HOME=$scratch/home" "TMPDIR=$scratch" AXIS_HOME= \
    "$scratch/lifecycle.test"
done
run_required_test "$mount_test" sudo -n unshare --mount --propagation private \
  env "HOME=$scratch/home" "TMPDIR=$scratch" AXIS_HOME= "$scratch/execution.test"
