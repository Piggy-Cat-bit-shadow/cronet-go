package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestLinkReports(t *testing.T, directory string, identity nativeCandidateIdentity) {
	t.Helper()
	for target, expected := range expectedNativeLinkReports {
		report := nativeLinkReport{
			SchemaVersion:   nativeLinkReportSchemaVersion,
			Target:          target,
			GOOS:            expected.GOOS,
			GOARCH:          expected.GOARCH,
			Mode:            expected.Mode,
			CandidateSHA256: identity.CandidateSHA256,
			Status:          "linked",
		}
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(directory, "link-"+target+".json"), string(append(raw, '\n')))
	}
}

func TestNativeCandidateIdentityBindsCommitRecipeAndAllPayloads(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	commitGoOnlyTestChange(t, directory, "naive_conn.go", "candidate-identity-test\n")
	identity, err := nativeCandidateIdentityAt(directory, "HEAD", "go")
	if err != nil {
		t.Fatal(err)
	}
	if identity.SchemaVersion != nativeLinkReportSchemaVersion || !hexDigest(identity.CandidateSHA256) {
		t.Fatalf("invalid candidate identity: %+v", identity)
	}
	if len(identity.NativePayloads) != len(controlledPublishTargets) {
		t.Fatalf("candidate identity carries %d native payloads, want %d", len(identity.NativePayloads), len(controlledPublishTargets))
	}
	for _, target := range controlledPublishTargets {
		if !hexDigest(identity.NativePayloads[target]) {
			t.Errorf("candidate identity payload digest for %s = %q", target, identity.NativePayloads[target])
		}
	}
	again, err := nativeCandidateIdentityAt(directory, "HEAD", "go")
	if err != nil {
		t.Fatal(err)
	}
	if again.CandidateSHA256 != identity.CandidateSHA256 {
		t.Fatal("candidate identity is not deterministic")
	}
	commitGoOnlyTestChange(t, directory, "naive_conn.go", "different candidate root\n")
	changed, err := nativeCandidateIdentityAt(directory, "HEAD", "go")
	if err != nil {
		t.Fatal(err)
	}
	if changed.CandidateSHA256 == identity.CandidateSHA256 {
		t.Fatal("different candidate commit was accepted under the same identity")
	}
}

func TestGoOnlyLinkReportsRequireEveryTargetAndExactCandidate(t *testing.T) {
	setup := func(t *testing.T) (string, string, nativeCandidateIdentity) {
		t.Helper()
		directory := setupPreviousRefRestoreFixture(t)
		commitGoOnlyTestChange(t, directory, "naive_conn.go", "link-report-gate\n")
		identity, err := nativeCandidateIdentityAt(directory, "HEAD", "go")
		if err != nil {
			t.Fatal(err)
		}
		reports := t.TempDir()
		writeTestLinkReports(t, reports, identity)
		writeTestFile(t, filepath.Join(reports, nativeCandidateIdentityFileName), "{\"candidate_sha256\":\""+identity.CandidateSHA256+"\"}\n")
		return directory, reports, identity
	}
	t.Run("complete five reports pass", func(t *testing.T) {
		directory, reports, _ := setup(t)
		if err := validateGoOnlyLinkReports(reports, directory, "HEAD", "go"); err != nil {
			t.Fatalf("complete reports rejected: %v", err)
		}
	})
	t.Run("missing Apple report blocks publish", func(t *testing.T) {
		directory, reports, _ := setup(t)
		if err := os.Remove(filepath.Join(reports, "link-ios_arm64.json")); err != nil {
			t.Fatal(err)
		}
		err := validateGoOnlyLinkReports(reports, directory, "HEAD", "go")
		if err == nil || !strings.Contains(err.Error(), "ios_arm64") || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("missing iOS report was not rejected: %v", err)
		}
	})
	t.Run("failed target report blocks publish", func(t *testing.T) {
		directory, reports, _ := setup(t)
		path := filepath.Join(reports, "link-android_arm64.json")
		report, err := readNativeLinkReport(path)
		if err != nil {
			t.Fatal(err)
		}
		report.Status = "failed"
		raw, _ := json.Marshal(report)
		writeTestFile(t, path, string(append(raw, '\n')))
		if err := validateGoOnlyLinkReports(reports, directory, "HEAD", "go"); err == nil || !strings.Contains(err.Error(), "not successful") {
			t.Fatalf("failed target report was not rejected: %v", err)
		}
	})
	t.Run("report from another candidate blocks publish", func(t *testing.T) {
		directory, reports, _ := setup(t)
		path := filepath.Join(reports, "link-darwin_arm64.json")
		report, err := readNativeLinkReport(path)
		if err != nil {
			t.Fatal(err)
		}
		report.CandidateSHA256 = strings.Repeat("00", 32)
		raw, _ := json.Marshal(report)
		writeTestFile(t, path, string(append(raw, '\n')))
		if err := validateGoOnlyLinkReports(reports, directory, "HEAD", "go"); err == nil || !strings.Contains(err.Error(), "belongs to candidate") {
			t.Fatalf("report for another candidate was not rejected: %v", err)
		}
	})
	t.Run("wrong target mode blocks publish", func(t *testing.T) {
		directory, reports, _ := setup(t)
		path := filepath.Join(reports, "link-windows_amd64.json")
		report, err := readNativeLinkReport(path)
		if err != nil {
			t.Fatal(err)
		}
		report.Mode = "test-cgo"
		raw, _ := json.Marshal(report)
		writeTestFile(t, path, string(append(raw, '\n')))
		if err := validateGoOnlyLinkReports(reports, directory, "HEAD", "go"); err == nil || !strings.Contains(err.Error(), "want windows/amd64/test") {
			t.Fatalf("wrong target/mode was not rejected: %v", err)
		}
	})
	t.Run("missing report directory blocks publish", func(t *testing.T) {
		directory := setupPreviousRefRestoreFixture(t)
		if err := validateGoOnlyLinkReports("", directory, "HEAD", "go"); err == nil || !strings.Contains(err.Error(), "requires --link-report-dir") {
			t.Fatalf("empty report directory was not rejected: %v", err)
		}
	})
}

func TestNativeCandidateIdentityReceiptCanDriveLinkGate(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	commitGoOnlyTestChange(t, directory, "naive_conn.go", "identity receipt test\n")
	reports := t.TempDir()
	identityPath := filepath.Join(reports, nativeCandidateIdentityFileName)
	if err := writeNativeCandidateIdentity(identityPath, directory, "HEAD", "go"); err != nil {
		t.Fatal(err)
	}
	identity, err := nativeCandidateIdentityAt(directory, "HEAD", "go")
	if err != nil {
		t.Fatal(err)
	}
	writeTestLinkReports(t, reports, identity)
	if err := validateGoOnlyLinkReports(reports, directory, "HEAD", "go"); err != nil {
		t.Fatalf("receipt-backed complete reports rejected: %v", err)
	}
}
