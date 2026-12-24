package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func requireNativeRefreshError(t *testing.T, err error, substrings ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected native refresh evidence to be rejected, got nil")
	}
	for _, substring := range substrings {
		if !strings.Contains(err.Error(), substring) {
			t.Errorf("error %q does not contain %q", err.Error(), substring)
		}
	}
}

func setupDeclaredNativeRefreshFixture(t *testing.T, changedTargets ...string) (directory, evidencePath string) {
	t.Helper()
	directory = setupPreviousRefRestoreFixture(t)
	head := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	evidencePath = writeNativeProducerEvidenceForFixture(t, directory, fixtureProducerRunID, head, fixtureProducerRunAttempt)
	writeNativeIdentityRecordsForFixture(t, directory, nil)
	for _, target := range changedTargets {
		nativePath, ok := controlledNativeFiles[target]
		if !ok {
			t.Fatalf("fixture requested an unknown native target %q", target)
		}
		writeTestFile(t, filepath.Join(directory, filepath.FromSlash(nativePath)), "fresh-declared-native-"+target)
	}
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	return directory, evidencePath
}

func rewriteNativeProducerEvidence(t *testing.T, path string, mutate func(*nativeProducerEvidence)) {
	t.Helper()
	evidence, err := loadNativeProducerEvidence(path)
	if err != nil {
		t.Fatal(err)
	}
	mutate(&evidence)
	raw, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(raw))
}

func fixtureTargetJobIndex(t *testing.T, evidence *nativeProducerEvidence, target string) int {
	t.Helper()
	prefix := expectedProducerJobNames[target]
	for index := range evidence.Jobs.Jobs {
		if strings.HasPrefix(evidence.Jobs.Jobs[index].Name, prefix) {
			return index
		}
	}
	t.Fatalf("producer evidence fixture has no job for %s", target)
	return -1
}

func TestParseNativeChangeTargetsCanonicalAndRejectsInvalid(t *testing.T) {
	valid := []struct {
		raw  string
		want []string
	}{
		{raw: "", want: nil},
		{raw: "ios_arm64", want: []string{"ios_arm64"}},
		{raw: "ios_arm64, darwin_arm64", want: []string{"darwin_arm64", "ios_arm64"}},
		{raw: "windows_amd64,ios_arm64,darwin_arm64,android_arm64,android_amd64", want: controlledPublishTargets},
	}
	for _, testCase := range valid {
		got, err := parseNativeChangeTargets(testCase.raw)
		if err != nil {
			t.Errorf("parseNativeChangeTargets(%q) failed: %v", testCase.raw, err)
			continue
		}
		if !reflect.DeepEqual(got, testCase.want) {
			t.Errorf("parseNativeChangeTargets(%q) = %#v, want %#v", testCase.raw, got, testCase.want)
		}
	}
	for _, testCase := range []struct {
		raw  string
		want string
	}{
		{raw: " ", want: "non-empty"},
		{raw: ",", want: "non-empty"},
		{raw: "darwin_arm64,", want: "non-empty"},
		{raw: ",darwin_arm64", want: "non-empty"},
		{raw: "darwin_arm64,,ios_arm64", want: "non-empty"},
		{raw: "darwin_arm64, ", want: "non-empty"},
		{raw: "android_amd64,android_amd64", want: "duplicate"},
		{raw: "ios_arm64, darwin_arm64, ios_arm64", want: "duplicate"},
		{raw: "linux_amd64", want: "unknown"},
		{raw: "darwin-arm64", want: "unknown"},
		{raw: "Darwin_arm64", want: "unknown"},
		{raw: "darwin_arm64/ios_arm64", want: "unknown"},
		{raw: "android_arm64,linux_amd64,windows_amd64", want: "unknown"},
	} {
		if _, err := parseNativeChangeTargets(testCase.raw); err == nil || !strings.Contains(err.Error(), testCase.want) {
			t.Errorf("parseNativeChangeTargets(%q) error = %v, want substring %q", testCase.raw, err, testCase.want)
		}
	}
	if _, err := canonicalNativeChangeTargets(nil); err == nil || !strings.Contains(err.Error(), "at least one") {
		t.Errorf("an explicit zero-target declaration must be rejected, got %v", err)
	}
}

func TestDeclaredNativeRefreshModesStaySeparateFromGoOnlyValidateAndSeed(t *testing.T) {
	declared := []string{"darwin_arm64", "ios_arm64"}
	for _, testCase := range []struct {
		name                                  string
		goOnly, validateOnly, seedRun, dryRun bool
		declared                              []string
		want                                  string
	}{
		{name: "legacy full refresh", want: ""},
		{name: "explicit actual publish", declared: declared, want: ""},
		{name: "explicit non-writing dry run", dryRun: true, declared: declared, want: ""},
		{name: "go-only cannot carry declaration", goOnly: true, declared: declared, want: "cannot be used with them"},
		{name: "validate-only cannot carry declaration", goOnly: true, validateOnly: true, declared: declared, want: "cannot be used with them"},
		{name: "validate-only still requires go-only", validateOnly: true, want: "only supported with go-only"},
		{name: "seed cannot carry declaration", seedRun: true, declared: declared, want: "cannot be combined"},
		{name: "seed still excludes go-only", seedRun: true, goOnly: true, want: "cannot reuse native artifacts"},
		{name: "dry-run requires declaration", dryRun: true, want: "requires a non-empty"},
		{name: "dry-run excludes go-only", goOnly: true, dryRun: true, declared: declared, want: "cannot be used with them"},
		{name: "dry-run excludes seed", seedRun: true, dryRun: true, declared: declared, want: "cannot be combined"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := validatePublishOptionCombinations(testCase.goOnly, testCase.validateOnly, testCase.seedRun, testCase.dryRun, testCase.declared)
			if testCase.want == "" {
				if err != nil {
					t.Fatalf("valid options rejected: %v", err)
				}
				return
			}
			requireNativeRefreshError(t, err, testCase.want)
		})
	}
}

func TestDeclaredNativeRefreshRequiresCurrentRunNotHistoricalReuse(t *testing.T) {
	if err := validateNativeChangeRunIdentity("424242", "424242"); err != nil {
		t.Fatalf("matching current run rejected: %v", err)
	}
	for _, testCase := range []struct{ selected, current string }{
		{selected: "424242", current: "424243"},
		{selected: "424242", current: ""},
		{selected: "", current: "424242"},
		{selected: "", current: ""},
	} {
		err := validateNativeChangeRunIdentity(testCase.selected, testCase.current)
		requireNativeRefreshError(t, err, "current run", "historical reuse_run_id is forbidden")
	}
}

func TestPreviousPublishedTipDriftIsRejectedBeforeStaging(t *testing.T) {
	if err := validatePreviousPublishedTip("origin/go", "old-tip", "go", "old-tip"); err != nil {
		t.Fatalf("matching previous ref and published tip rejected: %v", err)
	}
	err := validatePreviousPublishedTip("origin/go", "old-tip", "go", "moved-tip")
	requireNativeRefreshError(t, err, "previous-ref", "moved-tip", "fetch/archive the actual published tip")
}

func TestExplicitNativeRefreshAcceptsDeclaredChangesWithAllFiveFreshIdentities(t *testing.T) {
	directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "ios_arm64", "darwin_arm64")
	payloads, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"ios_arm64", "darwin_arm64"},
		fixtureProducerRunID, fixtureProducerRunID, evidencePath)
	if err != nil {
		t.Fatalf("declared Darwin+iOS change set with five current-run identity records and Build evidence rejected: %v", err)
	}
	declared := map[string]bool{"darwin_arm64": true, "ios_arm64": true}
	if len(payloads) != len(controlledPublishTargets) {
		t.Fatalf("native payload evidence has %d entries, want %d", len(payloads), len(controlledPublishTargets))
	}
	for _, payload := range payloads {
		if payload.Changed != declared[payload.Target] {
			t.Errorf("payload %s changed=%t, want %t", payload.Target, payload.Changed, declared[payload.Target])
		}
		if payload.SHA256 == "" || payload.PreviousSHA256 == "" {
			t.Errorf("payload %s is missing an audit digest", payload.Target)
		}
	}
	if err := validateNativeRefreshEvidence(directory, "go"); err == nil || !strings.Contains(err.Error(), "metadata-only") {
		t.Fatalf("the default no-declaration all-five-changed rule was relaxed: %v", err)
	}

	t.Run("first adoption from an identity-less legacy go generation", func(t *testing.T) {
		legacyRef := makeIdentitylessLegacyGoRef(t, directory)
		if _, err := validateExplicitNativeRefreshEvidence(directory, legacyRef, []string{"darwin_arm64", "ios_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, evidencePath); err != nil {
			t.Fatalf("declared refresh from an identity-less legacy go generation was rejected: %v", err)
		}
	})
	t.Run("future arbitrary declared subset is not a one-off target list", func(t *testing.T) {
		subsetDirectory, subsetEvidence := setupDeclaredNativeRefreshFixture(t, "android_arm64")
		if _, err := validateExplicitNativeRefreshEvidence(subsetDirectory, "go", []string{"android_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, subsetEvidence); err != nil {
			t.Fatalf("a different explicit one-target subset was rejected: %v", err)
		}
	})
	t.Run("ordinary all-five change without declaration still passes", func(t *testing.T) {
		fullDirectory, _ := setupDeclaredNativeRefreshFixture(t, controlledPublishTargets...)
		payloads, err := validateNativeRefreshEvidenceForTargets(fullDirectory, "go", nil)
		if err != nil {
			t.Fatalf("the legacy all-five changed refresh was rejected: %v", err)
		}
		for _, payload := range payloads {
			if !payload.Changed {
				t.Errorf("full refresh fixture target %s unexpectedly unchanged", payload.Target)
			}
		}
	})
}

func TestExplicitNativeRefreshRejectsUndeclaredChanges(t *testing.T) {
	directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
	writeTestFile(t, filepath.Join(directory, filepath.FromSlash(controlledNativeFiles["windows_amd64"])), "unexpected undeclared windows change")
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
		fixtureProducerRunID, fixtureProducerRunID, evidencePath)
	requireNativeRefreshError(t, err, "windows_amd64", "not in --native-change-targets", "undeclared native payload changes are refused")
}

func TestExplicitNativeRefreshRejectsDeclaredUnchangedTarget(t *testing.T) {
	directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
	oldPayload, err := gitBlobAtRef(directory, "go", controlledNativeFiles["ios_arm64"])
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, filepath.FromSlash(controlledNativeFiles["ios_arm64"])), string(oldPayload))
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	_, err = validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
		fixtureProducerRunID, fixtureProducerRunID, evidencePath)
	requireNativeRefreshError(t, err, "declared native change target ios_arm64", "byte-identical", "declared change must actually change")
}

func TestExplicitNativeRefreshRejectsZeroChangesAndDefaultRuleStillRejects(t *testing.T) {
	directory, evidencePath := setupDeclaredNativeRefreshFixture(t)
	if err := validateNativeRefreshEvidence(directory, "go"); err == nil || !strings.Contains(err.Error(), "metadata-only") {
		t.Fatalf("ordinary no-declaration refresh accepted all-byte-identical payloads: %v", err)
	}
	_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
		fixtureProducerRunID, fixtureProducerRunID, evidencePath)
	requireNativeRefreshError(t, err, "declared native change target darwin_arm64", "byte-identical")
}

func TestExplicitNativeRefreshRejectsMissingProductionEvidence(t *testing.T) {
	t.Run("missing native payload", func(t *testing.T) {
		directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
		path := filepath.Join(directory, filepath.FromSlash(controlledNativeFiles["ios_arm64"]))
		if err := runTestCommand(directory, "git", "rm", "--cached", "-f", "--", controlledNativeFiles["ios_arm64"]); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, evidencePath)
		requireNativeRefreshError(t, err, "ios_arm64", "current native payload", "unavailable")
	})
	t.Run("missing native identity record", func(t *testing.T) {
		directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
		if err := os.Remove(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath("darwin_arm64")))); err != nil {
			t.Fatal(err)
		}
		_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, evidencePath)
		requireNativeRefreshError(t, err, "darwin_arm64", "no valid native identity record")
	})
	t.Run("missing producer job", func(t *testing.T) {
		directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
		rewriteNativeProducerEvidence(t, evidencePath, func(evidence *nativeProducerEvidence) {
			index := fixtureTargetJobIndex(t, evidence, "ios_arm64")
			evidence.Jobs.Jobs = append(evidence.Jobs.Jobs[:index], evidence.Jobs.Jobs[index+1:]...)
			evidence.Jobs.TotalCount = len(evidence.Jobs.Jobs)
		})
		_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, evidencePath)
		requireNativeRefreshError(t, err, "no completed successful producer job for ios_arm64")
	})
	t.Run("mixed attempt in embedded records", func(t *testing.T) {
		directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
		writeNativeIdentityRecordsForFixture(t, directory, func(target string, record *nativeIdentityRecord) {
			if target == "ios_arm64" {
				record.ProducerRunAttempt++
			}
		})
		_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, evidencePath)
		requireNativeRefreshError(t, err, "ios_arm64", "attempt")
	})
	t.Run("mixed attempt in API evidence", func(t *testing.T) {
		directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
		rewriteNativeProducerEvidence(t, evidencePath, func(evidence *nativeProducerEvidence) {
			evidence.Run.RunAttempt++
		})
		_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, evidencePath)
		requireNativeRefreshError(t, err, "attempt")
	})
	for _, conclusion := range []string{"skipped", "failure"} {
		t.Run("Build "+conclusion+" cannot be presented as fresh production", func(t *testing.T) {
			directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
			rewriteNativeProducerEvidence(t, evidencePath, func(evidence *nativeProducerEvidence) {
				index := fixtureTargetJobIndex(t, evidence, "ios_arm64")
				evidence.Jobs.Jobs[index].Steps[0].Conclusion = conclusion
			})
			_, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
				fixtureProducerRunID, fixtureProducerRunID, evidencePath)
			requireNativeRefreshError(t, err, "ios_arm64", "actual Build step", "cache-only or failed builds are refused")
		})
	}
	t.Run("unchanged identity records are not new generation evidence", func(t *testing.T) {
		directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
		previous := filepath.Join(t.TempDir(), "previous-with-same-identities")
		if err := runTestCommand(directory, "git", "worktree", "add", "--detach", previous, "HEAD"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = runTestCommand(directory, "git", "worktree", "remove", "--force", previous) })
		if err := runTestCommand(previous, "git", "restore", "--source=go", "--staged", "--worktree", "--", "lib"); err != nil {
			t.Fatal(err)
		}
		for _, target := range controlledPublishTargets {
			relative := nativeIdentityRecordPath(target)
			raw, err := os.ReadFile(filepath.Join(directory, filepath.FromSlash(relative)))
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(previous, filepath.FromSlash(relative)), string(raw))
		}
		if err := runTestCommand(previous, "git", "add", "-f", "-A"); err != nil {
			t.Fatal(err)
		}
		if err := runTestCommand(previous, "git", "commit", "-m", "previous generation carrying the same identity records"); err != nil {
			t.Fatal(err)
		}
		sameIdentityRef := strings.TrimSpace(runCommandOutput(previous, "git", "rev-parse", "HEAD"))
		_, err := validateExplicitNativeRefreshEvidence(directory, sameIdentityRef, []string{"darwin_arm64", "ios_arm64"},
			fixtureProducerRunID, fixtureProducerRunID, evidencePath)
		requireNativeRefreshError(t, err, "android_amd64", "identity record", "is unchanged from", "five new current-run identity records")
	})
}

func TestExplicitNativeRefreshReceiptIsPersistentAuditMetadata(t *testing.T) {
	directory, evidencePath := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
	payloads, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"ios_arm64", "darwin_arm64"},
		fixtureProducerRunID, fixtureProducerRunID, evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	sourceCommit := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	previousGoCommit := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "go^{commit}"))
	receipt, err := buildNativeGenerationReceipt(directory, sourceCommit, previousGoCommit, nativeRefreshModeExplicit,
		[]string{"ios_arm64", "darwin_arm64"}, payloads)
	if err != nil {
		t.Fatalf("valid explicit refresh receipt rejected: %v", err)
	}
	if receipt.SchemaVersion != nativeGenerationReceiptSchemaVersion || receipt.Mode != nativeRefreshModeExplicit {
		t.Fatalf("unexpected receipt schema/mode: %+v", receipt)
	}
	if got, want := strings.Join(receipt.DeclaredNativeChangeTargets, ","), "darwin_arm64,ios_arm64"; got != want {
		t.Errorf("receipt declared targets = %q, want canonical %q", got, want)
	}
	if got, want := strings.Join(receipt.ByteIdenticalNativeTargets, ","), "android_amd64,android_arm64,windows_amd64"; got != want {
		t.Errorf("receipt byte-identical targets = %q, want %q", got, want)
	}
	if receipt.SourceCommit != sourceCommit || receipt.PreviousGoCommit != previousGoCommit {
		t.Errorf("receipt source/previous commits do not bind the actual transition: %+v", receipt)
	}
	if receipt.ProducerRunID != fixtureProducerRunID || receipt.ProducerRunAttempt != fixtureProducerRunAttempt {
		t.Errorf("receipt producer identity = run %q attempt %d, want %q/%d", receipt.ProducerRunID, receipt.ProducerRunAttempt,
			fixtureProducerRunID, fixtureProducerRunAttempt)
	}
	if len(receipt.NativePayloads) != len(controlledPublishTargets) {
		t.Fatalf("receipt has %d native payloads, want %d", len(receipt.NativePayloads), len(controlledPublishTargets))
	}
	for _, payload := range receipt.NativePayloads {
		if payload.Bytes <= 0 || payload.PreviousBytes <= 0 || payload.SHA256 == "" || payload.PreviousSHA256 == "" {
			t.Errorf("receipt payload %s lacks byte/digest audit fields: %+v", payload.Target, payload)
		}
		if payload.Changed != (payload.Target == "darwin_arm64" || payload.Target == "ios_arm64") {
			t.Errorf("receipt payload %s changed=%t is inconsistent with declaration", payload.Target, payload.Changed)
		}
		if payload.Changed == (payload.SHA256 == payload.PreviousSHA256) {
			t.Errorf("receipt payload %s digest/change flag inconsistent: %+v", payload.Target, payload)
		}
	}
	if err := writeNativeGenerationReceipt(directory, receipt); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, filepath.FromSlash(nativeGenerationReceiptPath))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("native generation receipt was not written: %v", err)
	}
	var decoded nativeGenerationReceipt
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("written receipt cannot be decoded: %v", err)
	}
	if !reflect.DeepEqual(decoded, receipt) {
		t.Errorf("persisted receipt differs from the verified receipt\n got: %+v\nwant: %+v", decoded, receipt)
	}
	if !strings.Contains(string(raw), `"declared_native_change_targets": [`) {
		t.Error("serialized receipt does not contain the declaration field")
	}

	// all/ is the generated package tree retained wholesale by go-only. The
	// generator may rewrite its own files but must not drop this audit metadata.
	generateAllPackage(directory, "github.com/sagernet/cronet-go", "v0.0.1-test", []string{"darwin_arm64"},
		map[string]string{"darwin_arm64": "v0.0.0-test"})
	if after, err := os.ReadFile(path); err != nil || string(after) != string(raw) {
		t.Errorf("native generation receipt did not survive all-package generation: err=%v", err)
	}
}

func TestNativeGenerationReceiptModesForFullAndLegacySeedRefresh(t *testing.T) {
	t.Run("full refresh", func(t *testing.T) {
		directory, _ := setupDeclaredNativeRefreshFixture(t, controlledPublishTargets...)
		payloads, err := validateNativeRefreshEvidenceForTargets(directory, "go", nil)
		if err != nil {
			t.Fatal(err)
		}
		sourceCommit := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
		previousGoCommit := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "go^{commit}"))
		receipt, err := buildNativeGenerationReceipt(directory, sourceCommit, previousGoCommit, nativeRefreshModeFull, nil, payloads)
		if err != nil {
			t.Fatalf("valid full-refresh receipt rejected: %v", err)
		}
		if receipt.Mode != nativeRefreshModeFull || len(receipt.DeclaredNativeChangeTargets) != 0 || len(receipt.ByteIdenticalNativeTargets) != 0 {
			t.Errorf("full-refresh receipt has unexpected classification: %+v", receipt)
		}
	})
	t.Run("legacy seed upgrade", func(t *testing.T) {
		directory, legacyRef, evidencePath := setupSeedUpgradeFixture(t)
		if err := validateLegacySeedUpgradeEvidence(directory, legacyRef, evidencePath, fixtureProducerRunID, fixtureProducerRunID); err != nil {
			t.Fatal(err)
		}
		payloads, err := observeNativeRefreshPayloads(directory, legacyRef)
		if err != nil {
			t.Fatal(err)
		}
		sourceCommit := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
		receipt, err := buildNativeGenerationReceipt(directory, sourceCommit, legacyRef, nativeRefreshModeSeed, nil, payloads)
		if err != nil {
			t.Fatalf("valid legacy seed-upgrade receipt rejected: %v", err)
		}
		if receipt.Mode != nativeRefreshModeSeed || len(receipt.DeclaredNativeChangeTargets) != 0 {
			t.Errorf("legacy seed-upgrade receipt has unexpected classification: %+v", receipt)
		}
		if got := strings.Join(receipt.ByteIdenticalNativeTargets, ","); got != strings.Join(controlledPublishTargets, ",") {
			t.Errorf("legacy seed-upgrade receipt identical targets = %q, want all five", got)
		}
		for _, payload := range receipt.NativePayloads {
			if payload.Changed {
				t.Errorf("legacy seed-upgrade receipt records changed payload %s", payload.Target)
			}
		}
	})
}

func TestDeclaredNativeRefreshRefreshesAllFiveIdentityBearingLibModules(t *testing.T) {
	directory, _ := setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
	refreshed := changedLibraryTargetsFrom(directory, "go")
	if err := validateRefreshedTargets(controlledPublishTargets, refreshed); err != nil {
		t.Fatalf("all five new identity-bearing lib modules must be staged from previous go: %v", err)
	}
	if got, want := strings.Join(refreshed, ","), strings.Join(controlledPublishTargets, ","); got != want {
		t.Fatalf("refreshed lib modules = %q, want all five controlled modules %q (native payload bytes alone differ only for declared targets)", got, want)
	}
	allTargets, err := libTargetDirectories(directory)
	if err != nil {
		t.Fatal(err)
	}
	previousVersions := make(map[string]string, len(allTargets))
	for _, target := range allTargets {
		previousVersions[target] = "v0.0.0-old-" + target
	}
	const newVersion = "v0.0.0-new-identity-generation"
	versions, err := libraryVersionsForPublish(allTargets, refreshed, newVersion, previousVersions)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLibraryVersionMapping(allTargets, refreshed, newVersion, previousVersions, versions); err != nil {
		t.Fatalf("the unchanged module mapping validator rejected the identity-bearing generation: %v", err)
	}
	for _, target := range allTargets {
		want := previousVersions[target]
		if containsTarget(controlledPublishTargets, target) {
			want = newVersion
		}
		if versions[target] != want {
			t.Errorf("lib/%s version = %q, want %q", target, versions[target], want)
		}
	}
}

func TestDeclaredNativeRefreshWorkflowSchemaIsExplicitAndDryRunNonWriting(t *testing.T) {
	for flagName, wantDefault := range map[string]string{
		"native-change-targets": "",
		"dry-run":               "false",
	} {
		flag := commandPublish.Flags().Lookup(flagName)
		if flag == nil {
			t.Errorf("publish command has no --%s flag", flagName)
			continue
		}
		if flag.DefValue != wantDefault {
			t.Errorf("publish --%s default = %q, want %q", flagName, flag.DefValue, wantDefault)
		}
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "naive-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	dispatchStart := strings.Index(workflow, "\n  workflow_dispatch:\n")
	dispatchEnd := strings.Index(workflow, "\n  push:\n")
	if dispatchStart < 0 || dispatchEnd < 0 {
		t.Fatal("cannot find workflow_dispatch inputs block")
	}
	dispatch := workflow[dispatchStart : dispatchStart+dispatchEnd]
	for _, required := range []string{
		"      native_change_targets:\n",
		"        type: string\n",
		"        required: false\n",
		"        default: ''\n",
		"Optional normal native refresh declaration",
		"Every undeclared controlled payload must stay byte-identical",
		"      dry_run:\n",
		"        description: 'Non-writing preview of a declared normal native refresh",
		"        type: boolean\n",
		"never commits, tags, or pushes",
	} {
		if !strings.Contains(dispatch, required) {
			t.Errorf("workflow_dispatch block missing declared-refresh schema %q", required)
		}
	}

	plan := workflowJobText(t, workflow, "plan")
	for _, required := range []string{
		"INPUT_NATIVE_CHANGE_TARGETS: ${{ inputs.native_change_targets }}",
		"INPUT_DRY_RUN: ${{ inputs.dry_run }}",
		`native_change_targets="${INPUT_NATIVE_CHANGE_TARGETS:-}"`,
		`if [ -n "$native_change_targets" ]; then`,
		"native_change_targets requires a fresh normal jiejiebox refresh and cannot combine with reuse_run_id, seed_upgrade, go_only, or validate_only",
		"native_change_targets requires either publish=true or dry_run=true (dry_run is non-publishing)",
		"native_change_targets must be a comma-separated list without empty targets",
		"native_change_targets must contain at least one non-empty exact target name",
		`android_amd64|android_arm64|darwin_arm64|ios_arm64|windows_amd64) ;;`,
		`echo "unknown native_change_targets entry: $target"`,
		`echo "duplicate native_change_targets entry: $target"`,
		`if [ "${INPUT_DRY_RUN:-}" = "true" ]; then`,
		"dry_run requires a non-empty native_change_targets declaration, profile=jiejiebox, publish=false, no reuse_run_id, and neither seed_upgrade, go_only nor validate_only",
	} {
		if !strings.Contains(plan, required) {
			t.Errorf("plan job missing declared-refresh validation/wiring %q", required)
		}
	}
	planStepStart := strings.Index(plan, "      - id: plan\n")
	if planStepStart < 0 {
		t.Fatal("cannot find plan step")
	}
	planRunStart := strings.Index(plan[planStepStart:], "\n        run: |")
	if planRunStart < 0 {
		t.Fatal("cannot find plan shell")
	}
	planShell := plan[planStepStart+planRunStart:]
	if strings.Contains(planShell, "inputs.native_change_targets") || strings.Contains(planShell, "inputs.dry_run") || strings.Contains(planShell, "${{") {
		t.Error("plan shell must consume native_change_targets and dry_run through quoted env variables, never expression interpolation")
	}

	publishJob := workflowJobText(t, workflow, "publish")
	for _, required := range []string{
		"&& (inputs.publish || inputs.validate_only || inputs.dry_run)",
		"if: inputs.publish || inputs.validate_only || inputs.dry_run",
		"NATIVE_CHANGE_TARGETS: ${{ inputs.native_change_targets }}",
		`if [ -n "${NATIVE_CHANGE_TARGETS:-}" ]; then`,
		`extra+=(--native-change-targets "${NATIVE_CHANGE_TARGETS}")`,
		`candidate_dir="${RUNNER_TEMP}/e07-candidate-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"`,
		`extra+=(--dry-run --candidate-dir "${candidate_dir}")`,
		`extra+=(--candidate-identity-output "${candidate_identity}")`,
		"Upload Ubuntu-frozen native refresh candidate identity",
		"name: e07-native-refresh-candidate-identity",
		"path: ${{ runner.temp }}/e07-candidate-${{ github.run_id }}-${{ github.run_attempt }}-identity.json",
		"if: inputs.go_only || inputs.native_change_targets != ''",
		"Upload the validated artifact manifest for cross-platform checks",
		"Check candidate Go link/ABI for Android",
		"Check candidate Go link/ABI for Windows purego",
	} {
		if !strings.Contains(publishJob, required) {
			t.Errorf("publish job missing declared-refresh/dry-run wiring %q", required)
		}
	}
	if got := strings.Count(publishJob, "if: inputs.publish && !inputs.go_only && inputs.native_change_targets == ''"); got != 2 {
		t.Errorf("publish-only configure/record gates for non-declared path = %d, want 2; declared refresh must be preflight-only", got)
	}
	if strings.Contains(publishJob, "if: inputs.dry_run") || strings.Contains(publishJob, "|| inputs.dry_run &&") {
		t.Error("dry_run must not open a separate write-capable step")
	}
	if strings.Contains(publishJob, "Archive the previous published tip") || strings.Contains(publishJob, "git push origin") {
		t.Error("preflight publish job must not write archive or go refs before link validation")
	}
	appleJob := workflowJobText(t, workflow, "validate-go-only-apple")
	for _, required := range []string{
		"&& (inputs.go_only || inputs.native_change_targets != '')",
		"needs.publish.result == 'success'",
		"run-id: ${{ inputs.reuse_run_id || github.run_id }}",
		"Download Ubuntu-frozen native refresh candidate identity",
		"name: e07-native-refresh-candidate-identity",
		"Pin declared refresh to Ubuntu-frozen previous go SHA",
		"previous_go_commit",
		"actual_tip",
		"EXPECTED_PREVIOUS_GO_COMMIT=${expected_previous}",
		`--previous-ref "${EXPECTED_PREVIOUS_GO_COMMIT}"`,
		"Validate and materialize the go-only candidate",
		"Validate and materialize the declared native refresh candidate",
		`--native-change-targets "${NATIVE_CHANGE_TARGETS}"`,
		`candidate_dir="${RUNNER_TEMP}/e07-candidate-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}"`,
		`--dry-run --candidate-dir "${candidate_dir}"`,
		`--candidate-identity-output "${candidate_dir}-identity.json"`,
		"Require Apple candidate to match Ubuntu-frozen candidate",
		"refusing mixed-candidate link reports",
		"Download Ubuntu link reports for frozen-candidate verification",
		"Verify all five link reports name the Ubuntu-frozen candidate",
		`--dry-run --link-report-dir "${verify_dir}"`,
		"check-native-link.sh darwin_arm64 darwin arm64 test",
		"check-native-link.sh ios_arm64 ios arm64 ios-c-archive",
	} {
		if !strings.Contains(appleJob, required) {
			t.Errorf("Apple validation job missing declared native refresh link-gate wiring %q", required)
		}
	}
	if pin, materialize, verify := strings.Index(appleJob, "Pin declared refresh to Ubuntu-frozen previous go SHA"),
		strings.Index(appleJob, "Validate and materialize the declared native refresh candidate"),
		strings.Index(appleJob, "Verify all five link reports name the Ubuntu-frozen candidate"); pin < 0 || materialize <= pin || verify <= materialize {
		t.Error("Apple job must pin the Ubuntu-frozen baseline before materializing and verify all five reports afterward")
	}
	writerJob := workflowJobText(t, workflow, "publish-go-only")
	for _, required := range []string{
		"needs: [plan, publish, validate-go-only-apple]",
		"inputs.publish && !inputs.dry_run && inputs.profile == 'jiejiebox'",
		"&& (inputs.go_only || inputs.native_change_targets != '')",
		"needs.publish.result == 'success'",
		"needs['validate-go-only-apple'].result == 'success'",
		"pattern: e07-link-reports-*",
		"merge-multiple: true",
		"Publish go-only only after all link/ABI receipts succeed",
		"Publish declared native refresh only after all link/ABI receipts succeed",
		`--native-change-targets "${NATIVE_CHANGE_TARGETS}"`,
		`--link-report-dir "${GITHUB_WORKSPACE}/link-reports"`,
		"NATIVE_IDENTITY_RUN_ID: ${{ inputs.reuse_run_id || github.run_id }}",
		"Configure git",
	} {
		if !strings.Contains(writerJob, required) {
			t.Errorf("gated final writer missing declared native refresh wiring %q", required)
		}
	}
	if block := workflowJobText(t, workflow, "consume"); strings.Contains(block, "dry_run") {
		t.Error("consume must not run for a normal-refresh dry_run")
	}
	// The new raw string input appears only in env bindings, never directly in
	// a run script; the dry_run boolean is likewise consumed from env.
	for _, line := range strings.Split(workflow, "\n") {
		if (strings.Contains(line, "${{ inputs.native_change_targets }}") || strings.Contains(line, "${{ inputs.dry_run }}")) &&
			!strings.Contains(line, ": ${{") {
			t.Errorf("raw native_change_targets/dry_run expression is interpolated outside an env binding: %s", line)
		}
	}
}

func TestDeclaredNativeRefreshDisablesWholeBuildCacheForAllProducers(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "naive-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(raw)
	const bypass = "if: inputs.seed_upgrade != true && (github.event_name != 'workflow_dispatch' || inputs.native_change_targets == '')"
	if got := strings.Count(workflow, bypass); got != 5 {
		t.Fatalf("whole-package build cache bypass for seed/explicit/dry-run = %d, want 5", got)
	}
	for _, job := range []string{"linux", "darwin", "windows", "android", "linux-musl"} {
		block := workflowJobText(t, workflow, job)
		if !strings.Contains(block, "id: build-cache") || !strings.Contains(block, bypass) {
			t.Errorf("%s does not bypass its whole-package build cache for explicit/dry-run refresh", job)
		}
		if !strings.Contains(block, "if: steps.build-cache.outputs.cache-hit != 'true'") {
			t.Errorf("%s Build is not conditional on the (bypassed) package cache step", job)
		}
	}
	// An existing cache must not make a declared refresh reuse old outputs: the
	// cache action is skipped (its output is empty) and Build remains enabled.
	darwin := workflowJobText(t, workflow, "darwin")
	if strings.Contains(darwin, "steps.build-cache.outputs.cache-hit == 'true'") {
		t.Error("darwin must not skip Build on a cache-hit=true path")
	}
	// ccache/sccache are compiler accelerators, not the whole native output; they
	// remain available when the package cache step is intentionally skipped.
	if !strings.Contains(darwin, "if: steps.build-cache.outputs.cache-hit != 'true'\n        run: ccache -z") ||
		!strings.Contains(workflowJobText(t, workflow, "windows"), "Cache sccache files") {
		t.Error("compiler caches should remain available while whole-package cache is bypassed")
	}
}
