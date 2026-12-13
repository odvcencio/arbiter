#!/usr/bin/env bash
# Verifies that Python and Rust SDK versions match the release tag or version.
set -euo pipefail

cd "$(dirname "$0")/.."

raw_version="${1:-${GITHUB_REF_NAME:-}}"
if [[ -z "$raw_version" ]]; then
    raw_version="$(git describe --tags --abbrev=0 2>/dev/null || true)"
fi

if [[ -z "$raw_version" ]]; then
    echo "check-sdk-versions: no version argument, GITHUB_REF_NAME, or git tag found" >&2
    exit 1
fi

expected="${raw_version#v}"
if [[ -z "$expected" ]]; then
    echo "check-sdk-versions: empty expected version from '$raw_version'" >&2
    exit 1
fi

parse_toml_version() {
    local file="$1"
    local section="$2"
    awk -v sec="[$section]" '
        { gsub(/\r$/, "") }
        /^\[/ {
            line = $0
            gsub(/[[:space:]]+$/, "", line)
            in_sec = (line == sec)
            next
        }
        in_sec && $0 ~ /^[[:space:]]*version[[:space:]]*=/ {
            val = $0
            sub(/^[^=]*=[[:space:]]*"/, "", val)
            sub(/".*$/, "", val)
            print val
            exit
        }
    ' "$file"
}

py_file="sdks/python/pyproject.toml"
rs_file="sdks/rust/Cargo.toml"

py_version="$(parse_toml_version "$py_file" "project")"
rs_version="$(parse_toml_version "$rs_file" "package")"

failed=0
if [[ "$py_version" != "$expected" ]]; then
    echo "check-sdk-versions: $py_file has version '$py_version', expected '$expected'" >&2
    failed=1
fi
if [[ "$rs_version" != "$expected" ]]; then
    echo "check-sdk-versions: $rs_file has version '$rs_version', expected '$expected'" >&2
    failed=1
fi

if [[ "$failed" -ne 0 ]]; then
    exit 1
fi

echo "check-sdk-versions: ok ($expected)"
