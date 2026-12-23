#!/usr/bin/env bash
# E07 dry-run helper: compile/link a tiny consumer against the MATERIALIZED
# candidate root and its retained target library. This is Go-only linking; it
# never invokes get-clang, GN, ninja, or a Chromium build.
set -euo pipefail

target="${1:?target directory name, e.g. android_arm64}"
goos="${2:?GOOS}"
goarch="${3:?GOARCH}"
mode="${4:?test or ios-c-archive}"
cc="${5:-}"
candidate="${NATIVE_CANDIDATE_DIR:?NATIVE_CANDIDATE_DIR must name the validate-only candidate}"
report_dir="${NATIVE_LINK_REPORT_DIR:?NATIVE_LINK_REPORT_DIR must name the per-target receipt directory}"
identity_file="${NATIVE_CANDIDATE_IDENTITY_FILE:?NATIVE_CANDIDATE_IDENTITY_FILE must name the candidate identity}"

test -d "${candidate}/lib/${target}" || {
  echo "FAIL: candidate has no lib/${target}" >&2
  exit 1
}
test -f "${identity_file}" || {
  echo "FAIL: candidate identity receipt ${identity_file} is missing" >&2
  exit 1
}
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

cat > "${work}/go.mod" <<EOF
module e07-link-smoke

go 1.25.0

require (
	github.com/sagernet/cronet-go v0.0.0
	github.com/sagernet/cronet-go/lib/${target} v0.0.0
)

replace github.com/sagernet/cronet-go => ${candidate}
replace github.com/sagernet/cronet-go/lib/${target} => ${candidate}/lib/${target}
EOF

if [ "${mode}" = "ios-c-archive" ]; then
  cat > "${work}/main.go" <<'EOF'
package main

import (
	_ "github.com/sagernet/cronet-go"
	_ "github.com/sagernet/cronet-go/lib/ios_arm64"
)

func main() {}
EOF
else
  cat > "${work}/smoke_test.go" <<EOF
package smoke

import (
	_ "github.com/sagernet/cronet-go"
	_ "github.com/sagernet/cronet-go/lib/${target}"
)
EOF
fi

cd "${work}"
export GOTOOLCHAIN=local
export GOOS="${goos}"
export GOARCH="${goarch}"
if [ -n "${cc}" ]; then
  export CC="${cc}"
fi
case "${mode}" in
  test)
    if [ "${goos}" = "windows" ]; then
      CGO_ENABLED=0 go test -mod=mod -tags with_purego -c -o "${work}/smoke.test.exe" .
    else
      CGO_ENABLED=1 go test -mod=mod -c -o "${work}/smoke.test" .
    fi
    ;;
  ios-c-archive)
    CGO_ENABLED=1 go build -mod=mod -buildmode=c-archive -o "${work}/smoke.a" .
    ;;
  *)
    echo "FAIL: unknown link-check mode ${mode}" >&2
    exit 2
    ;;
esac
candidate_sha="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1], encoding="utf-8"))["candidate_sha256"])' "${identity_file}")"
case "${candidate_sha}" in
  *[!0-9a-f]*|'') echo "FAIL: invalid candidate identity ${candidate_sha}" >&2; exit 1 ;;
esac
[ "${#candidate_sha}" -eq 64 ] || {
  echo "FAIL: candidate identity is not sha256: ${candidate_sha}" >&2
  exit 1
}
mkdir -p "${report_dir}"
cat > "${report_dir}/link-${target}.json" <<EOF
{
  "schema_version": 1,
  "target": "${target}",
  "goos": "${goos}",
  "goarch": "${goarch}",
  "mode": "${mode}",
  "candidate_sha256": "${candidate_sha}",
  "status": "linked"
}
EOF
echo "PASS: compiled/linked ${target} (${goos}/${goarch}, ${mode}) against candidate source and retained archive"
