package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// nativeIdentitySchemaVersion versions both the artifact record and the shape
// of the runtime observations that contribute to its identity. A change to the
// identity algorithm or probe list must bump this value: old records are then
// rejected rather than silently compared under different semantics.
const nativeIdentitySchemaVersion = 1

const nativeIdentityWorkflow = ".github/workflows/naive-build.yml"
const nativeIdentityFileName = "native-input-identity.json"
const nativeToolchainFileName = "native-toolchain-identity.json"

// nativeSourcePaths is the single authoritative list of checked-in inputs that
// determine the native archives AND the files copied/generated into their
// artifact modules. Publication-only code (cmd_publish.go) and the Go root's
// ordinary source/tests are deliberately not here: a go-only publish exists to
// vary those without changing native bytes.
var nativeSourcePaths = []string{
	"naiveproxy",
	"go.mod",
	"go.sum",
	"cmd/build-naive/cmd.go",
	"cmd/build-naive/cmd_build.go",
	"cmd/build-naive/cmd_download_toolchain.go",
	"cmd/build-naive/cmd_env.go",
	"cmd/build-naive/cmd_package.go",
}

// nativeSourcePathsAt returns the fixed above plus every non-test Go file that
// compiles into cmd/build-naive. New builder source files cannot silently fall
// outside the identity: listing the actual tree catches them automatically.
func nativeSourcePathsAt(directory, ref string) ([]string, error) {
	paths := append([]string(nil), nativeSourcePaths...)
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		seen[path] = true
	}
	// Optional Go workspace/vendor inputs become part of the builder identity
	// only when present. Their tree object names cover their full contents.
	for _, optional := range []string{"go.work", "go.work.sum", "vendor"} {
		output, err := gitNativeIdentityOutput(directory, "ls-tree", "--name-only", ref, "--", optional)
		if err != nil {
			return nil, fmt.Errorf("probe optional builder input %s at %s: %w", optional, ref, err)
		}
		if strings.TrimSpace(string(output)) != "" && !seen[optional] {
			seen[optional] = true
			paths = append(paths, optional)
		}
	}
	output, err := gitNativeIdentityOutput(directory, "ls-tree", "-r", "-z", "--name-only", ref, "--", "cmd/build-naive")
	if err != nil {
		return nil, fmt.Errorf("list builder source files at %s: %w", ref, err)
	}
	var dynamic []string
	for _, name := range strings.Split(strings.TrimRight(string(output), "\x00"), "\x00") {
		if name == "" || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || seen[name] {
			continue
		}
		seen[name] = true
		dynamic = append(dynamic, name)
	}
	sort.Strings(dynamic)
	return append(paths, dynamic...), nil
}

// nativeRecipeJobs are the workflow jobs that either emit producer matrix
// parameters or produce/package native archives. The plan job is part of the
// recipe because its shell decides target/CC matrices and profile semantics.
// The whole workflow preamble (events, dispatch inputs/defaults, top env,
// permissions and concurrency) is hashed too. Publication-only job bodies stay
// out so a publisher bookkeeping edit alone does not relabel native inputs.
var nativeRecipeJobs = []string{"plan", "linux", "linux-musl", "darwin", "windows", "android"}

var nativeJobHeading = regexp.MustCompile(`^  ([A-Za-z0-9_-]+):[[:space:]]*$`)

type nativeStaticIdentity struct {
	SourceSHA256 string              `json:"source_sha256"`
	RecipeSHA256 string              `json:"recipe_sha256"`
	Source       []nativeSourceEntry `json:"source"`
}

type nativeSourceEntry struct {
	Path   string `json:"path"`
	Mode   string `json:"mode"`
	Type   string `json:"type"`
	Object string `json:"object"`
}

// staticNativeIdentityAt computes an identity from a git tree, not from an
// uncommitted working tree. A missing/duplicate declared path, an unusable
// git object or an unparsable workflow recipe is an error; callers must turn
// that into a fail-closed rebuild decision rather than treating it as unchanged.
func staticNativeIdentityAt(directory, ref string) (nativeStaticIdentity, error) {
	if strings.TrimSpace(ref) == "" {
		ref = "HEAD"
	}
	sourcePaths, err := nativeSourcePathsAt(directory, ref)
	if err != nil {
		return nativeStaticIdentity{}, err
	}
	args := append([]string{"ls-tree", "-z", ref, "--"}, sourcePaths...)
	output, err := gitNativeIdentityOutput(directory, args...)
	if err != nil {
		return nativeStaticIdentity{}, fmt.Errorf("read native source tree at %s: %w", ref, err)
	}
	entries := make(map[string]nativeSourceEntry, len(sourcePaths))
	for _, raw := range bytes.Split(output, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		parts := strings.SplitN(string(raw), "\t", 2)
		if len(parts) != 2 {
			return nativeStaticIdentity{}, fmt.Errorf("unexpected git ls-tree entry %q", string(raw))
		}
		fields := strings.Fields(parts[0])
		if len(fields) != 3 {
			return nativeStaticIdentity{}, fmt.Errorf("unexpected git ls-tree fields %q", parts[0])
		}
		if _, duplicate := entries[parts[1]]; duplicate {
			return nativeStaticIdentity{}, fmt.Errorf("duplicate native source entry %q", parts[1])
		}
		entries[parts[1]] = nativeSourceEntry{Path: parts[1], Mode: fields[0], Type: fields[1], Object: fields[2]}
	}
	ordered := make([]nativeSourceEntry, 0, len(sourcePaths))
	for _, path := range sourcePaths {
		entry, ok := entries[path]
		if !ok {
			return nativeStaticIdentity{}, fmt.Errorf("native source input %q is missing at %s", path, ref)
		}
		ordered = append(ordered, entry)
	}
	if len(entries) != len(sourcePaths) {
		return nativeStaticIdentity{}, fmt.Errorf("native source inventory has %d entries, expected %d", len(entries), len(sourcePaths))
	}
	workflow, err := gitNativeIdentityOutput(directory, "show", ref+":"+nativeIdentityWorkflow)
	if err != nil {
		return nativeStaticIdentity{}, fmt.Errorf("read native workflow at %s: %w", ref, err)
	}
	recipeDigest, err := nativeRecipeDigest(workflow)
	if err != nil {
		return nativeStaticIdentity{}, err
	}
	digest := sha256.New()
	_, _ = io.WriteString(digest, "cronet-go-native-source-v1\n")
	for _, entry := range ordered {
		_, _ = fmt.Fprintf(digest, "%s\x00%s\x00%s\x00%s\n", entry.Path, entry.Mode, entry.Type, entry.Object)
	}
	return nativeStaticIdentity{
		SourceSHA256: hex.EncodeToString(digest.Sum(nil)),
		RecipeSHA256: recipeDigest,
		Source:       ordered,
	}, nil
}

func gitNativeIdentityOutput(directory string, args ...string) ([]byte, error) {
	command := exec.Command("git", args...)
	command.Dir = directory
	output, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) != 0 {
			return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, err
	}
	return output, nil
}

// nativeRecipeDigest extracts producer policy, not prose. It deliberately
// includes comments and formatting in the producer blocks (conservative), and
// excludes plan/publish/consume/release so a publication-only workflow change
// does not require a native rebuild. A missing expected job is an error.
func nativeRecipeDigest(workflow []byte) (string, error) {
	normalized := strings.ReplaceAll(string(workflow), "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	hash := sha256.New()
	_, _ = io.WriteString(hash, "cronet-go-native-recipe-v1\n")
	start, end := -1, -1
	for index, line := range lines {
		if line == "jobs:" {
			start = index + 1
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("native workflow has no jobs section")
	}
	for index := start; index < len(lines); index++ {
		if line := lines[index]; line != "" && line[0] != ' ' && line[0] != '#' {
			end = index
			break
		}
	}
	if end < 0 {
		end = len(lines)
	}
	blocks := make(map[string][]string)
	for index := start; index < end; {
		match := nativeJobHeading.FindStringSubmatch(lines[index])
		if match == nil {
			index++
			continue
		}
		name := match[1]
		next := index + 1
		for next < end && nativeJobHeading.FindStringSubmatch(lines[next]) == nil {
			next++
		}
		blocks[name] = lines[index:next]
		index = next
	}
	sortedJobs := append([]string(nil), nativeRecipeJobs...)
	sort.Strings(sortedJobs)
	for _, name := range sortedJobs {
		block, ok := blocks[name]
		if !ok {
			return "", fmt.Errorf("native workflow recipe is missing job %q", name)
		}
		_, _ = fmt.Fprintf(hash, "job %s\n", name)
		for _, line := range block {
			_, _ = io.WriteString(hash, line+"\n")
		}
	}
	// Events, dispatch input schema/defaults, top-level env, permissions and
	// concurrency are all consumed before the producer plan can run.
	_, _ = io.WriteString(hash, "workflow preamble\n")
	for _, line := range lines[:start-1] {
		_, _ = io.WriteString(hash, line+"\n")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

type nativeChangeDecision struct {
	BuildNative bool
	GoChanged   bool
	Reason      string
	Identity    nativeStaticIdentity
}

// classifyNativeChange is fail-safe at its boundary: manual dispatch is an
// explicit request to build, and an absent/zero/unknown base is an explicit
// rebuild reason. It can also return an error for a broken current tree; the
// CLI turns that into a failed plan, never into "unchanged".
func classifyNativeChange(directory, event, base, head string) (nativeChangeDecision, error) {
	if strings.TrimSpace(head) == "" {
		head = "HEAD"
	}
	headIdentity, err := staticNativeIdentityAt(directory, head)
	if err != nil {
		return nativeChangeDecision{}, err
	}
	decision := nativeChangeDecision{Identity: headIdentity}
	if event == "workflow_dispatch" {
		decision.BuildNative = true
		decision.GoChanged = true
		decision.Reason = "manual-dispatch"
		return decision, nil
	}
	if event != "push" && event != "pull_request" {
		decision.BuildNative = true
		decision.GoChanged = true
		decision.Reason = "unknown-event"
		return decision, nil
	}
	base = strings.TrimSpace(strings.ToLower(base))
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(base) || base == strings.Repeat("0", 40) {
		decision.BuildNative = true
		decision.GoChanged = true
		decision.Reason = "unknown-base"
		return decision, nil
	}
	command := exec.Command("git", "cat-file", "-e", base+"^{commit}")
	command.Dir = directory
	if err := command.Run(); err != nil {
		decision.BuildNative = true
		decision.GoChanged = true
		decision.Reason = "unknown-base"
		return decision, nil
	}
	baseIdentity, err := staticNativeIdentityAt(directory, base)
	if err != nil {
		decision.BuildNative = true
		decision.GoChanged = true
		decision.Reason = "unknown-base-identity"
		return decision, nil
	}
	switch {
	case baseIdentity.SourceSHA256 != headIdentity.SourceSHA256:
		decision.BuildNative = true
		decision.Reason = "native-source-changed"
	case baseIdentity.RecipeSHA256 != headIdentity.RecipeSHA256:
		decision.BuildNative = true
		decision.Reason = "native-recipe-changed"
	default:
		decision.Reason = "native-inputs-unchanged"
	}
	changedPaths, err := gitNativeIdentityOutput(directory, "diff", "--name-only", "-z", base, head)
	if err != nil {
		return nativeChangeDecision{}, fmt.Errorf("list changed paths for Go validation: %w", err)
	}
	for _, path := range strings.Split(strings.TrimRight(string(changedPaths), "\x00"), "\x00") {
		if strings.HasSuffix(path, ".go") || path == "go.mod" || path == "go.sum" || path == "go.work" || path == "go.work.sum" {
			decision.GoChanged = true
			break
		}
	}
	return decision, nil
}

type nativeProbe struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	SHA256 string `json:"sha256"`
	Output string `json:"output,omitempty"`
}

type nativeRuntimeIdentity struct {
	SchemaVersion int           `json:"schema_version"`
	GOOS          string        `json:"goos"`
	GOARCH        string        `json:"goarch"`
	Environment   []string      `json:"environment"`
	Probes        []nativeProbe `json:"probes"`
	SHA256        string        `json:"sha256"`
}

func normalizeProbeOutput(raw []byte) string {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.TrimRight(text, "\n ")
	if len(text) > 8192 {
		text = text[:8192] + "\n[truncated]"
	}
	return text
}

func probeNativeCommand(name string, args ...string) nativeProbe {
	command := exec.Command(name, args...)
	raw, err := command.CombinedOutput()
	output := normalizeProbeOutput(raw)
	status := "ok"
	if err != nil {
		status = "error"
		if errors.Is(err, exec.ErrNotFound) {
			status = "missing"
		}
	}
	sum := sha256.Sum256([]byte(output))
	return nativeProbe{Name: name + " " + strings.Join(args, " "), Status: status, SHA256: hex.EncodeToString(sum[:]), Output: output}
}

func runtimeIdentityDigest(identity nativeRuntimeIdentity) (string, error) {
	identity.SHA256 = ""
	raw, err := json.Marshal(identity)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// captureNativeRuntime observes what the job actually has before a cache is
// consulted. The OS image variables are the hosted-runner labels, while the
// command outputs record the installed Go/ninja/ccache/Xcode/etc. A missing
// optional tool is part of the identity (not silently ignored).
func captureNativeRuntime() nativeRuntimeIdentity {
	identity := nativeRuntimeIdentity{SchemaVersion: nativeIdentitySchemaVersion, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
	for _, name := range []string{"RUNNER_OS", "RUNNER_ARCH", "RUNNER_ENVIRONMENT", "ImageOS", "ImageVersion"} {
		if value, ok := os.LookupEnv(name); ok && value != "" {
			identity.Environment = append(identity.Environment, name+"="+normalizeProbeOutput([]byte(value)))
		}
	}
	identity.Probes = append(identity.Probes,
		probeNativeCommand("go", "version"),
		probeNativeCommand("go", "env", "GOOS", "GOARCH", "GOHOSTOS", "GOHOSTARCH", "GOVERSION", "CGO_ENABLED", "CC", "CXX"),
	)
	if runtime.GOOS == "windows" {
		identity.Probes = append(identity.Probes,
			probeNativeCommand("cmd", "/c", "ver"),
			probeNativeCommand("ninja", "--version"),
			probeNativeCommand("sccache", "--version"),
		)
	} else {
		identity.Probes = append(identity.Probes,
			probeNativeCommand("uname", "-srm"),
			probeNativeCommand("ninja", "--version"),
			probeNativeCommand("ccache", "--version"),
			probeNativeCommand("clang", "--version"),
		)
	}
	if runtime.GOOS == "darwin" {
		identity.Probes = append(identity.Probes,
			probeNativeCommand("sw_vers"),
			probeNativeCommand("xcodebuild", "-version"),
			probeNativeCommand("xcrun", "--sdk", "macosx", "--show-sdk-version"),
			probeNativeCommand("xcrun", "--sdk", "iphoneos", "--show-sdk-version"),
		)
	}
	digest, err := runtimeIdentityDigest(identity)
	if err == nil {
		identity.SHA256 = digest
	}
	return identity
}

type nativeIdentityRecord struct {
	SchemaVersion        int                     `json:"schema_version"`
	Target               string                  `json:"target"`
	SourceSHA256         string                  `json:"source_sha256"`
	RecipeSHA256         string                  `json:"recipe_sha256"`
	RuntimeSHA256        string                  `json:"runtime_sha256"`
	ToolchainSHA256      string                  `json:"toolchain_sha256"`
	Toolchain            nativeToolchainIdentity `json:"toolchain"`
	ProducerRunID        string                  `json:"producer_run_id"`
	ProducerRunAttempt   int                     `json:"producer_run_attempt"`
	ProducerCommit       string                  `json:"producer_commit"`
	ProducerRepository   string                  `json:"producer_repository"`
	ProducerWorkflowRef  string                  `json:"producer_workflow_ref"`
	ProducerWorkflowPath string                  `json:"producer_workflow_path"`
	ProducerRef          string                  `json:"producer_ref"`
	ProducerEvent        string                  `json:"producer_event"`
	ProducerHeadBranch   string                  `json:"producer_head_branch"`
	ProducerJob          string                  `json:"producer_job"`
	SeedUpgrade          bool                    `json:"seed_upgrade"`
	RequestedMacOSRunner string                  `json:"requested_macos_runner,omitempty"`
}

func hexDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func validateNativeIdentityRecord(record nativeIdentityRecord, target string) error {
	if record.SchemaVersion != nativeIdentitySchemaVersion {
		return fmt.Errorf("target %s native identity has unsupported schema_version %d", target, record.SchemaVersion)
	}
	if record.Target != target {
		return fmt.Errorf("native identity target %q does not match %q", record.Target, target)
	}
	for field, value := range map[string]string{
		"source_sha256": record.SourceSHA256, "recipe_sha256": record.RecipeSHA256,
		"runtime_sha256": record.RuntimeSHA256, "toolchain_sha256": record.ToolchainSHA256,
	} {
		if !hexDigest(value) {
			return fmt.Errorf("target %s native identity has invalid %s %q", target, field, value)
		}
	}
	if record.ProducerRunID == "" || record.ProducerRunAttempt <= 0 || !hex40(record.ProducerCommit) {
		return fmt.Errorf("target %s native identity is missing a valid producer run/attempt/commit", target)
	}
	if record.ProducerRepository == "" || record.ProducerWorkflowRef == "" || record.ProducerWorkflowPath == "" ||
		record.ProducerRef == "" || record.ProducerEvent == "" || record.ProducerHeadBranch == "" || record.ProducerJob == "" {
		return fmt.Errorf("target %s native identity is missing producer repository/workflow/ref/event/job", target)
	}
	if err := validateRecordedToolchain(record, target); err != nil {
		return err
	}
	return nil
}

// identityTargetVariants is derived from the authoritative allTargets table.
// Linux also has its supported musl/openwrt variant (same transformation as
// applyLibc). This is used only to validate a producer's own record/runtime;
// the publication contract remains the separate five controlled targets.
func identityTargetVariants() []Target {
	variants := append([]Target(nil), allTargets...)
	for _, target := range allTargets {
		if target.GOOS != "linux" {
			continue
		}
		musl := target
		musl.OS = "openwrt"
		musl.Libc = "musl"
		variants = append(variants, musl)
	}
	return variants
}

func targetForLibraryDirectoryName(name string) (Target, bool) {
	for _, target := range identityTargetVariants() {
		if getLibraryDirectoryName(target) == name {
			return target, true
		}
	}
	return Target{}, false
}

func expectedOutputDirectoryForTarget(targetName string) (string, bool) {
	target, ok := targetForLibraryDirectoryName(targetName)
	if !ok {
		return "", false
	}
	return getOutputDirectory(target), true
}

func expectedBuildHostOSForTarget(targetName string) (string, bool) {
	target, ok := targetForLibraryDirectoryName(targetName)
	if !ok {
		return "", false
	}
	switch target.GOOS {
	case "darwin", "ios":
		return "darwin", true
	case "windows":
		return "windows", true
	case "android", "linux":
		return "linux", true
	default:
		return "", false
	}
}

func hasSuccessfulProbe(probes []nativeProbe, name string) bool {
	for _, probe := range probes {
		if probe.Name == name && probe.Status == "ok" && strings.TrimSpace(probe.Output) != "" {
			return true
		}
	}
	return false
}

// validateRecordedToolchain rejects a digest-only record. The complete observed
// runtime and clang/gn output must travel in the artifact, and both hashes must
// be independently reproducible from those values. This lets a publisher/auditor
// inspect versions instead of trusting an opaque digest.
func validateRecordedToolchain(record nativeIdentityRecord, target string) error {
	toolchain := record.Toolchain
	if toolchain.SchemaVersion != nativeIdentitySchemaVersion {
		return fmt.Errorf("target %s recorded toolchain has unsupported schema_version %d", target, toolchain.SchemaVersion)
	}
	expectedDirectory, knownTarget := expectedOutputDirectoryForTarget(target)
	if !knownTarget || toolchain.OutputDirectory != expectedDirectory {
		return fmt.Errorf("target %s recorded toolchain directory %q does not match expected %q", target, toolchain.OutputDirectory, expectedDirectory)
	}
	expectedHost, knownTarget := expectedBuildHostOSForTarget(target)
	if !knownTarget || toolchain.GOOS != expectedHost {
		return fmt.Errorf("target %s recorded host os %q does not match expected %q", target, toolchain.GOOS, expectedHost)
	}
	if toolchain.Runtime.SchemaVersion != nativeIdentitySchemaVersion || toolchain.Runtime.SHA256 != record.RuntimeSHA256 {
		return fmt.Errorf("target %s recorded runtime schema/digest does not match native identity", target)
	}
	runtimeDigest, err := runtimeIdentityDigest(toolchain.Runtime)
	if err != nil || runtimeDigest != record.RuntimeSHA256 || runtimeDigest != toolchain.RuntimeSHA256 {
		return fmt.Errorf("target %s recorded runtime digest cannot be reproduced from observed values", target)
	}
	if len(toolchain.Runtime.Probes) == 0 || len(toolchain.Probes) < 2 ||
		!hasSuccessfulProbe(toolchain.Probes, "chromium clang --version") || !hasSuccessfulProbe(toolchain.Probes, "chromium gn --version") {
		return fmt.Errorf("target %s recorded toolchain is missing complete successful clang/gn/runtime observations", target)
	}
	canonical, err := json.Marshal(toolchain)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(canonical)
	if hex.EncodeToString(digest[:]) != record.ToolchainSHA256 {
		return fmt.Errorf("target %s recorded toolchain digest cannot be reproduced from observed values", target)
	}
	return nil
}

func nativeIdentityRecordPath(target string) string {
	return "lib/" + target + "/" + nativeIdentityFileName
}

func readNativeIdentityRecord(path string) (nativeIdentityRecord, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nativeIdentityRecord{}, err
	}
	var record nativeIdentityRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nativeIdentityRecord{}, err
	}
	return record, nil
}

func loadNativeIdentityRecordAt(directory, ref, target string) (nativeIdentityRecord, error) {
	raw, err := gitNativeIdentityOutput(directory, "show", ref+":"+nativeIdentityRecordPath(target))
	if err != nil {
		return nativeIdentityRecord{}, err
	}
	var record nativeIdentityRecord
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return nativeIdentityRecord{}, err
	}
	return record, nil
}

// validateNativeIdentityEvidence checks the identity records that arrived with
// the downloaded artifacts. The record is not accepted as a self-description:
// source and recipe must equal identities independently read from the checked-
// out git tree, and the producer run id must equal the run we intentionally
// downloaded from (or this run for fresh artifacts).
func validateNativeIdentityEvidence(directory, expectedRunID, currentRunID, producerEvidencePath string) error {
	expected, err := staticNativeIdentityAt(directory, "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(expectedRunID) == "" {
		return fmt.Errorf("native identity evidence has no expected producer run id")
	}
	if strings.TrimSpace(producerEvidencePath) == "" {
		return fmt.Errorf("native identity evidence has no externally fetched producer run/job evidence file")
	}
	evidence, err := loadNativeProducerEvidence(producerEvidencePath)
	if err != nil {
		return err
	}
	for _, target := range controlledPublishTargets {
		record, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath(target))))
		if err != nil {
			return fmt.Errorf("target %s has no valid native identity record: %w", target, err)
		}
		if err := validateNativeIdentityRecord(record, target); err != nil {
			return err
		}
		if record.SourceSHA256 != expected.SourceSHA256 {
			return fmt.Errorf("target %s native source identity %s does not match checked-out source %s", target, record.SourceSHA256, expected.SourceSHA256)
		}
		if record.RecipeSHA256 != expected.RecipeSHA256 {
			return fmt.Errorf("target %s native recipe identity %s does not match workflow recipe %s", target, record.RecipeSHA256, expected.RecipeSHA256)
		}
		if record.ProducerRunID != expectedRunID {
			return fmt.Errorf("target %s native identity producer run %s does not match selected run %s", target, record.ProducerRunID, expectedRunID)
		}
		if err := validateProducerEvidence(record, target, expectedRunID, currentRunID, evidence); err != nil {
			return err
		}
	}
	return nil
}

func validateGoOnlyNativeIdentityEvidence(directory, previousRef string) error {
	expected, err := staticNativeIdentityAt(directory, "HEAD")
	if err != nil {
		return err
	}
	for _, target := range controlledPublishTargets {
		current, err := readNativeIdentityRecord(filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath(target))))
		if err != nil {
			return fmt.Errorf("target %s has no valid native identity record: %w", target, err)
		}
		if err := validateNativeIdentityRecord(current, target); err != nil {
			return err
		}
		previous, err := loadNativeIdentityRecordAt(directory, previousRef, target)
		if err != nil {
			return fmt.Errorf("target %s previous go native identity is unavailable: %w", target, err)
		}
		if err := validateNativeIdentityRecord(previous, target); err != nil {
			return fmt.Errorf("previous go %w", err)
		}
		for name, pair := range map[string][2]string{
			"source_sha256":    {current.SourceSHA256, expected.SourceSHA256},
			"recipe_sha256":    {current.RecipeSHA256, expected.RecipeSHA256},
			"runtime_sha256":   {current.RuntimeSHA256, previous.RuntimeSHA256},
			"toolchain_sha256": {current.ToolchainSHA256, previous.ToolchainSHA256},
		} {
			if pair[0] != pair[1] {
				return fmt.Errorf("target %s go-only native identity %s %s does not match expected %s", target, name, pair[0], pair[1])
			}
		}
	}
	return nil
}

type nativeToolchainIdentity struct {
	SchemaVersion   int                   `json:"schema_version"`
	OutputDirectory string                `json:"output_directory"`
	GOOS            string                `json:"goos"`
	GOARCH          string                `json:"goarch"`
	Probes          []nativeProbe         `json:"probes"`
	Runtime         nativeRuntimeIdentity `json:"runtime"`
	RuntimeSHA256   string                `json:"runtime_sha256"`
}

// writeNativeToolchainIdentity stores the actual compiler/gn versions in the
// cached src/out directory. A build-cache hit cannot invent a new toolchain:
// it has to restore the observations written by the job that produced it.
//
// Chromium's Windows clang bundle ships clang-cl.exe, not clang.exe (the
// latter name is only used by get-clang.sh's missing-file check and never
// exists in this archive). Probe the driver that GN actually uses there.
func chromiumNativeToolchainProbePaths(srcDirectory, hostGOOS string) (clang, gn string, err error) {
	var clangRelative, gnRelative string
	switch hostGOOS {
	case "windows":
		clangRelative = "third_party/llvm-build/Release+Asserts/bin/clang-cl.exe"
		gnRelative = "gn/out/gn.exe"
	case "linux", "darwin":
		clangRelative = "third_party/llvm-build/Release+Asserts/bin/clang"
		gnRelative = "gn/out/gn"
	default:
		return "", "", fmt.Errorf("unsupported native toolchain host %q", hostGOOS)
	}
	return filepath.Join(srcDirectory, filepath.FromSlash(clangRelative)),
		filepath.Join(srcDirectory, filepath.FromSlash(gnRelative)), nil
}

func writeNativeToolchainIdentity(srcDirectory, outputDirectory string) error {
	clang, gn, err := chromiumNativeToolchainProbePaths(srcDirectory, runtime.GOOS)
	if err != nil {
		return err
	}
	observedRuntime := captureNativeRuntime()
	if observedRuntime.SHA256 == "" {
		return fmt.Errorf("could not digest observed native runtime")
	}
	clangProbe := probeNativeCommand(clang, "--version")
	clangProbe.Name = "chromium clang --version"
	gnProbe := probeNativeCommand(gn, "--version")
	gnProbe.Name = "chromium gn --version"
	identity := nativeToolchainIdentity{
		SchemaVersion:   nativeIdentitySchemaVersion,
		OutputDirectory: outputDirectory,
		GOOS:            runtime.GOOS,
		GOARCH:          runtime.GOARCH,
		Runtime:         observedRuntime,
		RuntimeSHA256:   observedRuntime.SHA256,
		Probes: []nativeProbe{
			clangProbe,
			gnProbe,
		},
	}
	for _, probe := range identity.Probes {
		if probe.Status != "ok" {
			return fmt.Errorf("could not observe native toolchain (%s): %s: %s", probe.Name, probe.Status, probe.Output)
		}
	}
	raw, err := json.MarshalIndent(identity, "", "  ")
	if err != nil {
		return err
	}
	directory := filepath.Join(srcDirectory, filepath.FromSlash(outputDirectory))
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(directory, nativeToolchainFileName), append(raw, '\n'), 0o644)
}

func writeNativeIdentityRecord(directory string, target Target, output, requestedRunner string, seedUpgrade bool) error {
	identity, err := staticNativeIdentityAt(directory, "HEAD")
	if err != nil {
		return err
	}
	targetName := getLibraryDirectoryName(target)
	toolchainPath := filepath.Join(directory, "naiveproxy", "src", filepath.FromSlash(getOutputDirectory(target)), nativeToolchainFileName)
	toolchain, err := os.ReadFile(toolchainPath)
	if err != nil {
		return fmt.Errorf("read observed native toolchain for %s: %w", targetName, err)
	}
	var observed nativeToolchainIdentity
	if err := json.Unmarshal(toolchain, &observed); err != nil {
		return fmt.Errorf("decode observed native toolchain for %s: %w", targetName, err)
	}
	if observed.SchemaVersion != nativeIdentitySchemaVersion || !hexDigest(observed.RuntimeSHA256) {
		return fmt.Errorf("observed native toolchain for %s has unknown input identity schema", targetName)
	}
	if observed.OutputDirectory != getOutputDirectory(target) {
		return fmt.Errorf("observed native toolchain for %s names output directory %q", targetName, observed.OutputDirectory)
	}
	recomputedRuntime, err := runtimeIdentityDigest(observed.Runtime)
	if err != nil || recomputedRuntime != observed.RuntimeSHA256 {
		return fmt.Errorf("observed native toolchain for %s has inconsistent runtime identity", targetName)
	}
	canonicalToolchain, err := json.Marshal(observed)
	if err != nil {
		return err
	}
	toolchainDigest := sha256.Sum256(canonicalToolchain)
	commit, err := gitNativeIdentityOutput(directory, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	attempt, err := strconv.Atoi(os.Getenv("GITHUB_RUN_ATTEMPT"))
	if err != nil || attempt <= 0 {
		return fmt.Errorf("producer attempt %q is not a positive GitHub run attempt", os.Getenv("GITHUB_RUN_ATTEMPT"))
	}
	repository := os.Getenv("GITHUB_REPOSITORY")
	workflowRef := os.Getenv("GITHUB_WORKFLOW_REF")
	headBranch := os.Getenv("GITHUB_HEAD_REF")
	if headBranch == "" {
		headBranch = os.Getenv("GITHUB_REF_NAME")
	}
	record := nativeIdentityRecord{
		SchemaVersion:        nativeIdentitySchemaVersion,
		Target:               targetName,
		SourceSHA256:         identity.SourceSHA256,
		RecipeSHA256:         identity.RecipeSHA256,
		RuntimeSHA256:        observed.RuntimeSHA256,
		ToolchainSHA256:      hex.EncodeToString(toolchainDigest[:]),
		Toolchain:            observed,
		ProducerRunID:        os.Getenv("GITHUB_RUN_ID"),
		ProducerRunAttempt:   attempt,
		ProducerCommit:       strings.TrimSpace(string(commit)),
		ProducerRepository:   repository,
		ProducerWorkflowRef:  workflowRef,
		ProducerWorkflowPath: workflowPathFromRef(repository, workflowRef),
		ProducerRef:          os.Getenv("GITHUB_REF"),
		ProducerEvent:        os.Getenv("GITHUB_EVENT_NAME"),
		ProducerHeadBranch:   headBranch,
		ProducerJob:          os.Getenv("GITHUB_JOB"),
		SeedUpgrade:          seedUpgrade,
		RequestedMacOSRunner: requestedRunner,
	}
	if err := validateNativeIdentityRecord(record, targetName); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(output) {
		output = filepath.Join(directory, output)
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
		return err
	}
	return os.WriteFile(output, append(raw, '\n'), 0o644)
}

var (
	identityEvent           string
	identityBase            string
	identityHead            string
	identityOutput          string
	identityRequestedRunner string
	identitySeedUpgrade     bool
)

var commandNativeIdentity = &cobra.Command{
	Use:   "native-identity",
	Short: "Compute or record authoritative native build inputs and observations",
}

var commandNativeIdentityClassify = &cobra.Command{
	Use:   "classify",
	Short: "Print fail-closed native build decision and input digests for a workflow event",
	Run: func(cmd *cobra.Command, args []string) {
		decision, err := classifyNativeChange(projectRoot, identityEvent, identityBase, identityHead)
		if err != nil {
			logFatalIdentity(err)
		}
		fmt.Printf("build_native=%t\n", decision.BuildNative)
		fmt.Printf("go_changed=%t\n", decision.GoChanged)
		fmt.Printf("native_reason=%s\n", decision.Reason)
		fmt.Printf("native_source_digest=%s\n", decision.Identity.SourceSHA256)
		fmt.Printf("native_recipe_digest=%s\n", decision.Identity.RecipeSHA256)
	},
}

var commandNativeIdentityRuntime = &cobra.Command{
	Use:   "runtime",
	Short: "Print a digest of the actual observed runner/toolchain environment",
	Run: func(cmd *cobra.Command, args []string) {
		identity := captureNativeRuntime()
		if identity.SHA256 == "" {
			logFatalIdentity(fmt.Errorf("failed to digest runtime identity"))
		}
		if identityOutput != "" {
			raw, err := json.MarshalIndent(identity, "", "  ")
			if err != nil {
				logFatalIdentity(err)
			}
			if err := os.WriteFile(identityOutput, append(raw, '\n'), 0o644); err != nil {
				logFatalIdentity(err)
			}
		}
		fmt.Printf("runtime_digest=%s\n", identity.SHA256)
	},
}

var commandNativeIdentityRecord = &cobra.Command{
	Use:   "record",
	Short: "Write the producer-bound native identity record for an artifact",
	Run: func(cmd *cobra.Command, args []string) {
		targets := parseTargets()
		if len(targets) != 1 {
			logFatalIdentity(fmt.Errorf("native identity record requires exactly one target"))
		}
		output := identityOutput
		if output == "" {
			output = nativeIdentityRecordPath(getLibraryDirectoryName(targets[0]))
		}
		if err := writeNativeIdentityRecord(projectRoot, targets[0], output, identityRequestedRunner, identitySeedUpgrade); err != nil {
			logFatalIdentity(err)
		}
	},
}

func logFatalIdentity(err error) {
	fmt.Fprintf(os.Stderr, "native-identity: %v\n", err)
	os.Exit(1)
}

func init() {
	mainCommand.AddCommand(commandNativeIdentity)
	commandNativeIdentity.AddCommand(commandNativeIdentityClassify, commandNativeIdentityRuntime, commandNativeIdentityRecord)
	commandNativeIdentityClassify.Flags().StringVar(&identityEvent, "event", "", "github.event_name")
	commandNativeIdentityClassify.Flags().StringVar(&identityBase, "base", "", "push before or pull_request base commit")
	commandNativeIdentityClassify.Flags().StringVar(&identityHead, "head", "HEAD", "candidate commit")
	commandNativeIdentityRuntime.Flags().StringVar(&identityOutput, "json", "", "optional path for the full observed runtime identity JSON")
	commandNativeIdentityRecord.Flags().StringVar(&identityOutput, "output", "", "record output path (relative to project root)")
	commandNativeIdentityRecord.Flags().StringVar(&identityRequestedRunner, "requested-macos-runner", "", "requested dispatch runner label, recorded for audit/reuse")
	commandNativeIdentityRecord.Flags().BoolVar(&identitySeedUpgrade, "seed-upgrade", false, "record that this producer was built by a transient legacy seed-upgrade dispatch")
}
