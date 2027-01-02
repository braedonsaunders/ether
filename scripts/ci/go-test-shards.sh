# shellcheck shell=bash
# Source after checks.sh. run_go_test_shard runs the go test invocations
# go-test-shards.txt lists for one shard of the Go job.

go_test_shards_table="$(dirname "${BASH_SOURCE[0]}")/go-test-shards.txt"

# run_go_test_shard OS SHARD runs each invocation of SHARD on OS through
# run_ci_check, with -race on linux unless the row opts out. It fails when the table has no such
# shard, or only a custom one the workflow runs itself.
run_go_test_shard() {
    local os=$1 shard=$2 line found=0
    local -a rows fields command packages
    # Read the whole table first: a test must not read the rest of it from
    # its standard input. No mapfile: macOS runners run bash 3.2.
    rows=()
    while IFS= read -r line || [[ -n $line ]]; do
        rows+=("$line")
    done < "$go_test_shards_table"
    for line in "${rows[@]}"; do
        read -ra fields <<< "$line"
        if (( ${#fields[@]} == 0 )) || [[ ${fields[0]} == \#* ]]; then
            continue
        fi
        if [[ ${fields[0]} != "$os" || ${fields[1]} != "$shard" || ${fields[5]:-} == custom ]]; then
            continue
        fi
        if (( ${#fields[@]} != 5 )) && ! { (( ${#fields[@]} == 6 )) && [[ $os == linux && ${fields[5]} == no-race ]]; }; then
            printf '::error::%s: expected five fields and an optional Linux no-race flag: %s\n' "$go_test_shards_table" "$line" >&2
            return 1
        fi
        found=1
        command=(go test)
        if [[ $os == linux && ${fields[5]:-} != no-race ]]; then
            command+=(-race)
        fi
        command+=(-timeout "${GO_TEST_LIMIT:?the one limit against hanging, set in ci.yml}")
        if [[ ${fields[3]} != - ]]; then
            command+=(-run "${fields[3]}")
        fi
        if [[ ${fields[4]} != - ]]; then
            command+=(-skip "${fields[4]}")
        fi
        IFS=, read -ra packages <<< "${fields[2]}"
        run_ci_check "${command[@]}" "${packages[@]}"
    done
    if (( ! found )); then
        printf '::error::%s has no %s shard %s\n' "$go_test_shards_table" "$os" "$shard" >&2
        return 1
    fi
}

# go_test_rest_packages SHARD prints the packages of one of the rest shards that run
# without the race detector: on Windows and in the small run of a fork's pull request.
# Together they are every package the table's windows shards don't run.
go_test_rest_packages() {
    local pattern exclude='^$' packages
    case "$1" in
        rest)           pattern='.'; exclude='/ether/internal/([f-z]|catalog($|/))' ;;
        rest-catalog)   pattern='/ether/internal/catalog($|/)' ;;
        rest-frontends) pattern='/ether/internal/[f-o]'; exclude='/ether/internal/livetv($|/)' ;;
        rest-livetv)    pattern='/ether/internal/livetv($|/)' ;;
        rest-p-r)       pattern='/ether/internal/[p-r]' ;;
        rest-s-z)       pattern='/ether/internal/[s-z]' ;;
        *)
            printf '::error::unknown rest shard: %s\n' "$1" >&2
            return 1
            ;;
    esac
    packages=$(go list ./...) || return 1
    grep -vE '/ether/internal/(app|transcode|playback)($|/)' <<< "$packages" | grep -E "$pattern" | grep -vE "$exclude"
}

# go_test_postgres_packages PART prints the packages of one part of the nightly
# PostgreSQL run: together every package with a test database that the PostgreSQL job
# of ci.yml leaves out. "rest" takes what no other part names. Keep's packages have
# several parts each, see go_test_postgres_run.
go_test_postgres_packages() {
    local named='^\./internal/((personalize|resolver|plugins|frontends)(/|$)|keep(/match|/runner)?$)' packages
    packages=$(go run ./scripts/ci/changedtests postgres-rest) || return 1
    case "$1" in
        personalize|resolver|plugins|frontends) grep -E "^\./internal/$1(/|\$)" <<< "$packages" ;;
        keep-match-*) grep -xF ./internal/keep/match <<< "$packages" ;;
        keep-runner) grep -xF ./internal/keep/runner <<< "$packages" ;;
        keep-*) grep -xF ./internal/keep <<< "$packages" ;;
        rest) grep -vE "$named" <<< "$packages" ;;
        *)
            printf '::error::unknown part of the PostgreSQL run: %s\n' "$1" >&2
            return 1
            ;;
    esac
}

# go_test_postgres_run PART prints the -run pattern of a part that is not whole
# packages. The last part of a package takes every name that the ones before leave.
# On PostgreSQL internal/keep took 75 minutes and keep/match more than 90 on a busy
# machine of ours: every test makes a database of its own.
go_test_postgres_run() {
    case "$1" in
        keep-a-l)       echo '^(Test[A-L]|Fuzz|Example)' ;;
        keep-m-r)       echo '^Test[M-R]' ;;
        keep-s-z)       echo '^Test[^A-R]' ;;
        keep-match-a-h) echo '^(Test[A-H]|Fuzz|Example)' ;;
        keep-match-i-n) echo '^Test[I-N]' ;;
        keep-match-o-r) echo '^Test[O-R]' ;;
        keep-match-s-z) echo '^Test[^A-R]' ;;
    esac
}
