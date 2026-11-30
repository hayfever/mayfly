#!/usr/bin/env bash
# Checks for the k3d image matcher and the import retry wrapper. No k3d,
# docker, network, or cluster: the retry cases replace k3d, docker, and sleep
# with stubs on PATH.
#
#   ./hack/test-k3d-images.sh
#
# Each crictl fixture stands for one node's `crictl images -o json` output.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# shellcheck source=hack/lib/k3d-images.sh
. "$ROOT/hack/lib/k3d-images.sh"

checks=0
failures=0

pass() {
  checks=$((checks + 1))
  printf 'ok   %s\n' "$1"
}

fail() {
  checks=$((checks + 1))
  failures=$((failures + 1))
  printf 'FAIL %s: %s\n' "$1" "$2"
}

expect_present() {
  local name=$1 json=$2 expected=$3 status=0
  k3d_image_present "$expected" "$json" || status=$?
  if ((status == 0)); then
    pass "$name"
  else
    fail "$name" "expected $expected present, exit $status"
  fi
}

expect_absent() {
  local name=$1 json=$2 expected=$3 status=0
  k3d_image_present "$expected" "$json" || status=$?
  if ((status == 1)); then
    pass "$name"
  else
    fail "$name" "expected $expected absent, exit $status"
  fi
}

expect_error() {
  local name=$1 json=$2 expected=$3 status=0
  # The matcher reports the parse error on stderr; this case expects it.
  k3d_image_present "$expected" "$json" 2>/dev/null || status=$?
  if ((status == 2)); then
    pass "$name"
  else
    fail "$name" "expected unreadable JSON, exit $status"
  fi
}

# One node with the short name that a local docker build produces.
node_short='{"images":[{"id":"sha256:1111","repoTags":["mayflyd:e2e"],"repoDigests":[]}]}'
# One node with containerd's docker.io/library normalization.
node_library='{"images":[{"id":"sha256:2222","repoTags":["docker.io/library/mayflyd:e2e"],"repoDigests":["docker.io/library/mayflyd@sha256:aaaa"]}]}'
# Same node shape, but the other tag.
node_dev='{"images":[{"id":"sha256:3333","repoTags":["docker.io/library/mayflyd:dev"]}]}'
node_empty='{"images":[]}'
node_null='{"images":null}'
node_digest_only='{"images":[{"id":"sha256:4444","repoTags":[],"repoDigests":["docker.io/library/mayflyd@sha256:bbbb"]}]}'
node_ghcr='{"images":[{"id":"sha256:5555","repoTags":["ghcr.io/hayfever/mayflyd:e2e"]}]}'
node_other_namespace='{"images":[{"id":"sha256:6666","repoTags":["docker.io/other/mayflyd:e2e"]}]}'
node_local_registry='{"images":[{"id":"sha256:7777","repoTags":["localhost:5000/mayflyd:e2e"]}]}'
node_two_images='{"images":[{"repoTags":["docker.io/library/mayflyd:dev"]},{"repoTags":["docker.io/library/mayflyd:e2e"]}]}'
node_broken='{"images": ['

expect_present "short name is present" "$node_short" "mayflyd:e2e"
expect_present "docker.io/library name matches a short request" \
  "$node_library" "mayflyd:e2e"
expect_present "a fully qualified request matches a short name" \
  "$node_short" "docker.io/library/mayflyd:e2e"
expect_present "a namespaced registry name is present" \
  "$node_ghcr" "ghcr.io/hayfever/mayflyd:e2e"
expect_present "a registry with a port is present" \
  "$node_local_registry" "localhost:5000/mayflyd:e2e"
expect_present "the requested image is the second entry" \
  "$node_two_images" "mayflyd:e2e"

expect_absent "another tag is not a match" "$node_dev" "mayflyd:e2e"
expect_absent "an empty image list has no match" "$node_empty" "mayflyd:e2e"
expect_absent "a null image list has no match" "$node_null" "mayflyd:e2e"
expect_absent "a digest-only entry is not a tag match" \
  "$node_digest_only" "mayflyd:e2e"
expect_absent "another namespace is not a match" \
  "$node_other_namespace" "mayflyd:e2e"

# Two nodes: the matcher is per node, so the same request must be present on
# one node and absent on the other.
expect_present "node a has the image" "$node_library" "mayflyd:e2e"
expect_absent "node b is missing the image" "$node_dev" "mayflyd:e2e"

expect_error "invalid JSON is an error, not a missing image" \
  "$node_broken" "mayflyd:e2e"

# --- import retry wrapper -------------------------------------------------
#
# k3d, docker, and sleep are replaced on PATH, so the retry loop runs with no
# cluster. The stubs count import calls, so a case can assert the exact number
# of attempts and that a restarting node is retried instead of failing.

stub_dirs=()
cleanup_stubs() {
  local dir
  for dir in "${stub_dirs[@]}"; do
    rm -rf "$dir"
  done
}
trap cleanup_stubs EXIT

write_stubs() {
  local dir=$1
  cat >"$dir/k3d" <<'STUB'
#!/usr/bin/env bash
set -u
count() {
  local file=$1 n=0
  [[ -f "$file" ]] && n=$(<"$file")
  n=$((n + 1))
  printf '%s' "$n" >"$file"
  printf '%s' "$n"
}
if [[ "${1-}" == "image" && "${2-}" == "import" ]]; then
  n=$(count "$STUB_DIR/import.calls")
  printf 'import %d: %s\n' "$n" "$*" >>"$STUB_DIR/import.log"
  if ((n <= ${STUB_IMPORT_FAILS:-0})); then
    echo "failed to import image(s): use of closed network connection" >&2
    exit 1
  fi
  exit 0
fi
echo "unexpected k3d call: $*" >&2
exit 2
STUB
  cat >"$dir/docker" <<'STUB'
#!/usr/bin/env bash
set -u
count() {
  local file=$1 n=0
  [[ -f "$file" ]] && n=$(<"$file")
  n=$((n + 1))
  printf '%s' "$n" >"$file"
  printf '%s' "$n"
}
case "${1-}" in
  ps)
    printf '%s\n' "${STUB_NODE:-mayfly-e2e-server-0}"
    ;;
  exec)
    n=$(count "$STUB_DIR/exec.calls")
    if ((n <= ${STUB_EXEC_FAILS:-0})); then
      echo "Error response from daemon: Container ${STUB_NODE:-mayfly-e2e-server-0} is restarting, wait until the container is running" >&2
      exit 1
    fi
    if ((n <= ${STUB_EXEC_MISSING:-0})); then
      printf '%s\n' '{"images":[{"repoTags":["docker.io/library/mayflyd:dev"]}]}'
    else
      printf '%s\n' '{"images":[{"repoTags":["docker.io/library/mayflyd:e2e"]}]}'
    fi
    ;;
  *)
    echo "unexpected docker call: $*" >&2
    exit 2
    ;;
esac
STUB
  cat >"$dir/sleep" <<'STUB'
#!/usr/bin/env bash
printf 'sleep %s\n' "$*" >>"$STUB_DIR/sleep.log"
exit 0
STUB
  chmod +x "$dir/k3d" "$dir/docker" "$dir/sleep"
}

# run_import runs k3d_import_images under the stubs. The caller sets the
# STUB_* variables; they are exported so the stub processes see them.
run_import() {
  local dir=$1
  shift
  local status=0
  (
    export PATH="$dir:$PATH" STUB_DIR="$dir"
    export STUB_IMPORT_FAILS="${STUB_IMPORT_FAILS:-0}"
    export STUB_EXEC_FAILS="${STUB_EXEC_FAILS:-0}"
    export STUB_EXEC_MISSING="${STUB_EXEC_MISSING:-0}"
    export STUB_NODE="${STUB_NODE:-mayfly-e2e-server-0}"
    k3d_import_images "$@"
  ) 2>&1 || status=$?
  return "$status"
}

# expect_retry checks the exit status, the exact number of import calls, and
# an optional message.
expect_retry() {
  local name=$1 status=$2 want_status=$3 dir=$4 want_imports=$5 out=$6
  local want_text=${7-} imports=0 ok=1
  [[ -f "$dir/import.calls" ]] && imports=$(<"$dir/import.calls")
  ((status == want_status)) || ok=0
  ((imports == want_imports)) || ok=0
  if [[ -n "$want_text" && "$out" != *"$want_text"* ]]; then
    ok=0
  fi
  if ((ok)); then
    pass "$name"
  else
    fail "$name" "status $status (want $want_status), import calls $imports (want $want_imports), output:
$out"
  fi
}

new_stub_dir() {
  local dir
  dir=$(mktemp -d)
  stub_dirs+=("$dir")
  printf '%s' "$dir"
}

case_import_error_then_success() {
  local dir out status=0
  dir=$(new_stub_dir)
  write_stubs "$dir"
  local STUB_IMPORT_FAILS=1 STUB_EXEC_MISSING=1
  out=$(run_import "$dir" mayfly-e2e mayflyd:e2e) || status=$?
  expect_retry "a failed import stream is retried" \
    "$status" 0 "$dir" 2 "$out"
}

case_restarting_node_then_success() {
  local dir out status=0
  dir=$(new_stub_dir)
  write_stubs "$dir"
  local STUB_EXEC_FAILS=1
  out=$(run_import "$dir" mayfly-e2e mayflyd:e2e) || status=$?
  expect_retry "a restarting node is retried, not fatal" \
    "$status" 0 "$dir" 2 "$out"
}

case_missing_image_persists() {
  local dir out status=0
  dir=$(new_stub_dir)
  write_stubs "$dir"
  local STUB_EXEC_MISSING=99
  out=$(run_import "$dir" mayfly-e2e mayflyd:e2e) || status=$?
  expect_retry "a persistent missing image fails after three attempts" \
    "$status" 1 "$dir" 3 "$out" \
    "image mayflyd:e2e missing on node mayfly-e2e-server-0"
}

case_node_never_answers() {
  local dir out status=0
  dir=$(new_stub_dir)
  write_stubs "$dir"
  local STUB_EXEC_FAILS=3
  out=$(run_import "$dir" mayfly-e2e mayflyd:e2e) || status=$?
  expect_retry "a node that never answers fails after three attempts" \
    "$status" 1 "$dir" 3 "$out" "cannot list images on node mayfly-e2e-server-0"
}

case_no_images() {
  local dir out status=0
  dir=$(new_stub_dir)
  write_stubs "$dir"
  out=$(run_import "$dir" mayfly-e2e) || status=$?
  expect_retry "no images requested fails without importing" \
    "$status" 1 "$dir" 0 "$out" "no images requested"
}

case_missing_tool() {
  local dir out status=0
  dir=$(new_stub_dir)
  ln -s "$(command -v jq)" "$dir/jq"
  out=$(
    PATH="$dir"
    export PATH
    k3d_import_images mayfly-e2e mayflyd:e2e 2>&1
  ) || status=$?
  expect_retry "a missing k3d fails without looping" \
    "$status" 1 "$dir" 0 "$out" "k3d is required"
}

case_import_error_then_success
case_restarting_node_then_success
case_missing_image_persists
case_node_never_answers
case_no_images
case_missing_tool

printf '\n%d checks, %d failure(s)\n' "$checks" "$failures"
if ((failures > 0)); then
  exit 1
fi
