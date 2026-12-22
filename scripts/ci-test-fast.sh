#!/usr/bin/env bash
# Runs the logic tests as fast as one CI runner allows.
#
# internal/daemon and cmd/roborev hold most of the tests and run them one at a
# time, so each gets one test binary and several processes that split its tests.
# The other packages run beside them through an ordinary go test.
#
# Usage: ci-test-fast.sh REPORT_DIR
set -euo pipefail

# Garbage collection took a quarter of the CPU time of these short processes.
export GOGC=${GOGC:-400}

report_dir=$(mkdir -p "$1" && cd "$1" && pwd)
root=$(pwd)
module=$(go list -m)
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT

# Build everything first, so the parallel runs do not compile the same code.
go test -c -o "$bin/" ./internal/daemon ./cmd/roborev
others=$(go list ./... | grep -vxF -e "$module/internal/daemon" -e "$module/cmd/roborev")
gotestsum=$(go tool -n gotestsum)
test2json=$(go tool -n test2json)

report() {
  local name=$1
  shift
  "$gotestsum" --format pkgname-and-test-fails --format-icons text \
    --jsonfile "$report_dir/$name.json" \
    --rerun-fails=2 --rerun-fails-report "$report_dir/$name-reruns.txt" \
    "$@" > "$report_dir/$name.log" 2>&1
}

# A rerun appends its own -test.run, which overrides the shard's.
shard() {
  local package=$1 name=$2 index=$3 count=$4 tests
  cd "$root/$package"
  tests=$("$bin/$name.test" -test.list '^(Test|Example|Fuzz)' | grep -E '^(Test|Example|Fuzz)' |
    awk -v i="$index" -v n="$count" 'NR % n == i' | paste -sd '|')
  report "$name-$index" --raw-command --packages "$module/$package" -- \
    "$test2json" -t -p "$module/$package" "$bin/$name.test" \
    -test.v=test2json -test.timeout=10m -test.shuffle=on -test.run "^($tests)\$"
}

pids=()
names=()
start() {
  names+=("$1")
  shift
  "$@" &
  pids+=($!)
}
start others report others --packages "$others" -- -timeout 10m -shuffle=on
for i in 0 1 2 3; do start "daemon-$i" shard internal/daemon daemon "$i" 4; done
for i in 0 1; do start "roborev-$i" shard cmd/roborev roborev "$i" 2; done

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
