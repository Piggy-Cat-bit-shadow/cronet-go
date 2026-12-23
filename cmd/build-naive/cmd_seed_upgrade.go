package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func gitPathExistsAtRef(directory, ref, relative string) (bool, error) {
	output, err := gitNativeIdentityOutput(directory, "ls-tree", "--name-only", ref, "--", relative)
	if err != nil {
		return false, fmt.Errorf("inspect %s at %s: %w", relative, ref, err)
	}
	return strings.TrimSpace(string(output)) != "", nil
}

// validateLegacySeedUpgradeEvidence is the one-time bridge from the old
// identity-less go generation to an observed-identity generation. It never
// relaxes the normal native refresh rule: the caller uses it only in place of
// validateNativeRefreshEvidence when --seed-upgrade is explicit, and it accepts
// only five freshly-produced, current-run, completed Build steps whose native
// payloads are byte-identical to an entirely identity-less previous go tree.
// Once a generation carries identity records, even an identical payload set is
// rejected here and normal publish rules apply.
func validateLegacySeedUpgradeEvidence(directory, previousRef, evidencePath, expectedRunID, currentRunID string) error {
	if expectedRunID == "" || currentRunID == "" || expectedRunID != currentRunID {
		return fmt.Errorf("seed-upgrade only accepts artifacts produced by the current run (selected=%q current=%q); reused historical artifacts are forbidden", expectedRunID, currentRunID)
	}
	if err := validateNativeIdentityEvidence(directory, expectedRunID, currentRunID, evidencePath); err != nil {
		return err
	}
	evidence, err := loadNativeProducerEvidence(evidencePath)
	if err != nil {
		return err
	}
	if err := validateProducerEvidenceShape(evidence); err != nil {
		return err
	}
	for _, target := range controlledPublishTargets {
		legacyIdentity := nativeIdentityRecordPath(target)
		exists, err := gitPathExistsAtRef(directory, previousRef, legacyIdentity)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("target %s previous go generation already has %s; seed-upgrade is only for a wholly legacy tree, use normal native refresh", target, legacyIdentity)
		}
		record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(legacyIdentity)))
		if err != nil {
			return fmt.Errorf("target %s new seed-upgrade record is missing or unreadable: %w", target, err)
		}
		if err := validateNativeIdentityRecord(record, target); err != nil {
			return err
		}
		if !record.SeedUpgrade {
			return fmt.Errorf("target %s artifact record was not produced by the explicit seed-upgrade dispatch", target)
		}
		job, err := successfulProducerJob(evidence, target)
		if err != nil {
			return err
		}
		if !jobHasSuccessfulBuildStep(job) {
			return fmt.Errorf("target %s seed-upgrade job has no successful completed actual Build step (cache-only packaging is forbidden)", target)
		}
	}
	for _, target := range controlledPublishTargets {
		payloadPath := controlledNativeFiles[target]
		previous, err := gitBlobAtRef(directory, previousRef, payloadPath)
		if err != nil {
			return err
		}
		current, err := os.ReadFile(filepath.Join(directory, filepath.FromSlash(payloadPath)))
		if err != nil {
			return err
		}
		if !bytes.Equal(previous, current) {
			return fmt.Errorf("target %s payload changed from legacy %s; seed-upgrade is identity-only and requires all five native payloads byte-identical, use normal native refresh", target, previousRef)
		}
	}
	return nil
}
