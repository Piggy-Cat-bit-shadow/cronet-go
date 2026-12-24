package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func writeNativeArtifactTreeFixture(t *testing.T, directory, manifestPath string) controlledArtifactManifest {
	t.Helper()
	manifest := controlledArtifactManifest{
		SchemaVersion:    1,
		Profile:          "jiejiebox",
		SourceCommit:     strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD")),
		ChromiumBaseline: "154.0.8037.49",
	}
	for index, target := range controlledPublishTargets {
		files := make(map[string]artifactManifestFile)
		for _, relative := range requiredControlledArtifactFiles(target) {
			var contents []byte
			switch {
			case relative == controlledNativeFiles[target]:
				contents = []byte(strings.Repeat(string(rune('a'+index)), 1024*1024+index+1))
			case strings.HasPrefix(relative, "include/") || relative == "include_cgo.go":
				contents = []byte("// shared fixture header/binding " + relative + "\n")
			default:
				contents = []byte("// fixture target file " + relative + "\n")
			}
			writeTestFile(t, filepath.Join(directory, filepath.FromSlash(relative)), string(contents))
			digest := sha256.Sum256(contents)
			files[relative] = artifactManifestFile{SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(contents))}
		}
		manifest.Artifacts = append(manifest.Artifacts, artifactManifestEntry{
			Artifact: controlledArtifactNames[target], Target: target, Files: files,
		})
	}
	writeArtifactManifest(t, manifestPath, manifest)
	return manifest
}

func setupStagedControlledNativeTreeFixture(t *testing.T) (string, string, controlledArtifactManifest) {
	t.Helper()
	directory := gitRepository(t, "")
	for _, args := range [][]string{
		{"git", "config", "user.name", "native-tree-test"},
		{"git", "config", "user.email", "native-tree-test@example.invalid"},
	} {
		if err := runTestCommand(directory, args...); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(directory, "fixture-source.txt"), "seed source for the artifact manifest\n")
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "-m", "fixture base for staged artifact inventory"); err != nil {
		t.Fatal(err)
	}
	// Keep a lightweight old published baseline with ordinary payload files so
	// byte-observation helpers can compare the new staged objects against it.
	for _, target := range controlledPublishTargets {
		writeTestFile(t, filepath.Join(directory, filepath.FromSlash(controlledNativeFiles[target])), "old-regular-baseline-payload-"+target)
	}
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "-m", "old ordinary native payload baseline"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "branch", "go"); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "cronet-artifacts-manifest.json")
	manifest := writeNativeArtifactTreeFixture(t, directory, manifestPath)
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	return directory, manifestPath, manifest
}

func TestControlledNativeArtifactTreeInventoryIsExactAndOrdinary(t *testing.T) {
	t.Run("complete staged inventory passes and matches manifest", func(t *testing.T) {
		directory, manifestPath, _ := setupStagedControlledNativeTreeFixture(t)
		head := strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
		if err := validateControlledArtifactManifest(manifestPath, directory, head); err != nil {
			t.Fatalf("complete ordinary artifact fixture rejected: %v", err)
		}
		if err := validateStagedControlledNativeTree(directory, manifestPath); err != nil {
			t.Fatalf("exact staged native tree rejected: %v", err)
		}
	})
	t.Run("stale old file in controlled target is rejected", func(t *testing.T) {
		directory, manifestPath, _ := setupStagedControlledNativeTreeFixture(t)
		writeTestFile(t, filepath.Join(directory, "lib", "darwin_arm64", "stale-old-file.o"), "old leftover\n")
		if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
			t.Fatal(err)
		}
		err := validateStagedControlledNativeTree(directory, manifestPath)
		requireNativeRefreshError(t, err, "darwin_arm64", "unexpected extra file", "stale or residual")
	})
	t.Run("extra shared header is rejected", func(t *testing.T) {
		directory, manifestPath, _ := setupStagedControlledNativeTreeFixture(t)
		writeTestFile(t, filepath.Join(directory, "include", "stale-old.h"), "// leftover header\n")
		if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
			t.Fatal(err)
		}
		err := validateStagedControlledNativeTree(directory, manifestPath)
		requireNativeRefreshError(t, err, "include/stale-old.h", "unexpected extra file", "stale or residual")
	})
	t.Run("missing generated binding is rejected", func(t *testing.T) {
		directory, manifestPath, _ := setupStagedControlledNativeTreeFixture(t)
		relative := "lib/android_arm64/libcronet_purego.go"
		if err := os.Remove(filepath.Join(directory, filepath.FromSlash(relative))); err != nil {
			t.Fatal(err)
		}
		if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
			t.Fatal(err)
		}
		err := validateStagedControlledNativeTree(directory, manifestPath)
		requireNativeRefreshError(t, err, "missing required file", relative)
	})
	t.Run("staged content mismatch is rejected", func(t *testing.T) {
		directory, manifestPath, _ := setupStagedControlledNativeTreeFixture(t)
		relative := "lib/windows_amd64/libcronet.go"
		writeTestFile(t, filepath.Join(directory, filepath.FromSlash(relative)), "// modified after manifest validation\n")
		if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
			t.Fatal(err)
		}
		err := validateStagedControlledNativeTree(directory, manifestPath)
		requireNativeRefreshError(t, err, relative, "does not match the validated artifact manifest")
	})
	t.Run("staged symlink mode is rejected", func(t *testing.T) {
		directory, manifestPath, _ := setupStagedControlledNativeTreeFixture(t)
		relative := "lib/ios_arm64/libcronet.a"
		object, err := gitIndexObjectForPath(directory, relative)
		if err != nil {
			t.Fatal(err)
		}
		if err := runTestCommand(directory, "git", "update-index", "--cacheinfo", "120000,"+object.Object+","+relative); err != nil {
			t.Fatal(err)
		}
		err = validateStagedControlledNativeTree(directory, manifestPath)
		requireNativeRefreshError(t, err, relative, "mode 120000", "symlink", "ordinary regular files are required")
	})
	t.Run("manifest extra file is rejected", func(t *testing.T) {
		directory, manifestPath, manifest := setupStagedControlledNativeTreeFixture(t)
		extra := "lib/android_amd64/unexpected-extra.o"
		writeTestFile(t, filepath.Join(directory, filepath.FromSlash(extra)), "unexpected artifact extra\n")
		digest := sha256.Sum256([]byte("unexpected artifact extra\n"))
		manifest.Artifacts[0].Files[extra] = artifactManifestFile{SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len("unexpected artifact extra\n"))}
		writeArtifactManifest(t, manifestPath, manifest)
		err := validateControlledArtifactManifest(manifestPath, directory, manifest.SourceCommit)
		requireNativeRefreshError(t, err, "unexpected extra file", extra)
	})
}

func commitPreviousNativePayloadAsSymlink(t *testing.T, directory string) (string, string) {
	t.Helper()
	worktree := filepath.Join(t.TempDir(), "symlink-previous")
	if err := runTestCommand(directory, "git", "worktree", "add", "--detach", worktree, "go"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runTestCommand(directory, "git", "worktree", "remove", "--force", worktree) })
	targetText := filepath.Join(t.TempDir(), "link-target.txt")
	writeTestFile(t, targetText, "not a native archive: this was a symlink target path\n")
	rawOID, err := exec.Command("git", "-C", worktree, "hash-object", "-w", targetText).Output()
	if err != nil {
		t.Fatal(err)
	}
	oid := strings.TrimSpace(string(rawOID))
	relative := controlledNativeFiles["darwin_arm64"]
	if err := runTestCommand(worktree, "git", "update-index", "--cacheinfo", "120000,"+oid+","+relative); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(worktree, "git", "commit", "-m", "previous native payload is a symlink object"); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(runCommandOutput(worktree, "git", "rev-parse", "HEAD")), relative
}

func TestPreviousAndStagedNativeObjectsRefuseSymlinks(t *testing.T) {
	t.Run("previous go tree symlink payload is not treated as native bytes", func(t *testing.T) {
		directory := setupPreviousRefRestoreFixture(t)
		symlinkRef, relative := commitPreviousNativePayloadAsSymlink(t, directory)
		err := validatePreviousPublishedNativeTree(directory, symlinkRef)
		requireNativeRefreshError(t, err, relative, "mode 120000", "symlink", "ordinary regular files are required")
		err = validateNativeRefreshEvidence(directory, symlinkRef)
		requireNativeRefreshError(t, err, "darwin_arm64", "previous native payload", "mode 120000", "symlink")
	})
	t.Run("staged payload symlink is rejected before reading bytes", func(t *testing.T) {
		directory, _, _ := setupStagedControlledNativeTreeFixture(t)
		relative := controlledNativeFiles["ios_arm64"]
		object, err := gitIndexObjectForPath(directory, relative)
		if err != nil {
			t.Fatal(err)
		}
		if err := runTestCommand(directory, "git", "update-index", "--cacheinfo", "120000,"+object.Object+","+relative); err != nil {
			t.Fatal(err)
		}
		_, err = observeNativeRefreshPayloads(directory, "go")
		requireNativeRefreshError(t, err, "ios_arm64", "current native payload", "mode 120000", "symlink")
	})
}

func TestArtifactManifestRejectsSymlinkWithMatchingTargetBytes(t *testing.T) {
	root, manifestPath, _ := writeControlledArtifactManifestFixture(t)
	relative := controlledNativeFiles["windows_amd64"]
	path := filepath.Join(root, filepath.FromSlash(relative))
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join(t.TempDir(), "matching-regular-target.bin")
	if err := os.WriteFile(linkTarget, contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkTarget, path); err != nil {
		t.Skipf("creating a filesystem symlink is not permitted in this environment: %v", err)
	}
	err = validateControlledArtifactManifest(manifestPath, root, strings.Repeat("ab", 20))
	requireNativeRefreshError(t, err, relative, "ordinary regular file", "symlink")
}

func writeLinkReportsForCandidateSHA(t *testing.T, reportDirectory, candidateSHA string) {
	t.Helper()
	for target, expected := range expectedNativeLinkReports {
		report := nativeLinkReport{
			SchemaVersion:   nativeLinkReportSchemaVersion,
			Target:          target,
			GOOS:            expected.GOOS,
			GOARCH:          expected.GOARCH,
			Mode:            expected.Mode,
			CandidateSHA256: candidateSHA,
			Status:          "linked",
		}
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(reportDirectory, "link-"+target+".json"), string(append(raw, '\n')))
	}
}

func setupNativeRefreshLinkCandidateFixture(t *testing.T) (directory, evidencePath, sourceCommit, previousCommit string, receipt nativeGenerationReceipt) {
	t.Helper()
	directory, evidencePath = setupDeclaredNativeRefreshFixture(t, "darwin_arm64", "ios_arm64")
	payloads, err := validateExplicitNativeRefreshEvidence(directory, "go", []string{"darwin_arm64", "ios_arm64"},
		fixtureProducerRunID, fixtureProducerRunID, evidencePath)
	if err != nil {
		t.Fatal(err)
	}
	sourceCommit = strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD"))
	previousCommit = strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "go^{commit}"))
	receipt, err = buildNativeGenerationReceipt(directory, sourceCommit, previousCommit, nativeRefreshModeExplicit,
		[]string{"darwin_arm64", "ios_arm64"}, payloads)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeNativeGenerationReceipt(directory, receipt); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	return directory, evidencePath, sourceCommit, previousCommit, receipt
}

func TestDeclaredNativeRefreshCandidateBindsLinkReportsToStagedTree(t *testing.T) {
	directory, _, sourceCommit, previousCommit, receipt := setupNativeRefreshLinkCandidateFixture(t)
	declared := []string{"darwin_arm64", "ios_arm64"}
	identity, err := nativeRefreshCandidateIdentityAt(directory, sourceCommit, previousCommit, declared)
	if err != nil {
		t.Fatal(err)
	}
	if identity.SchemaVersion != nativeRefreshCandidateSchemaVersion || identity.Mode != nativeRefreshModeExplicit {
		t.Errorf("unexpected candidate identity schema/mode: %+v", identity)
	}
	if identity.SourceCommit != sourceCommit || identity.PreviousGoCommit != previousCommit {
		t.Errorf("candidate identity does not bind actual source/previous commits: %+v", identity)
	}
	if !hex40(identity.StagedTreeOID) || !hexDigest(identity.CandidateSHA256) {
		t.Errorf("candidate identity lacks staged tree/digest: %+v", identity)
	}
	if strings.Join(identity.DeclaredNativeChangeTargets, ",") != "darwin_arm64,ios_arm64" {
		t.Errorf("candidate identity declaration = %v", identity.DeclaredNativeChangeTargets)
	}
	if identity.ProducerRunID != fixtureProducerRunID || identity.ProducerRunAttempt != fixtureProducerRunAttempt {
		t.Errorf("candidate identity producer = %q/%d", identity.ProducerRunID, identity.ProducerRunAttempt)
	}
	if len(identity.NativePayloads) != len(controlledPublishTargets) {
		t.Errorf("candidate identity has %d native payloads, want five", len(identity.NativePayloads))
	}
	for _, payload := range receipt.NativePayloads {
		if identity.NativePayloads[payload.Target] != payload.SHA256 {
			t.Errorf("candidate identity payload digest for %s does not match receipt", payload.Target)
		}
	}
	again, err := nativeRefreshCandidateIdentityAt(directory, sourceCommit, previousCommit, declared)
	if err != nil || again.CandidateSHA256 != identity.CandidateSHA256 {
		t.Fatalf("candidate identity is not deterministic: again=%+v err=%v", again, err)
	}

	reports := t.TempDir()
	writeLinkReportsForCandidateSHA(t, reports, identity.CandidateSHA256)
	if err := validateDeclaredNativeRefreshLinkReports(reports, directory, sourceCommit, previousCommit, declared); err != nil {
		t.Fatalf("complete five-target reports for the exact staged candidate rejected: %v", err)
	}
	for _, testCase := range []struct {
		name   string
		mutate func(t *testing.T, reports string)
		want   []string
	}{
		{name: "missing iOS c-archive report blocks", mutate: func(t *testing.T, reports string) {
			if err := os.Remove(filepath.Join(reports, "link-ios_arm64.json")); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"ios_arm64", "missing"}},
		{name: "failed report blocks", mutate: func(t *testing.T, reports string) {
			path := filepath.Join(reports, "link-darwin_arm64.json")
			report, err := readNativeLinkReport(path)
			if err != nil {
				t.Fatal(err)
			}
			report.Status = "failed"
			raw, _ := json.Marshal(report)
			writeTestFile(t, path, string(raw))
		}, want: []string{"darwin_arm64", "not successful"}},
		{name: "report for a different candidate blocks", mutate: func(t *testing.T, reports string) {
			path := filepath.Join(reports, "link-android_arm64.json")
			report, err := readNativeLinkReport(path)
			if err != nil {
				t.Fatal(err)
			}
			report.CandidateSHA256 = strings.Repeat("00", 32)
			raw, _ := json.Marshal(report)
			writeTestFile(t, path, string(raw))
		}, want: []string{"android_arm64", "belongs to candidate"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			caseReports := t.TempDir()
			writeLinkReportsForCandidateSHA(t, caseReports, identity.CandidateSHA256)
			testCase.mutate(t, caseReports)
			err := validateDeclaredNativeRefreshLinkReports(caseReports, directory, sourceCommit, previousCommit, declared)
			requireNativeRefreshError(t, err, testCase.want...)
		})
	}
	if err := validateDeclaredNativeRefreshLinkReports("", directory, sourceCommit, previousCommit, declared); err == nil || !strings.Contains(err.Error(), "requires --link-report-dir") {
		t.Fatalf("missing link report directory was not rejected: %v", err)
	}

	// The identity binds the actual staged tree, not just commit inputs: any
	// staged file change invalidates reports for the old candidate.
	writeTestFile(t, filepath.Join(directory, "lib", "windows_amd64", "go.mod"), "// staged tree changed after link checks\n")
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	changed, err := nativeRefreshCandidateIdentityAt(directory, sourceCommit, previousCommit, declared)
	if err != nil {
		t.Fatal(err)
	}
	if changed.StagedTreeOID == identity.StagedTreeOID || changed.CandidateSHA256 == identity.CandidateSHA256 {
		t.Error("candidate identity did not change when the actual staged tree changed")
	}
	err = validateDeclaredNativeRefreshLinkReports(reports, directory, sourceCommit, previousCommit, declared)
	requireNativeRefreshError(t, err, "belongs to candidate")
}

func TestDryRunMixedUbuntuAppleReportsAfterGoTipDriftAreRejected(t *testing.T) {
	directory, _, sourceCommit, previousCommit, _ := setupNativeRefreshLinkCandidateFixture(t)
	declared := []string{"darwin_arm64", "ios_arm64"}
	ubuntuCandidate, err := nativeRefreshCandidateIdentityAt(directory, sourceCommit, previousCommit, declared)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate Apple independently observing a moved go tip (and therefore a
	// different previous_go_commit / staged candidate identity) between jobs.
	driftedAppleCandidate := ubuntuCandidate
	driftedAppleCandidate.PreviousGoCommit = strings.Repeat("d", 40)
	driftedAppleCandidate.StagedTreeOID = strings.Repeat("e", 40)
	driftedAppleDigest, err := nativeRefreshCandidateDigest(driftedAppleCandidate)
	if err != nil {
		t.Fatal(err)
	}
	if driftedAppleDigest == ubuntuCandidate.CandidateSHA256 {
		t.Fatal("test setup did not produce a distinct drifted candidate")
	}
	driftedAppleCandidate.CandidateSHA256 = driftedAppleDigest

	reports := t.TempDir()
	// Ubuntu reports three targets for the initially frozen candidate.
	writeLinkReportsForCandidateSHA(t, reports, ubuntuCandidate.CandidateSHA256)
	// Apple reports its two targets for the independently drifted candidate.
	for _, target := range []string{"darwin_arm64", "ios_arm64"} {
		path := filepath.Join(reports, "link-"+target+".json")
		report, err := readNativeLinkReport(path)
		if err != nil {
			t.Fatal(err)
		}
		report.CandidateSHA256 = driftedAppleDigest
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, path, string(append(raw, '\n')))
	}
	// The dry-run report check (same validator used by --dry-run
	// --link-report-dir in the Apple job) requires all five reports to name
	// the one frozen candidate; mixed Ubuntu/Apple results cannot all succeed.
	err = validateDeclaredNativeRefreshLinkReports(reports, directory, sourceCommit, previousCommit, declared)
	requireNativeRefreshError(t, err, "darwin_arm64", "belongs to candidate", ubuntuCandidate.CandidateSHA256)
}

func TestPublishedArchiveTagIsAtomicWithFinalGoUpdate(t *testing.T) {
	t.Run("success creates archive and advances go together", func(t *testing.T) {
		work, oldTip, finalTip := setupAtomicPublishRemote(t)
		tag := archivePreviousTagName("go", oldTip)
		if err := pushPublishedTreeWithArchiveAfterValidation(work, "go", oldTip, tag, nil); err != nil {
			t.Fatalf("successful atomic archive+branch update failed: %v", err)
		}
		if got, err := remoteBranchTip(work, "go"); err != nil || got != finalTip {
			t.Fatalf("go tip = %q, err=%v, want %s", got, err, finalTip)
		}
		if got, err := remoteTagTip(work, tag); err != nil || got != oldTip {
			t.Fatalf("archive tag = %q, err=%v, want old tip %s", got, err, oldTip)
		}
	})
	t.Run("validation failure creates neither ref", func(t *testing.T) {
		work, oldTip, _ := setupAtomicPublishRemote(t)
		tag := archivePreviousTagName("go", oldTip)
		canceled := errors.New("simulated final validation failure")
		err := pushPublishedTreeWithArchiveAfterValidation(work, "go", oldTip, tag, func() error { return canceled })
		if !errors.Is(err, canceled) {
			t.Fatalf("validation error = %v, want cancellation", err)
		}
		if got, err := remoteBranchTip(work, "go"); err != nil || got != oldTip {
			t.Fatalf("failed final validation moved go tip: got %q err=%v want %s", got, err, oldTip)
		}
		if got, err := remoteTagTip(work, tag); err != nil || got != "" {
			t.Fatalf("failed final validation created archive tag %q (err=%v)", got, err)
		}
	})
	t.Run("go lease race creates neither ref", func(t *testing.T) {
		work, oldTip, _ := setupAtomicPublishRemote(t)
		tag := archivePreviousTagName("go", oldTip)
		remote := strings.TrimSpace(runCommandOutput(work, "git", "remote", "get-url", "origin"))
		competitor := filepath.Join(t.TempDir(), "archive-race-competitor")
		if err := runTestCommand(filepath.Dir(competitor), "git", "clone", remote, competitor); err != nil {
			t.Fatal(err)
		}
		if err := runTestCommand(competitor, "git", "checkout", "-B", "go", "origin/go"); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"git", "config", "user.name", "other-writer"},
			{"git", "config", "user.email", "other-writer@example.invalid"},
		} {
			if err := runTestCommand(competitor, args...); err != nil {
				t.Fatal(err)
			}
		}
		writeTestFile(t, filepath.Join(competitor, "race.txt"), "another writer moved go\n")
		if err := runTestCommand(competitor, "git", "add", "-f", "-A"); err != nil {
			t.Fatal(err)
		}
		if err := runTestCommand(competitor, "git", "commit", "-m", "competing official update"); err != nil {
			t.Fatal(err)
		}
		otherTip := strings.TrimSpace(runCommandOutput(competitor, "git", "rev-parse", "HEAD"))
		if err := runTestCommand(competitor, "git", "push", "origin", "HEAD:refs/heads/go"); err != nil {
			t.Fatal(err)
		}
		err := pushPublishedTreeWithArchiveAfterValidation(work, "go", oldTip, tag, nil)
		if err == nil || !strings.Contains(err.Error(), "published tip changed") {
			t.Fatalf("expected lease refusal, got %v", err)
		}
		if got, err := remoteBranchTip(work, "go"); err != nil || got != otherTip {
			t.Fatalf("lease race changed competitor tip: got %q err=%v want %s", got, err, otherTip)
		}
		if got, err := remoteTagTip(work, tag); err != nil || got != "" {
			t.Fatalf("lease race left archive tag %q (err=%v)", got, err)
		}
	})
}

func TestDisposableStagingRefIsCleanedAfterBodyErrorAndSuccess(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		bodyErr error
	}{
		{name: "error path", bodyErr: errors.New("simulated validation or generation failure")},
		{name: "success path"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			work, _, _ := setupAtomicPublishRemote(t)
			branch := "publish-staging-cleanup-" + strings.ReplaceAll(testCase.name, " ", "-")
			bodyErr, cleanupErr := withPublishedStagingRef(work, work, branch, func() error {
				tip, err := remoteBranchTip(work, branch)
				if err != nil {
					return err
				}
				if tip == "" {
					return errors.New("body did not observe the pushed staging ref")
				}
				return testCase.bodyErr
			})
			if cleanupErr != nil {
				t.Fatalf("staging ref cleanup failed: %v", cleanupErr)
			}
			if testCase.bodyErr != nil && !errors.Is(bodyErr, testCase.bodyErr) {
				t.Fatalf("body error not preserved: got %v want wrapping %v", bodyErr, testCase.bodyErr)
			}
			if testCase.bodyErr == nil && bodyErr != nil {
				t.Fatalf("successful staged body rejected: %v", bodyErr)
			}
			tip, err := remoteBranchTip(work, branch)
			if err != nil {
				t.Fatal(err)
			}
			if tip != "" {
				t.Fatalf("staging ref %s survived after body returned: %s", branch, tip)
			}
		})
	}
}

func TestSuccessfulPublicationReportsCleanupPendingWithoutFailing(t *testing.T) {
	publishedCommit := strings.Repeat("a", 40)
	const pendingBranch = "publish-staging-cleanup-pending"
	const archiveTag = "archive/go-previous-0123456789ab"
	summaryPath := filepath.Join(t.TempDir(), "step-summary.md")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryPath)
	cleanupErr := errors.New("remote helper denied ref deletion after 3 attempts")
	err := finishStagingPublication("go", publishedCommit, archiveTag, pendingBranch, nil, cleanupErr)
	if err != nil {
		t.Fatalf("published go/archive with only staging cleanup failure must be a non-fatal status, got error: %v", err)
	}
	summary, readErr := os.ReadFile(summaryPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	for _, required := range []string{
		"Published with staging cleanup pending",
		publishedCommit,
		"refs/heads/" + pendingBranch,
		archiveTag,
		"published successfully",
		"Do not retry the publication as unpublished",
	} {
		if !strings.Contains(string(summary), required) {
			t.Errorf("cleanup-pending summary missing %q:\n%s", required, summary)
		}
	}
}

func TestFailedPublicationCleanupPendingIsStillFatalAndSpecific(t *testing.T) {
	t.Setenv("GITHUB_STEP_SUMMARY", filepath.Join(t.TempDir(), "step-summary.md"))
	bodyErr := errors.New("simulated final push lease failure")
	cleanupErr := errors.New("staging deletion denied")
	err := finishStagingPublication("go", "", "", "publish-staging-failed-run", bodyErr, cleanupErr)
	if err == nil {
		t.Fatal("unpublished failure with pending cleanup must remain fatal")
	}
	for _, want := range []error{bodyErr, cleanupErr} {
		if !errors.Is(err, want) {
			t.Errorf("combined failure does not preserve %v: %v", want, err)
		}
	}
	if !strings.Contains(err.Error(), "failed before a confirmed update") || !strings.Contains(err.Error(), "refs/heads/publish-staging-failed-run") {
		t.Errorf("combined failure lacks not-published/staging context: %v", err)
	}
}

func TestPublisherErrorReturnPathKeepsDeferredStagingCleanup(t *testing.T) {
	raw, err := os.ReadFile("cmd_publish.go")
	if err != nil {
		t.Fatal(err)
	}
	source := string(raw)
	start := strings.Index(source, "func publish() error {")
	end := strings.Index(source, "\n// parsePublishTargets")
	if start < 0 || end < start {
		t.Fatal("cannot locate publish implementation")
	}
	body := source[start:end]
	if strings.Contains(body, "log.Fatal(") || strings.Contains(body, "log.Fatalf(") {
		t.Error("publish failure paths must return errors so deferred staging-ref cleanup runs, not call log.Fatal/os.Exit")
	}
	if !strings.Contains(body, "withPublishedStagingRef(") {
		t.Error("publish does not guard the disposable staging ref with the error-returning cleanup helper")
	}
	if !strings.Contains(body, "pushPublishedTreeWithArchiveAfterValidation(") {
		t.Error("publish does not use the atomic archive+go final push")
	}
}

func realGoBinary(t *testing.T) string {
	t.Helper()
	name := "go"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if root := runtime.GOROOT(); root != "" {
		candidate := filepath.Join(root, "bin", name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	if candidate, err := exec.LookPath(name); err == nil {
		return candidate
	}
	t.Skip("real Go toolchain executable is unavailable for regression test")
	return ""
}

func environmentWithOverrides(overrides ...string) []string {
	keys := make(map[string]bool, len(overrides))
	for _, entry := range overrides {
		if at := strings.IndexByte(entry, '='); at >= 0 {
			key := entry[:at]
			if runtime.GOOS == "windows" {
				key = strings.ToUpper(key)
			}
			keys[key] = true
		}
	}
	environment := make([]string, 0, len(overrides)+len(os.Environ()))
	for _, entry := range os.Environ() {
		key := entry
		if at := strings.IndexByte(entry, '='); at >= 0 {
			key = entry[:at]
		}
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		if !keys[key] {
			environment = append(environment, entry)
		}
	}
	return append(environment, overrides...)
}

func TestRealGoModEditReplaceAndGoListSupportCandidatePathWithSpaces(t *testing.T) {
	goBinary := realGoBinary(t)
	work := t.TempDir()
	candidate := filepath.Join(work, "candidate with spaces")
	writeTestFile(t, filepath.Join(candidate, "go.mod"), "module github.com/sagernet/cronet-go\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(candidate, "cronet.go"), "package cronet\n")
	targetDirectory := filepath.Join(candidate, "lib", "ios_arm64")
	writeTestFile(t, filepath.Join(targetDirectory, "go.mod"), "module github.com/sagernet/cronet-go/lib/ios_arm64\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(targetDirectory, "ios.go"), "package ios_arm64\n")

	const baseGoMod = `module e07-link-smoke

go 1.25.0

require (
	github.com/sagernet/cronet-go v0.0.0
	github.com/sagernet/cronet-go/lib/ios_arm64 v0.0.0
)
`
	const smokeMain = `package main

import (
	_ "github.com/sagernet/cronet-go"
	_ "github.com/sagernet/cronet-go/lib/ios_arm64"
)

func main() {}
`
	smoke := filepath.Join(work, "smoke module with spaces")
	writeTestFile(t, filepath.Join(smoke, "go.mod"), baseGoMod)
	writeTestFile(t, filepath.Join(smoke, "main.go"), smokeMain)
	environment := environmentWithOverrides(
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"GOPROXY=off",
		"GOSUMDB=off",
		"CGO_ENABLED=0",
	)
	runGo := func(directory string, args ...string) ([]byte, error) {
		command := exec.Command(goBinary, args...)
		command.Dir = directory
		command.Env = environment
		return command.CombinedOutput()
	}
	for _, replacement := range []string{
		"github.com/sagernet/cronet-go=" + candidate,
		"github.com/sagernet/cronet-go/lib/ios_arm64=" + targetDirectory,
	} {
		if output, err := runGo(smoke, "mod", "edit", "-replace="+replacement); err != nil {
			t.Fatalf("real go mod edit rejected a spaced replacement path: %v\n%s", err, output)
		}
	}
	goModRaw, err := os.ReadFile(filepath.Join(smoke, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(goModRaw), strconv.Quote(candidate)) {
		t.Errorf("real go mod edit did not quote the spaced candidate path:\n%s", goModRaw)
	}
	output, err := runGo(smoke, "list", "-mod=mod", "-deps", "-json", ".")
	if err != nil {
		t.Fatalf("real go list rejected the module with spaced replace paths: %v\n%s", err, output)
	}
	for _, required := range []string{
		`"ImportPath": "e07-link-smoke"`,
		`"ImportPath": "github.com/sagernet/cronet-go"`,
		`"ImportPath": "github.com/sagernet/cronet-go/lib/ios_arm64"`,
	} {
		if !strings.Contains(string(output), required) {
			t.Errorf("real go list output missing %s:\n%s", required, output)
		}
	}

	// Negative control: the old raw go.mod form is actually rejected by the
	// same real Go tool when the candidate path contains spaces.
	bad := filepath.Join(work, "legacy raw replace")
	writeTestFile(t, filepath.Join(bad, "go.mod"), strings.Replace(baseGoMod, ")\n", ")\n\nreplace github.com/sagernet/cronet-go => "+candidate+"\n", 1))
	writeTestFile(t, filepath.Join(bad, "main.go"), smokeMain)
	output, err = runGo(bad, "list", "-mod=mod", "-deps", "-json", ".")
	if err == nil || !strings.Contains(string(output), "usage: replace") {
		t.Errorf("legacy unquoted replace should fail with real Go usage error, err=%v output:\n%s", err, output)
	}
}

func TestQuotedCCWithSpacesPassesRealCgoBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this Windows host has no GNU cgo-compatible C compiler; real quoted-CC build test runs on Unix CI")
	}
	goBinary := realGoBinary(t)
	compiler := ""
	for _, name := range []string{"gcc", "cc", "clang"} {
		if found, err := exec.LookPath(name); err == nil {
			compiler = found
			break
		}
	}
	if compiler == "" {
		t.Skip("no host C compiler available for real cgo quoted-CC build")
	}
	work := t.TempDir()
	compilerDirectory := filepath.Join(work, "Xcode 27.app", "Contents", "Developer", "usr", "bin")
	if err := os.MkdirAll(compilerDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	spacedCompiler := filepath.Join(compilerDirectory, filepath.Base(compiler))
	if err := os.Symlink(compiler, spacedCompiler); err != nil {
		t.Skipf("cannot create a symlink to the host C compiler: %v", err)
	}
	module := filepath.Join(work, "cgo module with spaces")
	writeTestFile(t, filepath.Join(module, "go.mod"), "module e07-cgo-quote-probe\n\ngo 1.25.0\n")
	writeTestFile(t, filepath.Join(module, "main.go"), `package main

/*
int e07_link_probe(void) { return 42; }
*/
import "C"

func main() {
	_ = C.e07_link_probe()
}
`)
	pathWithCompiler := filepath.Dir(compiler) + string(os.PathListSeparator) + os.Getenv("PATH")
	baseEnvironment := []string{
		"CGO_ENABLED=1",
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"GOFLAGS=",
		"PATH=" + pathWithCompiler,
	}
	build := func(outputName, cc string) ([]byte, error) {
		command := exec.Command(goBinary, "build", "-o", outputName, ".")
		command.Dir = module
		command.Env = environmentWithOverrides(append(baseEnvironment, "CC="+cc)...)
		return command.CombinedOutput()
	}
	quotedCC := "'" + spacedCompiler + "'"
	if output, err := build("probe.exe", quotedCC); err != nil {
		t.Fatalf("real cgo build with Go-quoted CC path containing spaces failed: %v\n%s", err, output)
	}
	output, err := build("probe-unquoted.exe", spacedCompiler)
	if err == nil {
		t.Fatalf("negative control: unquoted CC path containing spaces unexpectedly built:\n%s", output)
	}
}

func TestIOSLinkScriptWritesSuccessReportOnlyAfterFinalLinkSucceeds(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-tool simulation requires a Unix-like bash; the real iphoneos link must be run on macOS")
	}
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "ci", "check-native-link.sh"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_REAL_GO", realGoBinary(t))
	work := t.TempDir()
	fakeBin := filepath.Join(work, "bin")
	t.Setenv("FAKE_IOS_SDK_PATH", filepath.Join(work, "iPhoneOS.sdk"))
	if err := os.MkdirAll(filepath.Join(os.Getenv("FAKE_IOS_SDK_PATH"), "usr", "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	const fakeGo = `#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = "mod" ] && [ "${2:-}" = "edit" ]; then
  exec "$FAKE_REAL_GO" "$@"
fi
if [ "${1:-}" = "build" ]; then
  if [ -n "${FAKE_GO_BUILD_ENV_FILE:-}" ]; then
    printf 'GOOS=%s\nGOARCH=%s\nCC=%s\nCGO_CFLAGS=%s\nCGO_CPPFLAGS=%s\nCGO_CXXFLAGS=%s\nCGO_LDFLAGS=%s\nSDKROOT=%s\n' \
      "${GOOS:-}" "${GOARCH:-}" "${CC:-}" "${CGO_CFLAGS:-}" "${CGO_CPPFLAGS:-}" "${CGO_CXXFLAGS:-}" "${CGO_LDFLAGS:-}" "${SDKROOT:-}" > "$FAKE_GO_BUILD_ENV_FILE"
  fi
  out=""
  shift
  while [ "$#" -gt 0 ]; do
    if [ "$1" = "-o" ]; then shift; out="$1"; fi
    shift
  done
  [ -n "$out" ] || { echo "fake-go: missing -o" >&2; exit 2; }
  printf 'fake c archive\n' > "$out"
  printf 'extern void e07CronetLinkProbe(void);\n' > "${out%.a}.h"
  exit 0
fi
if [ "${1:-}" = "list" ]; then
  printf '{"ImportPath":"fake/ios","CgoLDFLAGS":["-framework","Foundation","-lresolv","%s","%s"]}\n' "$FAKE_CGO_SPACED_FLAG" "$FAKE_CGO_NATIVE_ARCHIVE"
  exit 0
fi
echo "fake-go: unexpected arguments: $*" >&2
exit 2
`
	const fakeXcrun = `#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = "--sdk" ] && [ "${2:-}" = "iphoneos" ] && [ "${3:-}" = "--show-sdk-path" ]; then
  printf '%s\n' "$FAKE_IOS_SDK_PATH"
  exit 0
fi
if [ "${1:-}" = "--sdk" ] && [ "${2:-}" = "iphoneos" ] && [ "${3:-}" = "-f" ] && [ "${4:-}" = "clang" ]; then
  printf '%s\n' "$FAKE_IOS_CLANG"
  exit 0
fi
echo "fake-xcrun: unexpected arguments: $*" >&2
exit 2
`
	const fakeClang = `#!/usr/bin/env bash
set -euo pipefail
if [ -n "${FAKE_IOS_LINK_ARGS_FILE:-}" ]; then printf '%s\n' "$@" > "$FAKE_IOS_LINK_ARGS_FILE"; fi
  if [ "${FAKE_IOS_LINK_FAILURE:-}" = "undefined-symbol" ]; then
    echo "Undefined symbols for architecture arm64:" >&2
    echo '  "_Cronet_Engine_Create", referenced from e07CronetLinkProbe' >&2
    exit 1
  fi
  out=""
  while [ "$#" -gt 0 ]; do
    if [ "$1" = "-o" ]; then shift; out="$1"; fi
    shift
  done
  test -n "$out" || exit 2
  printf 'fake linked iphoneos executable\n' > "$out"
  chmod +x "$out"
  exit 0
`
	for name, contents := range map[string]string{"go": fakeGo, "xcrun": fakeXcrun, "iphoneos-clang": fakeClang} {
		path := filepath.Join(fakeBin, name)
		if err := os.MkdirAll(fakeBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	candidate := filepath.Join(work, "candidate with spaces")
	if err := os.MkdirAll(filepath.Join(candidate, "lib", "ios_arm64"), 0o755); err != nil {
		t.Fatal(err)
	}
	nativeArchive := filepath.Join(candidate, "lib", "ios_arm64", "libcronet.a")
	if err := os.WriteFile(nativeArchive, []byte("fake native archive\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resolvedNativeArchive, err := filepath.EvalSymlinks(nativeArchive)
	if err != nil {
		t.Fatal(err)
	}
	iosClang := filepath.Join(fakeBin, "iphoneos-clang")
	spacedCgoFlag := "-Wl,-rpath," + filepath.Join(work, "cgo path with spaces", "lib")
	t.Setenv("FAKE_IOS_CLANG", iosClang)
	t.Setenv("FAKE_CGO_SPACED_FLAG", spacedCgoFlag)
	t.Setenv("FAKE_CGO_NATIVE_ARCHIVE", resolvedNativeArchive)
	identity := filepath.Join(work, "candidate-identity.json")
	candidateSHA := strings.Repeat("c", 64)
	if err := os.WriteFile(identity, []byte(`{"candidate_sha256":"`+candidateSHA+`"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(reports string, extraEnv ...string) ([]byte, error) {
		command := exec.Command("bash", scriptPath, "ios_arm64", "ios", "arm64", "ios-c-archive")
		command.Env = append(os.Environ(),
			"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"GOTOOLCHAIN=local",
			"NATIVE_CANDIDATE_DIR="+candidate,
			"NATIVE_CANDIDATE_IDENTITY_FILE="+identity,
			"NATIVE_LINK_REPORT_DIR="+reports,
		)
		command.Env = append(command.Env, extraEnv...)
		return command.CombinedOutput()
	}
	t.Run("undefined native symbol fails and leaves no success report", func(t *testing.T) {
		reports := filepath.Join(work, "reports-failed")
		argsFile := filepath.Join(work, "link-args-failed.txt")
		buildEnvFile := filepath.Join(work, "go-build-env-failed.txt")
		output, err := run(reports,
			"FAKE_IOS_LINK_FAILURE=undefined-symbol",
			"FAKE_IOS_LINK_ARGS_FILE="+argsFile,
			"FAKE_GO_BUILD_ENV_FILE="+buildEnvFile,
		)
		if err == nil {
			t.Fatalf("missing native symbol was accepted:\n%s", output)
		}
		if !strings.Contains(string(output), "Undefined symbols") {
			t.Errorf("simulated linker failure was not reached/reported:\n%s", output)
		}
		if _, err := os.Stat(filepath.Join(reports, "link-ios_arm64.json")); !os.IsNotExist(err) {
			t.Fatalf("failed final iOS link produced a success report (stat err=%v)", err)
		}
		args, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		argsText := string(args)
		sdkPath := os.Getenv("FAKE_IOS_SDK_PATH")
		expectedTargetFlags := `-target arm64-apple-ios15.0 -miphoneos-version-min=15.0 -isysroot "` + sdkPath + `"`
		buildEnv, err := os.ReadFile(buildEnvFile)
		if err != nil {
			t.Fatalf("go build environment was not passed to the archive build: %v", err)
		}
		for _, required := range []string{
			"GOOS=ios\n",
			"GOARCH=arm64\n",
			"CC='" + iosClang + "'\n",
			"CGO_CFLAGS=" + expectedTargetFlags + "\n",
			"CGO_CPPFLAGS=" + expectedTargetFlags + "\n",
			"CGO_CXXFLAGS=" + expectedTargetFlags + "\n",
			"CGO_LDFLAGS=" + expectedTargetFlags + "\n",
			"SDKROOT=" + sdkPath + "\n",
		} {
			if !strings.Contains(string(buildEnv), required) {
				t.Errorf("go build did not receive iPhoneOS target environment %q:\n%s", required, buildEnv)
			}
		}
		for _, required := range []string{
			"-target\narm64-apple-ios15.0\n",
			"-miphoneos-version-min=15.0\n",
			"-Wl,-undefined,error\n",
			"-isysroot\n" + sdkPath + "\n",
			"-framework\nFoundation\n",
			"-lresolv\n",
			spacedCgoFlag + "\n",
			resolvedNativeArchive + "\n",
		} {
			if !strings.Contains(argsText, required) {
				t.Errorf("final clang arguments missing %q:\n%s", required, argsText)
			}
		}
		if !strings.Contains(argsText, "smoke-consumer\n") || !strings.Contains(argsText, "consumer.c\n") || !strings.Contains(argsText, "smoke.a\n") {
			t.Errorf("final clang command did not consume generated archive + C consumer:\n%s", argsText)
		}
	})
	t.Run("successful final iphoneos link writes bound report", func(t *testing.T) {
		reports := filepath.Join(work, "reports-success")
		output, err := run(reports)
		if err != nil {
			t.Fatalf("successful simulated final link rejected: %v\n%s", err, output)
		}
		report, err := readNativeLinkReport(filepath.Join(reports, "link-ios_arm64.json"))
		if err != nil {
			t.Fatal(err)
		}
		if report.Status != "linked" || report.Target != "ios_arm64" || report.Mode != "ios-c-archive" || report.CandidateSHA256 != candidateSHA {
			t.Errorf("unexpected report after successful final link: %+v", report)
		}
	})
}
