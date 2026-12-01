#!/bin/sh
# Invoked by make test-record with the CLI module path and Go command.
cli_dir=$1
shift
race=${RAWHTTP_TEST_RACE:-true}
mkdir -p test-results || exit 1
record_dir=$(mktemp -d "$(pwd)/test-results/run.XXXXXXXX") || exit 1
printf 'Test records: %s\n' "$record_dir"

# Append-only: even if the process is killed during a test, its start event
# and all JSONL and stderr written up to that point remain available.
event() {
    timestamp=$(date -u '+%Y-%m-%dT%H:%M:%SZ') || exit 1
    printf '%s\t%s\t%s\t%s\n' "$timestamp" "$1" "$2" "$3" >> "$record_dir/status.tsv" || exit 1
}

record_module() {
    module=$1
    module_dir=$2
    timeout=$3
    shift 3
    event "$module" start -
    (cd "$module_dir" && "$@" test -json "-race=$race" -count=1 "-timeout=$timeout" ./...) \
        > "$record_dir/$module.jsonl" 2> "$record_dir/$module.stderr"
    result=$?
    event "$module" exit "$result"
    return "$result"
}

printf 'utc\tstage\tevent\texit_code\n' > "$record_dir/status.tsv" || exit 1
event run start -
event environment start -
(
    printf 'RAWHTTP_TEST_RACE=%s\n' "$race" &&
    echo 'library: http2xconnect=1 (direct extended CONNECT tests)' &&
    printf 'RAWHTTP_TEST_PYTHON=%s\n' "${RAWHTTP_TEST_PYTHON:-disabled}" &&
    "$@" version && "$@" env GOOS GOARCH CGO_ENABLED &&
        if [ "${RAWHTTP_TEST_NODE:-}" = 1 ]; then
            echo 'RAWHTTP_TEST_NODE=1'
        else
            echo 'RAWHTTP_TEST_NODE=disabled'
        fi
) > "$record_dir/environment.txt" 2> "$record_dir/environment.stderr"
result=$?
event environment exit "$result"
if [ "$result" -ne 0 ]; then
    event run exit "$result"
    exit "$result"
fi

status=0
# Run the extended CONNECT fixtures directly so go test -json can observe
# each subtest, including one that hangs or fails before its parent returns.
(
    export GODEBUG="${GODEBUG:+$GODEBUG,}http2xconnect=1"
    export RAWHTTP_TEST_EXTENDED_CONNECT=1 RAWHTTP_TEST_SOCKS_XCONNECT=1 RAWHTTP_TEST_PROXY_XCONNECT=1
    record_module library . 4m "$@"
) || status=1
record_module cli "$cli_dir" 2m "$@" || status=1
event run exit "$status"
exit "$status"
