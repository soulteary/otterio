#!/usr/bin/env bash

set -euo pipefail

# Resolve paths independently of the caller's working directory.
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export CGO_ENABLED=1

shard=full
case "${1:-}" in
    --shard=main|--shard=multipart)
        shard=${1#--shard=}
        shift ;;
    --shard=*)
        echo "Unknown race test shard: $1" >&2
        exit 1 ;;
esac

# Keep enumeration separate: a failed/partial go list must never turn into a
# successful test of only the packages printed before the error.
module_path=$(go list -m -f '{{.Path}}')
if [[ -z "$module_path" || "$module_path" == *$'\n'* ]]; then
    echo "Cannot determine a single main module for race tests" >&2
    exit 1
fi
package_list=$(go list -tags kqueue -race ./...)
packages=()
other_packages=()
cmd_package="$module_path/cmd"
has_cmd=false
while IFS= read -r package; do
    case "$package" in
        "") continue ;;
    esac
    packages+=("$package")
    if [[ "$package" == "$cmd_package" ]]; then
        has_cmd=true
    else
        other_packages+=("$package")
    fi
done <<< "$package_list"
if [[ ${#packages[@]} -eq 0 ]]; then
    echo "No packages selected for race tests" >&2
    exit 1
fi

# Reuse compilation, not previous successful test results. The timeout
# covers an entire package, including the object tests in cmd.
test_command=(go test -tags kqueue -race -timeout 90m -count=1 "$@")
if [[ "$shard" == "full" ]]; then
    printf 'Race testing %s packages\n' "${#packages[@]}" >&2
    exec "${test_command[@]}" "${packages[@]}"
fi

if [[ "$has_cmd" != "true" || ${#other_packages[@]} -eq 0 ]]; then
    echo "Expected cmd and other packages for race test sharding" >&2
    exit 1
fi

# Restrict the filter to cmd so same-named tests elsewhere remain in the suite.
multipart_test='^TestAPIGetObjectWithMPHandler$'
if [[ "$shard" == "multipart" ]]; then
    exec "${test_command[@]}" -run "$multipart_test" "$cmd_package"
fi

# Keep the results from both invocations even if cmd fails.
status=0
"${test_command[@]}" -skip "$multipart_test" "$cmd_package" || status=$?
"${test_command[@]}" "${other_packages[@]}" || status=$?
exit "$status"
