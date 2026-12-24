package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Excerpt with the two exact guards from the pinned naiveproxy/src/base/features.cc.
const iosCronetFeaturesFixture = `// Source fixture for the pinned iOS Cronet build inconsistency.
#include "build/blink_buildflags.h"

#if BUILDFLAG(IS_APPLE)
#include "base/message_loop/message_pump_apple.h"

#if !BUILDFLAG(IS_IOS) || !BUILDFLAG(USE_BLINK)
#include "base/message_loop/message_pump_kqueue.h"
#endif

#endif

namespace base::features {

void Init() {
#if BUILDFLAG(IS_APPLE)
  MessagePumpCFRunLoopBase::InitializeFeatures();

// Kqueue is not used for ios blink.
#if !BUILDFLAG(IS_IOS) || !BUILDFLAG(USE_BLINK)
  MessagePumpKqueue::InitializeFeatures();
#endif

#endif
}

}  // namespace base::features
`

func TestIOSCronetMessagePumpSourcePatchIsExactAndIdempotent(t *testing.T) {
	sourceRoot := t.TempDir()
	path := filepath.Join(sourceRoot, "base", "features.cc")
	writeTestFile(t, path, iosCronetFeaturesFixture)

	changed, err := applyIOSCronetMessagePumpSourcePatch(sourceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("first application did not report a source correction")
	}
	expected := strings.ReplaceAll(iosCronetFeaturesFixture, iosCronetKqueueOldGuard, iosCronetKqueueNewGuard)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); got != expected {
		t.Fatalf("source correction changed more or less than the two guard lines:\n%s", got)
	}
	if got := strings.Count(string(raw), iosCronetKqueueOldGuard); got != 0 {
		t.Fatalf("old MessagePumpKqueue guards remaining = %d, want 0", got)
	}
	if got := strings.Count(string(raw), iosCronetKqueueNewGuard); got != 2 {
		t.Fatalf("corrected MessagePumpKqueue guards = %d, want 2", got)
	}
	if !strings.Contains(string(raw), `#include "base/message_loop/message_pump_kqueue.h"`) ||
		!strings.Contains(string(raw), "  MessagePumpKqueue::InitializeFeatures();") {
		t.Fatalf("correction dropped the guarded Kqueue declarations instead of only narrowing their guard:\n%s", raw)
	}

	changed, err = applyIOSCronetMessagePumpSourcePatch(sourceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("second application changed an already-corrected source file")
	}
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(again) != expected {
		t.Fatal("idempotent second application modified the corrected source")
	}

	t.Run("already corrected source", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "base", "features.cc")
		writeTestFile(t, path, expected)
		changed, err := applyIOSCronetMessagePumpSourcePatch(root)
		if err != nil || changed {
			t.Fatalf("already corrected source: changed=%v err=%v", changed, err)
		}
	})
}

func TestIOSCronetMessagePumpSourcePatchRefusesUnknownSourcesWithoutEditing(t *testing.T) {
	exactCall := "  MessagePumpKqueue::InitializeFeatures();\n"
	cases := map[string]struct {
		content string
		want    []string
	}{
		"extra guard occurrence": {
			content: iosCronetFeaturesFixture + "\n#if !BUILDFLAG(IS_IOS) || !BUILDFLAG(USE_BLINK)\n#endif\n",
			want:    []string{"old guards=3", "refusing an unverified source patch"},
		},
		"partially corrected guards": {
			content: strings.Replace(iosCronetFeaturesFixture, iosCronetKqueueOldGuard, iosCronetKqueueNewGuard, 1),
			want:    []string{"old guards=1", "corrected guards=1", "refusing an unverified source patch"},
		},
		"missing old call context": {
			content: strings.Replace(iosCronetFeaturesFixture, exactCall, "", 1),
			want:    []string{"exact known iOS Cronet MessagePumpKqueue guard blocks", "refusing an unverified source patch"},
		},
		"missing old include context": {
			content: strings.Replace(iosCronetFeaturesFixture, "#include \"base/message_loop/message_pump_kqueue.h\"\n", "", 1),
			want:    []string{"exact known iOS Cronet MessagePumpKqueue guard blocks", "refusing an unverified source patch"},
		},
		"only new guards without exact blocks": {
			content: strings.ReplaceAll(iosCronetFeaturesFixture, iosCronetKqueueOldGuard, iosCronetKqueueNewGuard) + "\n#if !BUILDFLAG(IS_IOS)\n#endif\n",
			want:    []string{"corrected guards=3", "refusing an unverified source patch"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sourceRoot := t.TempDir()
			path := filepath.Join(sourceRoot, "base", "features.cc")
			writeTestFile(t, path, tc.content)
			changed, err := applyIOSCronetMessagePumpSourcePatch(sourceRoot)
			if err == nil || changed {
				t.Fatalf("unexpected source was accepted: changed=%v err=%v", changed, err)
			}
			for _, substring := range tc.want {
				if !strings.Contains(err.Error(), substring) {
					t.Errorf("error %q does not contain %q", err, substring)
				}
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(raw) != tc.content {
				t.Fatal("refused source was modified")
			}
		})
	}

	t.Run("missing features.cc", func(t *testing.T) {
		changed, err := applyIOSCronetMessagePumpSourcePatch(t.TempDir())
		if err == nil || changed || !strings.Contains(err.Error(), "inspect base/features.cc") {
			t.Fatalf("missing source: changed=%v err=%v", changed, err)
		}
	})
}

func TestNativeBuildPreparationAppliesIOSCronetCorrectionOnlyForIOSTargets(t *testing.T) {
	sourceRoot := t.TempDir()
	path := filepath.Join(sourceRoot, "base", "features.cc")
	writeTestFile(t, path, iosCronetFeaturesFixture)
	originalSourceRoot := srcRoot
	srcRoot = sourceRoot
	t.Cleanup(func() { srcRoot = originalSourceRoot })

	for _, target := range []Target{
		{OS: "mac", CPU: "arm64", GOOS: "darwin", ARCH: "arm64"},
		{OS: "linux", CPU: "x64", GOOS: "linux", ARCH: "amd64"},
	} {
		if err := prepareNativeBuildSource(target); err != nil {
			t.Fatalf("non-iOS target %s: %v", formatTargetLog(target), err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != iosCronetFeaturesFixture {
			t.Fatalf("non-iOS target %s modified iOS source", formatTargetLog(target))
		}
	}

	iosTarget := Target{OS: "ios", CPU: "arm64", GOOS: "ios", ARCH: "arm64", Platform: "iphoneos", Environment: "device"}
	if err := prepareNativeBuildSource(iosTarget); err != nil {
		t.Fatalf("iOS target: %v", err)
	}
	expected := strings.ReplaceAll(iosCronetFeaturesFixture, iosCronetKqueueOldGuard, iosCronetKqueueNewGuard)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != expected {
		t.Fatal("iOS build preparation did not apply the exact MessagePumpKqueue guard correction before build")
	}
	if err := prepareNativeBuildSource(iosTarget); err != nil {
		t.Fatalf("second iOS target preparation: %v", err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != expected {
		t.Fatal("second iOS target preparation changed the corrected source")
	}
}
