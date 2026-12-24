package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	nativeGenerationReceiptFileName      = "native-generation.json"
	nativeGenerationReceiptPath          = "all/" + nativeGenerationReceiptFileName
	nativeGenerationReceiptSchemaVersion = 1

	nativeRefreshModeFull     = "full-native-refresh"
	nativeRefreshModeExplicit = "declared-native-change-set"
	nativeRefreshModeSeed     = "legacy-seed-upgrade"
)

// parseNativeChangeTargets parses the opt-in normal-refresh declaration. An
// empty string keeps the original all-five-changed rule. Whitespace around
// names is ignored, the result is in canonical lexicographic order, and empty
// fields, duplicates and names outside the controlled set are rejected rather
// than guessed or silently dropped.
func parseNativeChangeTargets(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var targets []string
	for _, field := range strings.Split(raw, ",") {
		target := strings.TrimSpace(field)
		if target == "" {
			return nil, fmt.Errorf("must be a comma-separated list of non-empty controlled target names")
		}
		targets = append(targets, target)
	}
	return canonicalNativeChangeTargets(targets)
}

func canonicalNativeChangeTargets(targets []string) ([]string, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("an explicit declaration needs at least one changed native target")
	}
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if _, known := controlledNativeFiles[target]; !known {
			return nil, fmt.Errorf("unknown native change target %q; allowed exact names: %s", target, strings.Join(controlledPublishTargets, ", "))
		}
		if seen[target] {
			return nil, fmt.Errorf("duplicate native change target %q", target)
		}
		seen[target] = true
	}
	canonical := append([]string(nil), targets...)
	sort.Strings(canonical)
	return canonical, nil
}

func validatePublishOptionCombinations(goOnly, validateOnly, seedUpgrade, dryRun bool, nativeChangeTargets []string) error {
	if validateOnly && !goOnly {
		return fmt.Errorf("validate-only is only supported with go-only")
	}
	if seedUpgrade && (goOnly || validateOnly) {
		return fmt.Errorf("seed-upgrade is separate from go-only/validate-only and cannot reuse native artifacts")
	}
	if len(nativeChangeTargets) > 0 {
		if goOnly || validateOnly {
			return fmt.Errorf("--native-change-targets is separate from go-only/validate-only and cannot be used with them")
		}
		if seedUpgrade {
			return fmt.Errorf("--seed-upgrade requires all five payloads byte-identical and cannot be combined with --native-change-targets")
		}
	}
	if dryRun {
		if goOnly || validateOnly || seedUpgrade {
			return fmt.Errorf("--dry-run is only for a declared normal native refresh and cannot be combined with go-only, validate-only, or seed-upgrade")
		}
		if len(nativeChangeTargets) == 0 {
			return fmt.Errorf("--dry-run requires a non-empty --native-change-targets declaration")
		}
	}
	return nil
}

func validateNativeChangeRunIdentity(expectedRunID, currentRunID string) error {
	expectedRunID = strings.TrimSpace(expectedRunID)
	currentRunID = strings.TrimSpace(currentRunID)
	if expectedRunID == "" || currentRunID == "" || expectedRunID != currentRunID {
		return fmt.Errorf("explicit native changes require artifacts produced by the current run (selected=%q current=%q); historical reuse_run_id is forbidden", expectedRunID, currentRunID)
	}
	return nil
}

type nativePayloadEvidence struct {
	Target         string `json:"target"`
	Path           string `json:"path"`
	Bytes          int64  `json:"bytes"`
	SHA256         string `json:"sha256"`
	PreviousBytes  int64  `json:"previous_bytes"`
	PreviousSHA256 string `json:"previous_sha256"`
	Changed        bool   `json:"changed"`
}

// observeNativeRefreshPayloads reads the actual bytes in the staged candidate
// and the actual bytes at the previous published ref. It does not apply a
// change-set policy; the validators below do that from these observations.
func observeNativeRefreshPayloads(directory, previousRef string) ([]nativePayloadEvidence, error) {
	payloads := make([]nativePayloadEvidence, 0, len(controlledPublishTargets))
	for _, target := range controlledPublishTargets {
		nativePath, ok := controlledNativeFiles[target]
		if !ok {
			return nil, fmt.Errorf("no native payload rule for controlled target %s", target)
		}
		previous, err := readReferencedRegularBlob(directory, previousRef, nativePath)
		if err != nil {
			return nil, fmt.Errorf("target %s previous native payload is unavailable: %w", target, err)
		}
		current, err := readStagedRegularBlob(directory, nativePath)
		if err != nil {
			return nil, fmt.Errorf("target %s current native payload %s is unavailable: %w", target, nativePath, err)
		}
		previousDigest := sha256.Sum256(previous)
		currentDigest := sha256.Sum256(current)
		payloads = append(payloads, nativePayloadEvidence{
			Target:         target,
			Path:           nativePath,
			Bytes:          int64(len(current)),
			SHA256:         hex.EncodeToString(currentDigest[:]),
			PreviousBytes:  int64(len(previous)),
			PreviousSHA256: hex.EncodeToString(previousDigest[:]),
			Changed:        !bytes.Equal(previous, current),
		})
	}
	return payloads, nil
}

// validateNativeRefreshEvidenceForTargets is the shared byte-difference gate.
// With no declaration it preserves the original all-five-must-change rule.
// With a declaration every declared target must really differ and every
// undeclared controlled target must remain byte-identical.
func validateNativeRefreshEvidenceForTargets(directory, previousRef string, declared []string) ([]nativePayloadEvidence, error) {
	explicit := len(declared) > 0
	var canonical []string
	if explicit {
		var err error
		canonical, err = canonicalNativeChangeTargets(declared)
		if err != nil {
			return nil, fmt.Errorf("invalid native change targets: %w", err)
		}
	}
	payloads, err := observeNativeRefreshPayloads(directory, previousRef)
	if err != nil {
		return nil, err
	}
	declaredSet := make(map[string]bool, len(canonical))
	for _, target := range canonical {
		declaredSet[target] = true
	}
	for _, payload := range payloads {
		if explicit {
			switch {
			case declaredSet[payload.Target] && !payload.Changed:
				return nil, fmt.Errorf("declared native change target %s payload %s is byte-identical to %s; a declared change must actually change native bytes",
					payload.Target, payload.Path, previousRef)
			case !declaredSet[payload.Target] && payload.Changed:
				return nil, fmt.Errorf("target %s native payload %s differs from %s but is not in --native-change-targets (%s); undeclared native payload changes are refused",
					payload.Target, payload.Path, previousRef, strings.Join(canonical, ","))
			}
			continue
		}
		if !payload.Changed {
			return nil, fmt.Errorf("target %s native payload %s is byte-identical to %s; metadata-only changes are not a refreshed artifact",
				payload.Target, payload.Path, previousRef)
		}
	}
	return payloads, nil
}

// validateExplicitNativeRefreshEvidence is the opt-in normal-refresh gate. It
// keeps all five current-run producer identities and API job evidence intact,
// additionally requires a completed successful real Build step on every
// target, requires five new identity records in the staged generation, and
// finally enforces the exact declared byte-change set.
func validateExplicitNativeRefreshEvidence(directory, previousRef string, declared []string, expectedRunID, currentRunID, evidencePath string) ([]nativePayloadEvidence, error) {
	canonical, err := canonicalNativeChangeTargets(declared)
	if err != nil {
		return nil, fmt.Errorf("invalid --native-change-targets: %w", err)
	}
	if err := validateNativeChangeRunIdentity(expectedRunID, currentRunID); err != nil {
		return nil, err
	}
	if err := validateNativeIdentityEvidence(directory, expectedRunID, currentRunID, evidencePath); err != nil {
		return nil, err
	}
	evidence, err := loadNativeProducerEvidence(evidencePath)
	if err != nil {
		return nil, err
	}
	if err := validateProducerEvidenceShape(evidence); err != nil {
		return nil, err
	}
	for _, target := range controlledPublishTargets {
		job, err := successfulProducerJob(evidence, target)
		if err != nil {
			return nil, err
		}
		if !jobHasSuccessfulBuildStep(job) {
			return nil, fmt.Errorf("target %s explicit native refresh requires a completed successful actual Build step; cache-only or failed builds are refused", target)
		}
		identityPath := nativeIdentityRecordPath(target)
		exists, err := gitPathExistsAtRef(directory, previousRef, identityPath)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		previous, err := readReferencedRegularBlob(directory, previousRef, identityPath)
		if err != nil {
			return nil, fmt.Errorf("target %s previous identity record %s is unavailable as an ordinary file: %w", target, identityPath, err)
		}
		current, err := readStagedRegularBlob(directory, identityPath)
		if err != nil {
			return nil, fmt.Errorf("target %s current identity record %s is unreadable: %w", target, identityPath, err)
		}
		if bytes.Equal(previous, current) {
			return nil, fmt.Errorf("target %s identity record %s is unchanged from %s; a declared native refresh must write five new current-run identity records", target, identityPath, previousRef)
		}
	}
	return validateNativeRefreshEvidenceForTargets(directory, previousRef, canonical)
}

// nativeGenerationReceipt is stored in all/, which go-only publishing restores
// wholesale from the previous go tree. It therefore keeps describing the
// native generation across later root-only Go updates.
type nativeGenerationReceipt struct {
	SchemaVersion               int                     `json:"schema_version"`
	Mode                        string                  `json:"mode"`
	SourceCommit                string                  `json:"source_commit"`
	PreviousGoCommit            string                  `json:"previous_go_commit"`
	ProducerRunID               string                  `json:"producer_run_id"`
	ProducerRunAttempt          int                     `json:"producer_run_attempt"`
	DeclaredNativeChangeTargets []string                `json:"declared_native_change_targets"`
	ByteIdenticalNativeTargets  []string                `json:"byte_identical_native_targets"`
	NativePayloads              []nativePayloadEvidence `json:"native_payloads"`
}

func buildNativeGenerationReceipt(directory, sourceCommit, previousGoCommit, mode string, declared []string, payloads []nativePayloadEvidence) (nativeGenerationReceipt, error) {
	if !hex40(sourceCommit) {
		return nativeGenerationReceipt{}, fmt.Errorf("source commit %q is not a full commit SHA", sourceCommit)
	}
	if !hex40(previousGoCommit) {
		return nativeGenerationReceipt{}, fmt.Errorf("previous go commit %q is not a full commit SHA; a published baseline is required", previousGoCommit)
	}
	receipt := nativeGenerationReceipt{
		SchemaVersion:               nativeGenerationReceiptSchemaVersion,
		Mode:                        mode,
		SourceCommit:                sourceCommit,
		PreviousGoCommit:            previousGoCommit,
		DeclaredNativeChangeTargets: []string{},
		ByteIdenticalNativeTargets:  []string{},
	}
	switch mode {
	case nativeRefreshModeExplicit:
		canonical, err := canonicalNativeChangeTargets(declared)
		if err != nil {
			return nativeGenerationReceipt{}, err
		}
		receipt.DeclaredNativeChangeTargets = canonical
	case nativeRefreshModeFull, nativeRefreshModeSeed:
		if len(declared) != 0 {
			return nativeGenerationReceipt{}, fmt.Errorf("mode %s must not carry a native change declaration", mode)
		}
	default:
		return nativeGenerationReceipt{}, fmt.Errorf("unsupported native generation receipt mode %q", mode)
	}
	declaredSet := make(map[string]bool, len(receipt.DeclaredNativeChangeTargets))
	for _, target := range receipt.DeclaredNativeChangeTargets {
		declaredSet[target] = true
	}
	byTarget := make(map[string]nativePayloadEvidence, len(payloads))
	for _, payload := range payloads {
		if _, known := controlledNativeFiles[payload.Target]; !known {
			return nativeGenerationReceipt{}, fmt.Errorf("payload evidence contains unexpected target %q", payload.Target)
		}
		if _, duplicate := byTarget[payload.Target]; duplicate {
			return nativeGenerationReceipt{}, fmt.Errorf("payload evidence contains duplicate target %q", payload.Target)
		}
		byTarget[payload.Target] = payload
	}
	producerRunID := ""
	producerRunAttempt := 0
	for _, target := range controlledPublishTargets {
		payload, ok := byTarget[target]
		if !ok {
			return nativeGenerationReceipt{}, fmt.Errorf("payload evidence is missing controlled target %s", target)
		}
		switch mode {
		case nativeRefreshModeExplicit:
			if payload.Changed != declaredSet[target] {
				return nativeGenerationReceipt{}, fmt.Errorf("payload evidence for %s changed=%t does not match declared set %s", target, payload.Changed, strings.Join(receipt.DeclaredNativeChangeTargets, ","))
			}
		case nativeRefreshModeFull:
			if !payload.Changed {
				return nativeGenerationReceipt{}, fmt.Errorf("full native refresh payload for %s is not changed", target)
			}
		case nativeRefreshModeSeed:
			if payload.Changed {
				return nativeGenerationReceipt{}, fmt.Errorf("legacy seed payload for %s changed", target)
			}
		}
		if !payload.Changed {
			receipt.ByteIdenticalNativeTargets = append(receipt.ByteIdenticalNativeTargets, target)
		}
		receipt.NativePayloads = append(receipt.NativePayloads, payload)
		record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath(target))))
		if err != nil {
			return nativeGenerationReceipt{}, fmt.Errorf("target %s receipt identity is unreadable: %w", target, err)
		}
		if err := validateNativeIdentityRecord(record, target); err != nil {
			return nativeGenerationReceipt{}, err
		}
		if record.ProducerRunID == "" || record.ProducerRunAttempt <= 0 {
			return nativeGenerationReceipt{}, fmt.Errorf("target %s receipt identity has no valid producer run/attempt", target)
		}
		if producerRunID == "" {
			producerRunID = record.ProducerRunID
			producerRunAttempt = record.ProducerRunAttempt
		} else if record.ProducerRunID != producerRunID || record.ProducerRunAttempt != producerRunAttempt {
			return nativeGenerationReceipt{}, fmt.Errorf("target %s receipt identity belongs to run %s attempt %d, not %s attempt %d",
				target, record.ProducerRunID, record.ProducerRunAttempt, producerRunID, producerRunAttempt)
		}
	}
	receipt.ProducerRunID = producerRunID
	receipt.ProducerRunAttempt = producerRunAttempt
	return receipt, nil
}

func writeNativeGenerationReceipt(directory string, receipt nativeGenerationReceipt) error {
	raw, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(directory, filepath.FromSlash(nativeGenerationReceiptPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}
