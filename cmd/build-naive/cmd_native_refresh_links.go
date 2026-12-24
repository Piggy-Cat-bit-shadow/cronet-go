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

const nativeRefreshCandidateSchemaVersion = 1

// nativeRefreshCandidateIdentity binds every consumer link check to the exact
// proposed new-generation tree. Unlike the go-only candidate identity (which
// hashes the retained previous tree), this identity is computed after the five
// fresh artifacts and generation receipt have been staged, so the staged tree
// OID captures the actual payloads, headers, generated bindings, module files,
// and receipt that the final writer would publish.
type nativeRefreshCandidateIdentity struct {
	SchemaVersion               int               `json:"schema_version"`
	Mode                        string            `json:"mode"`
	SourceCommit                string            `json:"source_commit"`
	SourceSHA256                string            `json:"source_sha256"`
	RecipeSHA256                string            `json:"recipe_sha256"`
	PreviousGoCommit            string            `json:"previous_go_commit"`
	ProducerRunID               string            `json:"producer_run_id"`
	ProducerRunAttempt          int               `json:"producer_run_attempt"`
	DeclaredNativeChangeTargets []string          `json:"declared_native_change_targets"`
	StagedTreeOID               string            `json:"staged_tree_oid"`
	NativePayloads              map[string]string `json:"native_payloads"`
	CandidateSHA256             string            `json:"candidate_sha256"`
}

func nativeRefreshCandidateDigest(identity nativeRefreshCandidateIdentity) (string, error) {
	identity.CandidateSHA256 = ""
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func readStagedNativeGenerationReceipt(directory string) (nativeGenerationReceipt, error) {
	raw, err := readStagedRegularBlob(directory, nativeGenerationReceiptPath)
	if err != nil {
		return nativeGenerationReceipt{}, fmt.Errorf("read staged native generation receipt: %w", err)
	}
	var receipt nativeGenerationReceipt
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		return nativeGenerationReceipt{}, fmt.Errorf("decode staged native generation receipt: %w", err)
	}
	return receipt, nil
}

func nativeRefreshCandidateIdentityAt(directory, sourceCommit, previousGoCommit string, declared []string) (nativeRefreshCandidateIdentity, error) {
	canonical, err := canonicalNativeChangeTargets(declared)
	if err != nil {
		return nativeRefreshCandidateIdentity{}, err
	}
	if !hex40(sourceCommit) || !hex40(previousGoCommit) {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("candidate identity requires full source and previous commits, got %q and %q", sourceCommit, previousGoCommit)
	}
	source, err := staticNativeIdentityAt(directory, sourceCommit)
	if err != nil {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("read candidate source identity: %w", err)
	}
	receipt, err := readStagedNativeGenerationReceipt(directory)
	if err != nil {
		return nativeRefreshCandidateIdentity{}, err
	}
	if receipt.SchemaVersion != nativeGenerationReceiptSchemaVersion || receipt.Mode != nativeRefreshModeExplicit {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("staged native generation receipt has schema %d mode %q, want an explicit declared native refresh", receipt.SchemaVersion, receipt.Mode)
	}
	if receipt.SourceCommit != sourceCommit || receipt.PreviousGoCommit != previousGoCommit {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("staged receipt binds source %s previous %s, want %s/%s", receipt.SourceCommit, receipt.PreviousGoCommit, sourceCommit, previousGoCommit)
	}
	if strings.Join(receipt.DeclaredNativeChangeTargets, ",") != strings.Join(canonical, ",") {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("staged receipt declares native changes %q, want %q", strings.Join(receipt.DeclaredNativeChangeTargets, ","), strings.Join(canonical, ","))
	}
	if strings.TrimSpace(receipt.ProducerRunID) == "" || receipt.ProducerRunAttempt <= 0 {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("staged receipt has no valid producer run/attempt")
	}
	treeOIDRaw, err := gitNativeIdentityOutput(directory, "write-tree")
	if err != nil {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("computing staged candidate tree: %w", err)
	}
	treeOID := strings.TrimSpace(string(treeOIDRaw))
	if treeOID == "" {
		return nativeRefreshCandidateIdentity{}, fmt.Errorf("git write-tree returned no staged candidate tree OID")
	}
	payloads := make(map[string]string, len(controlledPublishTargets))
	seenPayloads := make(map[string]nativePayloadEvidence, len(controlledPublishTargets))
	for _, payload := range receipt.NativePayloads {
		if _, duplicate := seenPayloads[payload.Target]; duplicate {
			return nativeRefreshCandidateIdentity{}, fmt.Errorf("staged receipt contains duplicate native payload %s", payload.Target)
		}
		seenPayloads[payload.Target] = payload
	}
	for _, target := range controlledPublishTargets {
		payload, ok := seenPayloads[target]
		if !ok || !hexDigest(payload.SHA256) || payload.Bytes <= 0 {
			return nativeRefreshCandidateIdentity{}, fmt.Errorf("staged receipt lacks a valid native payload entry for %s", target)
		}
		payloads[target] = payload.SHA256
	}
	identity := nativeRefreshCandidateIdentity{
		SchemaVersion:               nativeRefreshCandidateSchemaVersion,
		Mode:                        nativeRefreshModeExplicit,
		SourceCommit:                sourceCommit,
		SourceSHA256:                source.SourceSHA256,
		RecipeSHA256:                source.RecipeSHA256,
		PreviousGoCommit:            previousGoCommit,
		ProducerRunID:               receipt.ProducerRunID,
		ProducerRunAttempt:          receipt.ProducerRunAttempt,
		DeclaredNativeChangeTargets: append([]string(nil), canonical...),
		StagedTreeOID:               treeOID,
		NativePayloads:              payloads,
	}
	digest, err := nativeRefreshCandidateDigest(identity)
	if err != nil {
		return nativeRefreshCandidateIdentity{}, err
	}
	identity.CandidateSHA256 = digest
	return identity, nil
}

func writeNativeRefreshCandidateIdentity(path, directory, sourceCommit, previousGoCommit string, declared []string) error {
	identity, err := nativeRefreshCandidateIdentityAt(directory, sourceCommit, previousGoCommit, declared)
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

// validateDeclaredNativeRefreshLinkReports is the publication-side gate for
// the new-generation path. It recomputes the candidate identity from the
// actual staged tree and requires all five successful link reports to name
// that exact identity. Missing/failed/mismatched reports block the writer
// before any commit, staging ref, tag, or go update.
func validateDeclaredNativeRefreshLinkReports(reportDirectory, directory, sourceCommit, previousGoCommit string, declared []string) error {
	if strings.TrimSpace(reportDirectory) == "" {
		return fmt.Errorf("declared native refresh publish requires --link-report-dir from all five successful link checks")
	}
	identity, err := nativeRefreshCandidateIdentityAt(directory, sourceCommit, previousGoCommit, declared)
	if err != nil {
		return err
	}
	return validateNativeLinkReportSet(reportDirectory, identity.CandidateSHA256)
}
