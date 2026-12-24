package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const nativeLinkReportSchemaVersion = 1
const nativeCandidateIdentityFileName = "candidate-identity.json"

type nativeCandidateIdentity struct {
	SchemaVersion      int               `json:"schema_version"`
	SourceCommit       string            `json:"source_commit"`
	SourceSHA256       string            `json:"source_sha256"`
	RecipeSHA256       string            `json:"recipe_sha256"`
	RetainedTreeSHA256 string            `json:"retained_tree_sha256"`
	NativePayloads     map[string]string `json:"native_payloads"`
	CandidateSHA256    string            `json:"candidate_sha256"`
}

// nativeCandidateIdentity pins both the candidate root/workflow and the exact
// retained native payload generation. It is computed from Git trees, so the
// Ubuntu and macOS validation jobs and the final writer can independently agree
// without sharing a mutable candidate directory.
func nativeCandidateIdentityAt(directory, sourceRef, previousRef string) (nativeCandidateIdentity, error) {
	source, err := staticNativeIdentityAt(directory, sourceRef)
	if err != nil {
		return nativeCandidateIdentity{}, err
	}
	commit, err := gitNativeIdentityOutput(directory, "rev-parse", sourceRef+"^{commit}")
	if err != nil {
		return nativeCandidateIdentity{}, err
	}
	identity := nativeCandidateIdentity{
		SchemaVersion:  nativeLinkReportSchemaVersion,
		SourceCommit:   strings.TrimSpace(string(commit)),
		SourceSHA256:   source.SourceSHA256,
		RecipeSHA256:   source.RecipeSHA256,
		NativePayloads: make(map[string]string, len(controlledPublishTargets)),
	}
	retained, err := gitNativeIdentityOutput(directory, "ls-tree", "-r", "-z", previousRef, "--", "lib", "include", "include_cgo.go", "all")
	if err != nil {
		return nativeCandidateIdentity{}, fmt.Errorf("read retained link tree at %s: %w", previousRef, err)
	}
	retainedDigest := sha256.Sum256(retained)
	identity.RetainedTreeSHA256 = hex.EncodeToString(retainedDigest[:])
	for _, target := range controlledPublishTargets {
		payload, err := gitBlobAtRef(directory, previousRef, controlledNativeFiles[target])
		if err != nil {
			return nativeCandidateIdentity{}, fmt.Errorf("read retained %s payload: %w", target, err)
		}
		digest := sha256.Sum256(payload)
		identity.NativePayloads[target] = hex.EncodeToString(digest[:])
	}
	digest, err := nativeCandidateDigest(identity)
	if err != nil {
		return nativeCandidateIdentity{}, err
	}
	identity.CandidateSHA256 = digest
	return identity, nil
}

func nativeCandidateDigest(identity nativeCandidateIdentity) (string, error) {
	identity.CandidateSHA256 = ""
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func writeNativeCandidateIdentity(path, directory, sourceRef, previousRef string) error {
	identity, err := nativeCandidateIdentityAt(directory, sourceRef, previousRef)
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

type nativeLinkReport struct {
	SchemaVersion   int    `json:"schema_version"`
	Target          string `json:"target"`
	GOOS            string `json:"goos"`
	GOARCH          string `json:"goarch"`
	Mode            string `json:"mode"`
	CandidateSHA256 string `json:"candidate_sha256"`
	Status          string `json:"status"`
}

type expectedNativeLinkReport struct {
	GOOS   string
	GOARCH string
	Mode   string
}

var expectedNativeLinkReports = map[string]expectedNativeLinkReport{
	"android_arm64": {GOOS: "android", GOARCH: "arm64", Mode: "test"},
	"android_amd64": {GOOS: "android", GOARCH: "amd64", Mode: "test"},
	"windows_amd64": {GOOS: "windows", GOARCH: "amd64", Mode: "test"},
	"darwin_arm64":  {GOOS: "darwin", GOARCH: "arm64", Mode: "test"},
	"ios_arm64":     {GOOS: "ios", GOARCH: "arm64", Mode: "ios-c-archive"},
}

func readNativeLinkReport(path string) (nativeLinkReport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nativeLinkReport{}, err
	}
	var report nativeLinkReport
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		return nativeLinkReport{}, err
	}
	return report, nil
}

// validateGoOnlyLinkReports is the final, fail-closed publication gate. Every
// go-only target must have a real link report from the same candidate; a
// missing receipt, a skipped/failed target or a report for another candidate
// blocks the caller before any staging branch, tag, or final go update.
func validateGoOnlyLinkReports(reportDirectory, directory, sourceRef, previousRef string) error {
	if strings.TrimSpace(reportDirectory) == "" {
		return fmt.Errorf("go-only publish requires --link-report-dir from all five successful link checks")
	}
	expected, err := nativeCandidateIdentityAt(directory, sourceRef, previousRef)
	if err != nil {
		return err
	}
	return validateNativeLinkReportSet(reportDirectory, expected.CandidateSHA256)
}

func validateNativeLinkReportSet(reportDirectory, expectedCandidateSHA256 string) error {
	entries, err := os.ReadDir(reportDirectory)
	if err != nil {
		return fmt.Errorf("read native link reports: %w", err)
	}
	allowedFiles := map[string]bool{nativeCandidateIdentityFileName: true}
	for _, target := range controlledPublishTargets {
		allowedFiles["link-"+target+".json"] = true
	}
	for _, entry := range entries {
		if !entry.IsDir() && !allowedFiles[entry.Name()] {
			return fmt.Errorf("unexpected native link report file %q", entry.Name())
		}
	}
	for _, target := range controlledPublishTargets {
		want := expectedNativeLinkReports[target]
		path := filepath.Join(reportDirectory, "link-"+target+".json")
		report, err := readNativeLinkReport(path)
		if err != nil {
			return fmt.Errorf("native link report for %s is missing or unreadable: %w", target, err)
		}
		if report.SchemaVersion != nativeLinkReportSchemaVersion {
			return fmt.Errorf("link report for %s has unsupported schema_version %d", target, report.SchemaVersion)
		}
		if report.Target != target {
			return fmt.Errorf("link report target %q does not match %q", report.Target, target)
		}
		if report.GOOS != want.GOOS || report.GOARCH != want.GOARCH || report.Mode != want.Mode {
			return fmt.Errorf("link report for %s is %s/%s/%s, want %s/%s/%s", target, report.GOOS, report.GOARCH, report.Mode, want.GOOS, want.GOARCH, want.Mode)
		}
		if report.Status != "linked" {
			return fmt.Errorf("link report for %s is not successful: %q", target, report.Status)
		}
		if !strings.EqualFold(report.CandidateSHA256, expectedCandidateSHA256) {
			return fmt.Errorf("link report for %s belongs to candidate %s, want %s", target, report.CandidateSHA256, expectedCandidateSHA256)
		}
	}
	return nil
}
