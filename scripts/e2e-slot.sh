# shellcheck shell=bash
# e2e-slot.sh — read the e2e identity's values from tools/e2e-slot, the
# harness's one source for them (internal/identity and friends). Sourced
# by e2e/scripts/sweep.sh and scripts/assert-e2e-*.sh.

# e2e_slot_load [--values-file FILE] REPO KEY... runs REPO's
# tools/e2e-slot and sets E2E_SLOT_<KEY> for every value it prints. With
# --values-file it reads FILE instead: the tool's output, produced
# elsewhere, for a host with no source tree or Go (the test-host clean script).
# Only a caller that passes it gets that; nothing in the environment can
# stand in for the tool. Returns 1, saying why, if the tool fails or FILE
# cannot be read, a line is not KEY=value, or a KEY asked for is empty.
e2e_slot_load() {
    local values_file="" repo out line key
    if [ "${1:-}" = --values-file ]; then
        values_file="$2"
        shift 2
    fi
    repo="$1"
    shift
    if [ -n "$values_file" ]; then
        if ! out=$(cat "$values_file"); then
            echo "e2e-slot: cannot read $values_file" >&2
            return 1
        fi
    elif ! out=$(cd "$repo" && go run ./tools/e2e-slot); then
        echo "e2e-slot: go run ./tools/e2e-slot failed in $repo" >&2
        return 1
    fi
    while IFS= read -r line; do
        key=${line%%=*}
        case "$key" in
            "$line" | '' | *[!A-Z_]*)
                echo "e2e-slot: tools/e2e-slot printed $line" >&2
                return 1
                ;;
        esac
        printf -v "E2E_SLOT_$key" '%s' "${line#*=}"
    done <<<"$out"
    for key in "$@"; do
        line="E2E_SLOT_$key"
        if [ -z "${!line:-}" ]; then
            echo "e2e-slot: tools/e2e-slot printed no $key" >&2
            return 1
        fi
    done
}
