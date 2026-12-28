#!/usr/bin/env bash
# Runs the logic tests as fast as one CI runner allows.
#
# internal/daemon and cmd/roborev/fix hold most of the tests and run them one at a
# time, so each gets one test binary and several processes that split its tests.
# The other packages run beside them through an ordinary go test.
#
# Usage: [TEST_TAGS=integration] ci-test-fast.sh REPORT_DIR
set -euo pipefail

# gotestsum starts this script again for each shard. It adds a -test.run flag and
# the package to rerun failed tests. The flag overrides the shard's, and the
# package is dropped: commands under test read os.Args and would take it, or a
# flag value without "=", as an argument.
if [[ ${1:-} == --shard ]]; then
  binary=$2 package=$3 index=$4 count=$5 test2json=$6
  shift 6
  tests=$("$binary" -test.list '^(Test|Example|Fuzz)' | grep -E '^(Test|Example|Fuzz)' |
    awk -v i="$index" -v n="$count" 'NR % n == i' | paste -sd '|' -)
  # Start the binary from this process, not from a pipeline's new subshell: a
  # test needs a parent process that is older than itself. The named pipe stands
  # in for >(...), which macOS's bash 3.2 cannot wait for.
  pipe_dir=$(mktemp -d)
  trap 'rm -rf "$pipe_dir"' EXIT
  mkfifo "$pipe_dir/events"
  "$test2json" -t -p "$package" < "$pipe_dir/events" &
  converter=$!
  exec 3> "$pipe_dir/events"
  status=0
  "$binary" -test.v=test2json -test.timeout=10m -test.shuffle=on \
    "-test.run=^($tests)\$" ${1:+"$1"} >&3 2>&1 3>&- || status=$?
  # A binary can print PASS and still exit 1, so report a failed exit as FAIL.
  # test2json reads a result line only when it starts with a ^V byte.
  if ((status != 0)); then printf '\n\026FAIL\n' >&3; fi
  exec 3>&-
  wait "$converter"
  exit "$status"
fi

# Garbage collection took a quarter of the CPU time of these short processes.
export GOGC=${GOGC:-400}

report_dir=$(mkdir -p "$1" && cd "$1" && pwd)
root=$(pwd)
self=$root/scripts/ci-test-fast.sh
module=$(go list -m)
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT

# Build everything first, so the parallel runs do not compile the same code.
tags=${TEST_TAGS:-}
go test -c -tags "$tags" -o "$bin/" ./internal/daemon ./cmd/roborev/fix
others=$(go list -tags "$tags" ./... | grep -vxF -e "$module/internal/daemon" -e "$module/cmd/roborev/fix")
# "go tool -n" prints a path that no longer exists when GOCACHEPROG is set.
go build -o "$bin/" gotest.tools/gotestsum cmd/test2json

report() {
  local name=$1
  shift
  "$bin/gotestsum" --format pkgname-and-test-fails --format-icons text \
    --jsonfile "$report_dir/$name.json" \
    --rerun-fails=2 --rerun-fails-report "$report_dir/$name-reruns.txt" \
    "$@" > "$report_dir/$name.log" 2>&1
}

shard() {
  local package=$1 name=$2 index=$3 count=$4
  cd "$root/$package"
  report "$name-$index" --raw-command --packages "$module/$package" -- \
    "$self" --shard "$bin/$name.test" "$module/$package" "$index" "$count" "$bin/test2json"
}

pids=()
names=()
start() {
  names+=("$1")
  shift
  "$@" &
  pids+=($!)
}
start others report others --packages "$others" -- -timeout 10m -shuffle=on -tags "$tags"
for i in 0 1 2 3; do start "daemon-$i" shard internal/daemon daemon "$i" 4; done
for i in 0 1; do start "fix-$i" shard cmd/roborev/fix fix "$i" 2; done

status=0
for i in "${!pids[@]}"; do
  if wait "${pids[$i]}"; then
    tail -n 1 "$report_dir/${names[$i]}.log"
  else
    status=1
    cat "$report_dir/${names[$i]}.log"
  fi
done
exit "$status"
