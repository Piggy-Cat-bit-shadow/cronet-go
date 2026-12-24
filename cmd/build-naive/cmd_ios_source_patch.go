package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The pinned Chromium source cannot produce a self-contained iOS Cronet
// archive as checked in. We always pass is_cronet_build=true. For iOS that
// makes base/BUILD.gn compile message_pump_io_ios.cc and omit
// message_pump_kqueue.cc, but base/features.cc still calls
// MessagePumpKqueue::InitializeFeatures(): on iOS Cronet IS_IOS=true and
// USE_BLINK=false, so its "!IS_IOS || !USE_BLINK" guard is true. The resulting
// archive has an unresolved native symbol and cannot be consumed by any link
// flags without weakening the undefined-symbol check.
//
// Correct only the two feature guard lines at native build time. IS_IOS
// correctly excludes the Kqueue implementation from both the header and the
// initialization call for iOS Cronet/tvOS, while non-iOS builds keep the same
// behavior. Failure to find the exact known blocks is fatal: never guess at a
// patch for a changed source revision and never resolve the symbol in the Go
// link helper. This Go file is part of the authoritative native source
// identity, so changing the correction changes the source digest and the build
// cache key.
const (
	iosCronetKqueueOldGuard = "#if !BUILDFLAG(IS_IOS) || !BUILDFLAG(USE_BLINK)\n"
	iosCronetKqueueNewGuard = "#if !BUILDFLAG(IS_IOS)\n"

	iosCronetKqueueOldInclude = iosCronetKqueueOldGuard + `#include "base/message_loop/message_pump_kqueue.h"` + "\n#endif\n"
	iosCronetKqueueNewInclude = iosCronetKqueueNewGuard + `#include "base/message_loop/message_pump_kqueue.h"` + "\n#endif\n"

	iosCronetKqueueOldCall = iosCronetKqueueOldGuard + "  MessagePumpKqueue::InitializeFeatures();\n#endif\n"
	iosCronetKqueueNewCall = iosCronetKqueueNewGuard + "  MessagePumpKqueue::InitializeFeatures();\n#endif\n"
)

// applyIOSCronetMessagePumpSourcePatch makes the exact pinned source
// correction idempotently. The returned boolean reports whether this call
// changed base/features.cc (false means the known correction was already
// present). Any other source shape is refused before GN or ninja runs.
func applyIOSCronetMessagePumpSourcePatch(sourceRoot string) (bool, error) {
	path := filepath.Join(sourceRoot, "base", "features.cc")
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("inspect base/features.cc: %w", err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("base/features.cc is not an ordinary regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("read base/features.cc: %w", err)
	}
	source := string(raw)

	oldCount := strings.Count(source, iosCronetKqueueOldGuard)
	newCount := strings.Count(source, iosCronetKqueueNewGuard)
	if oldCount == 2 && strings.Count(source, iosCronetKqueueOldInclude) == 1 && strings.Count(source, iosCronetKqueueOldCall) == 1 && newCount == 0 {
		patched := strings.Replace(source, iosCronetKqueueOldInclude, iosCronetKqueueNewInclude, 1)
		patched = strings.Replace(patched, iosCronetKqueueOldCall, iosCronetKqueueNewCall, 1)
		if strings.Count(patched, iosCronetKqueueNewGuard) != 2 || strings.Count(patched, iosCronetKqueueOldGuard) != 0 ||
			strings.Count(patched, iosCronetKqueueNewInclude) != 1 || strings.Count(patched, iosCronetKqueueNewCall) != 1 {
			return false, fmt.Errorf("base/features.cc kqueue guard correction did not produce the exact expected source blocks")
		}
		if err := os.WriteFile(path, []byte(patched), info.Mode().Perm()); err != nil {
			return false, fmt.Errorf("write corrected base/features.cc: %w", err)
		}
		return true, nil
	}
	if oldCount == 0 && newCount == 2 && strings.Count(source, iosCronetKqueueNewInclude) == 1 && strings.Count(source, iosCronetKqueueNewCall) == 1 {
		return false, nil
	}
	return false, fmt.Errorf("base/features.cc does not contain the exact known iOS Cronet MessagePumpKqueue guard blocks (old guards=%d, corrected guards=%d); refusing an unverified source patch", oldCount, newCount)
}
