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
# A failed or interrupted rerun must not leave an older success receipt behind.
rm -f "${report_dir}/link-${target}.json"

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
EOF

if [ "${mode}" = "ios-c-archive" ]; then
  cat > "${work}/main.go" <<'EOF'
package main

/*
#include <stdlib.h>
*/
import "C"

import (
	cronet "github.com/sagernet/cronet-go"
	_ "github.com/sagernet/cronet-go/lib/ios_arm64"
)

//export e07CronetLinkProbe
func e07CronetLinkProbe() {
	engine := cronet.NewEngine()
	engine.Destroy()
}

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
# Go module paths are written by go itself so local replacement directories
# containing spaces are quoted correctly instead of producing invalid go.mod.
go mod edit "-replace=github.com/sagernet/cronet-go=${candidate}"
go mod edit "-replace=github.com/sagernet/cronet-go/lib/${target}=${candidate}/lib/${target}"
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
    if [ "${goos}" != "ios" ] || [ "${goarch}" != "arm64" ]; then
      echo "FAIL: ios-c-archive mode is defined only for ios/arm64, got ${goos}/${goarch}" >&2
      exit 2
    fi
    # Resolve the real device SDK/toolchain before compiling any cgo object.
    # CC and every cgo flag below then describe the same iphoneos arm64 device
    # target and iOS 15.0 deployment version; GOOS/GOARCH alone are not enough
    # to stop the default macOS toolchain from producing macOS objects.
    sdk_path="$(xcrun --sdk iphoneos --show-sdk-path)"
    test -d "${sdk_path}" || {
      echo "FAIL: xcrun returned no iphoneos SDK path (${sdk_path})" >&2
      exit 1
    }
    ios_clang="$(xcrun --sdk iphoneos -f clang)"
    test -x "${ios_clang}" || {
      echo "FAIL: xcrun returned no executable iphoneos clang (${ios_clang})" >&2
      exit 1
    }
    ios_target="arm64-apple-ios15.0"
    ios_min="-miphoneos-version-min=15.0"
    ios_cgo_flags="-target ${ios_target} ${ios_min} -isysroot \"${sdk_path}\""
    export SDKROOT="${sdk_path}"
    case "${ios_clang}" in
      *"'"*) echo "FAIL: iphoneos clang path contains an unsupported single quote: ${ios_clang}" >&2; exit 1 ;;
    esac
    # Go parses CC again as a quoted argument list. Single-quote the complete
    # executable path so an Xcode directory containing spaces (for example
    # "Xcode 27.app") remains one argv element rather than being truncated.
    export CC="'${ios_clang}'"
    export CGO_CFLAGS="${ios_cgo_flags}"
    export CGO_CPPFLAGS="${ios_cgo_flags}"
    export CGO_CXXFLAGS="${ios_cgo_flags}"
    export CGO_LDFLAGS="${ios_cgo_flags}"
    echo "iOS cgo toolchain: CC=${CC}; CGO_CFLAGS=${CGO_CFLAGS}; CGO_LDFLAGS=${CGO_LDFLAGS}"
    CGO_ENABLED=1 go build -mod=mod -buildmode=c-archive -o "${work}/smoke.a" .
    cat > "${work}/consumer.c" <<'EOF'
#include "smoke.h"

int main(void) {
	e07CronetLinkProbe();
	return 0;
}
EOF
    native_archive="$(cd "${candidate}" && pwd -P)/lib/${target}/libcronet.a"
    test -f "${native_archive}" || {
      echo "FAIL: candidate native archive ${native_archive} is missing" >&2
      exit 1
    }
    # The c-archive can be produced even when native archives still contain
    # unresolved references. Collect the exact cgo linker flags for this
    # module graph and actually link the minimal C consumer under the real
    # iphoneos SDK. Only a successful final executable link reaches the report
    # writing below.
    GOOS="${goos}" GOARCH="${goarch}" CGO_ENABLED=1 go list -mod=mod -deps -json . > "${work}/packages.json"
    python3 - "${work}/packages.json" "${work}/cgo-ldflags.nul" <<'PY'
import json
import sys

raw = open(sys.argv[1], encoding="utf-8").read()
decoder = json.JSONDecoder()
offset = 0
flags = []
while offset < len(raw):
    while offset < len(raw) and raw[offset].isspace():
        offset += 1
    if offset >= len(raw):
        break
    package, offset = decoder.raw_decode(raw, offset)
    for entry in package.get("CgoLDFLAGS") or []:
        # go list already exposes CgoLDFLAGS as an argv array. Each element is
        # one argument; splitting it again corrupts paths containing spaces.
        if not isinstance(entry, str):
            raise SystemExit("non-string CgoLDFLAGS entry: %r" % (entry,))
        flags.append(entry)
for flag in flags:
    if "\x00" in flag or "${" in flag:
        raise SystemExit("invalid/unexpanded cgo linker flag: %r" % flag)
with open(sys.argv[2], "wb") as handle:
    for flag in flags:
        handle.write(flag.encode("utf-8") + b"\x00")
print("collected %d cgo linker flags for final iphoneos consumer link" % len(flags))
PY
    cgo_ldflags=()
    while IFS= read -r -d '' flag; do
      cgo_ldflags+=("${flag}")
    done < "${work}/cgo-ldflags.nul"
    if [ "${#cgo_ldflags[@]}" -eq 0 ]; then
      echo "FAIL: no cgo linker flags were found for the final ios consumer link" >&2
      exit 1
    fi
    # Undefined native references must fail the final executable link. The
    # consumer and the archive use the same iphoneos clang/target/SDK as the
    # cgo compilation above, and call the exported wrapper that calls Cronet.
    "${ios_clang}" \
      -target "${ios_target}" "${ios_min}" \
      -isysroot "${sdk_path}" -I "${work}" \
      -o "${work}/smoke-consumer" \
      "${work}/consumer.c" "${work}/smoke.a" "${native_archive}" \
      "${cgo_ldflags[@]}" -lobjc -lc++ -Wl,-undefined,error
    test -s "${work}/smoke-consumer" || {
      echo "FAIL: final iphoneos consumer executable was not produced" >&2
      exit 1
    }
    echo "PASS: final iphoneos consumer linked (e07CronetLinkProbe -> Cronet native symbol)"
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
