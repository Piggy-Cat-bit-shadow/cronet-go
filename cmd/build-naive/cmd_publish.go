package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var (
	publishBranch                  string
	publishTargets                 string
	publishPreviousRef             string
	publishArtifactManifest        string
	publishGoOnly                  bool
	publishValidateOnly            bool
	publishCandidateDir            string
	publishCandidateIdentityOutput string
	publishLinkReportDir           string
	publishProducerEvidence        string
	publishSeedUpgrade             bool
	publishNativeChangeTargets     string
	publishDryRun                  bool
)

// controlledPublishTargets is the only publish set this repository may relabel.
// A publish carries every other lib module at its previously published version,
// so adding or omitting one target here would silently mislabel old binary bytes.
var controlledPublishTargets = []string{
	"android_amd64",
	"android_arm64",
	"darwin_arm64",
	"ios_arm64",
	"windows_amd64",
}

var controlledArtifactNames = map[string]string{
	"android_amd64": "cronet-android-amd64",
	"android_arm64": "cronet-android-arm64",
	"darwin_arm64":  "cronet-darwin-arm64",
	"ios_arm64":     "cronet-ios-arm64",
	"windows_amd64": "cronet-windows-amd64",
}

var controlledNativeFiles = map[string]string{
	"android_amd64": "lib/android_amd64/libcronet.a",
	"android_arm64": "lib/android_arm64/libcronet.a",
	"darwin_arm64":  "lib/darwin_arm64/libcronet.a",
	"ios_arm64":     "lib/ios_arm64/libcronet.a",
	"windows_amd64": "lib/windows_amd64/libcronet.dll",
}

// requiredControlledArtifactFiles is the minimum file shape emitted by
// cmd/build-naive package for each controlled target. Checking these names in
// addition to the hashed inventory catches an artifact that carries only the
// large binary and silently inherits old headers or Go binding files.
func requiredControlledArtifactFiles(target string) []string {
	files := []string{
		"include/bidirectional_stream_c.h",
		"include/cronet.idl_c.h",
		"include/cronet_c.h",
		"include/cronet_export.h",
		"include/dummy.go",
		"include_cgo.go",
		"lib/" + target + "/go.mod",
		nativeIdentityRecordPath(target),
		controlledNativeFiles[target],
	}
	if target == "windows_amd64" {
		return append(files, "lib/"+target+"/libcronet.go")
	}
	return append(files,
		"lib/"+target+"/libcronet_cgo.go",
		"lib/"+target+"/libcronet_purego.go",
		"lib_"+target+"_cgo.go",
	)
}

var commandPublish = &cobra.Command{
	Use:   "publish",
	Short: "Commit to go branch and push",
	Run: func(cmd *cobra.Command, args []string) {
		publish()
	},
}

func init() {
	commandPublish.Flags().StringVar(&publishBranch, "branch", "go", "Target branch to publish to")
	commandPublish.Flags().StringVar(&publishTargets, "targets", "", "Comma-separated lib target directories refreshed by this build; must be the complete controlled jiejiebox set")
	commandPublish.Flags().StringVar(&publishPreviousRef, "previous-ref", "", "Git ref of the previous published tree used for carried-over libs (default origin/<branch>)")
	commandPublish.Flags().StringVar(&publishArtifactManifest, "artifact-manifest", "", "Verified artifact manifest emitted from the downloaded build artifacts (required)")
	commandPublish.Flags().BoolVar(&publishGoOnly, "go-only", false, "Publish only a root Go source update: require unchanged native inputs and byte-identical controlled native payloads versus the previous published tree, and keep all existing lib versions")
	commandPublish.Flags().BoolVar(&publishValidateOnly, "validate-only", false, "Validate the go-only candidate and materialize it locally; never stage, commit, tag, or push")
	commandPublish.Flags().StringVar(&publishCandidateDir, "candidate-dir", "", "Optional new directory for a validate-only candidate worktree (kept for Go link checks)")
	commandPublish.Flags().StringVar(&publishCandidateIdentityOutput, "candidate-identity-output", "", "Optional validate-only JSON receipt binding candidate source/recipe/payloads for link reports")
	commandPublish.Flags().StringVar(&publishLinkReportDir, "link-report-dir", "", "Directory of five successful link reports required before a real go-only publish writes any ref")
	commandPublish.Flags().StringVar(&publishProducerEvidence, "producer-evidence", "", "JSON file containing the selected producer run and jobs fetched independently from GitHub Actions")
	commandPublish.Flags().BoolVar(&publishSeedUpgrade, "seed-upgrade", false, "One-time legacy migration: accept freshly built current-run records with the same five payload bytes and no prior identity records")
	commandPublish.Flags().StringVar(&publishNativeChangeTargets, "native-change-targets", "", "Optional normal native refresh declaration: comma-separated exact controlled targets whose native payloads must change; every other controlled native payload must stay byte-identical. Empty keeps the strict all-five-changed rule")
	commandPublish.Flags().BoolVar(&publishDryRun, "dry-run", false, "Validate a declared normal native refresh and print its receipt in a disposable local worktree; never commits to a branch, creates staging/tag refs, or pushes; requires non-empty --native-change-targets and current-run evidence")
	mainCommand.AddCommand(commandPublish)
}

func publish() {
	log.Printf("Publishing to %s branch...", publishBranch)
	nativeChangeTargets, err := parseNativeChangeTargets(publishNativeChangeTargets)
	if err != nil {
		log.Fatalf("invalid --native-change-targets: %v", err)
	}
	if err := validatePublishOptionCombinations(publishGoOnly, publishValidateOnly, publishSeedUpgrade, publishDryRun, nativeChangeTargets); err != nil {
		log.Fatalf("invalid publish options: %v", err)
	}
	if publishSeedUpgrade && (os.Getenv("NATIVE_IDENTITY_RUN_ID") == "" || os.Getenv("NATIVE_IDENTITY_RUN_ID") != os.Getenv("GITHUB_RUN_ID")) {
		log.Fatal("seed-upgrade requires artifacts produced by the current GitHub run, not a historical reuse")
	}
	if len(nativeChangeTargets) > 0 {
		if err := validateNativeChangeRunIdentity(os.Getenv("NATIVE_IDENTITY_RUN_ID"), os.Getenv("GITHUB_RUN_ID")); err != nil {
			log.Fatalf("refusing declared native refresh: %v", err)
		}
		log.Printf("Declared native change targets: %s", strings.Join(nativeChangeTargets, " "))
	}

	mainCommit := strings.TrimSpace(runCommandOutput(projectRoot, "git", "rev-parse", "HEAD"))
	// The module paths stay those of the upstream project: consumers pin github.com/sagernet/cronet-go
	// and replace it with this repository, and a replacement module has to declare the path it is
	// replaced *as*. The repository that hosts the commits is a different question, and publishing
	// answers it with the environment below rather than by renaming the module.
	modulePath := readModulePath(projectRoot)
	environment := publishEnvironment(projectRoot, modulePath)

	requestedTargets, err := parsePublishTargets(publishTargets)
	if err != nil {
		log.Fatalf("invalid --targets: %v", err)
	}
	if err := validateControlledPublishTargets(requestedTargets); err != nil {
		log.Fatalf("refusing publish: %v", err)
	}
	manifestPath := strings.TrimSpace(publishArtifactManifest)
	if manifestPath == "" {
		log.Fatal("refusing publish: --artifact-manifest is required for the controlled target set")
	}
	if !filepath.IsAbs(manifestPath) {
		manifestPath = filepath.Join(projectRoot, manifestPath)
	}
	if err := validateControlledArtifactManifest(manifestPath, projectRoot, mainCommit); err != nil {
		log.Fatalf("refusing publish: invalid artifact manifest: %v", err)
	}
	if err := validateNativeIdentityEvidence(projectRoot, os.Getenv("NATIVE_IDENTITY_RUN_ID"), os.Getenv("GITHUB_RUN_ID"), publishProducerEvidence); err != nil {
		log.Fatalf("refusing publish: invalid native identity evidence: %v", err)
	}
	// Empty --targets is rejected above. Every successful path is a controlled
	// partial publish with an explicit five-target list.
	partialPublish := true
	previousRef := strings.TrimSpace(publishPreviousRef)
	if partialPublish && previousRef == "" {
		previousRef = "origin/" + publishBranch
	}
	if partialPublish && !gitRefAvailable(projectRoot, previousRef) {
		log.Fatalf("previous published ref %q is not available; fetch it before publishing with --targets", previousRef)
	}
	expectedPreviousTip, err := remoteBranchTip(projectRoot, publishBranch)
	if err != nil {
		log.Fatalf("failed to read previous published tip: %v", err)
	}
	if expectedPreviousTip != "" {
		previousCommit := strings.TrimSpace(runCommandOutput(projectRoot, "git", "rev-parse", previousRef+"^{commit}"))
		if err := validatePreviousPublishedTip(previousRef, previousCommit, publishBranch, expectedPreviousTip); err != nil {
			log.Fatal(err)
		}
	}
	if len(nativeChangeTargets) > 0 && expectedPreviousTip == "" {
		log.Fatal("refusing declared native refresh: no previously published go tip is available for the required byte comparison")
	}
	if publishGoOnly {
		if expectedPreviousTip == "" {
			log.Fatal("refusing go-only publish: no previous published tree is available for native identity proof")
		}
		if err := validateGoOnlyPublishEvidence(projectRoot, mainCommit, previousRef, manifestPath); err != nil {
			log.Fatalf("refusing go-only publish: %v", err)
		}
	}
	if publishValidateOnly {
		candidate, cleanup, err := materializeValidatedGoOnlyCandidate(projectRoot, previousRef, requestedTargets, publishCandidateDir)
		if err != nil {
			log.Fatalf("refusing validate-only: %v", err)
		}
		if cleanup != nil {
			defer cleanup()
		}
		if strings.TrimSpace(publishCandidateIdentityOutput) != "" {
			if err := writeNativeCandidateIdentity(publishCandidateIdentityOutput, projectRoot, mainCommit, previousRef); err != nil {
				log.Fatalf("refusing validate-only: cannot write candidate identity receipt: %v", err)
			}
		}
		log.Printf("VALIDATE-ONLY: candidate ready at %s; no ref was changed", candidate)
		return
	}
	if publishGoOnly {
		if err := validateGoOnlyLinkReports(publishLinkReportDir, projectRoot, mainCommit, previousRef); err != nil {
			log.Fatalf("refusing go-only publish: %v", err)
		}
	}

	temporaryDirectory, err := os.MkdirTemp("", "cronet-go-publish-")
	if err != nil {
		log.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() {
		runCommand(projectRoot, "git", "worktree", "remove", "--force", temporaryDirectory)
		os.RemoveAll(temporaryDirectory)
	}()

	runCommand(projectRoot, "git", "worktree", "add", temporaryDirectory, "HEAD")

	// === Step 1: Push main module + lib submodules ===
	log.Print("Step 1: Publishing main module and lib submodules...")

	if partialPublish {
		// A partial publish carries every library it did not rebuild at its previous published
		// version. Start that half of the module tree from the previously published commit, not
		// from main: main's checked-in lib/ is a mixture of older generations. HEAD still supplies
		// the Go sources and other module files for the new commit.
		runCommand(temporaryDirectory, "git", "restore", "--source="+previousRef, "--staged", "--worktree", "--", "lib", "all", "include", "include_cgo.go")
		availableTargets, err := libTargetDirectories(temporaryDirectory)
		if err != nil {
			log.Fatalf("failed to read previous lib targets: %v", err)
		}
		if err := validatePublishTargets(availableTargets, requestedTargets); err != nil {
			log.Fatalf("invalid --targets: %v", err)
		}
		if publishGoOnly {
			// The proof above requires the freshly built controlled native
			// payloads to be byte-identical to previousRef. Do not overlay the
			// re-generated metadata/headers: a go-only update changes only the
			// root module source and keeps the existing lib modules untouched.
			log.Print("Go-only publish: retaining previous published lib/include tree")
		} else {
			for _, target := range requestedTargets {
				copyDirectory(filepath.Join(projectRoot, "lib", target), filepath.Join(temporaryDirectory, "lib", target))
			}
			copyDirectory(filepath.Join(projectRoot, "include"), filepath.Join(temporaryDirectory, "include"))
			copyFile(filepath.Join(projectRoot, "include_cgo.go"), filepath.Join(temporaryDirectory, "include_cgo.go"))
		}
	} else {
		copyDirectory(filepath.Join(projectRoot, "lib"), filepath.Join(temporaryDirectory, "lib"))
		copyDirectory(filepath.Join(projectRoot, "include"), filepath.Join(temporaryDirectory, "include"))
		copyFile(filepath.Join(projectRoot, "include_cgo.go"), filepath.Join(temporaryDirectory, "include_cgo.go"))
	}

	// Use -f (force add) to include .gitignore'd files
	runCommand(temporaryDirectory, "git", "add", "-f", "-A")

	// The manifest names five artifacts, but only files that truly differ from
	// the previous published tree are refreshed. Refuse any drift before a push.
	refreshedTargets := changedLibraryTargetsFrom(temporaryDirectory, previousRef)
	var nativePayloads []nativePayloadEvidence
	nativeRefreshMode := ""
	if publishGoOnly {
		if len(refreshedTargets) != 0 {
			log.Fatalf("refusing go-only publish: staged changes under lib targets %s; native libraries must stay at %s", strings.Join(refreshedTargets, ", "), previousRef)
		}
		if err := validateGoOnlyStagedTree(temporaryDirectory, previousRef); err != nil {
			log.Fatalf("refusing go-only publish: %v", err)
		}
	} else {
		if err := validateRefreshedTargets(requestedTargets, refreshedTargets); err != nil {
			log.Fatalf("refusing publish: %v", err)
		}
		if publishSeedUpgrade {
			if err := validateLegacySeedUpgradeEvidence(temporaryDirectory, previousRef, publishProducerEvidence, os.Getenv("NATIVE_IDENTITY_RUN_ID"), os.Getenv("GITHUB_RUN_ID")); err != nil {
				log.Fatalf("refusing seed-upgrade: %v", err)
			}
			nativePayloads, err = observeNativeRefreshPayloads(temporaryDirectory, previousRef)
			if err != nil {
				log.Fatalf("refusing seed-upgrade: cannot build native generation receipt: %v", err)
			}
			nativeRefreshMode = nativeRefreshModeSeed
		} else if len(nativeChangeTargets) > 0 {
			nativePayloads, err = validateExplicitNativeRefreshEvidence(temporaryDirectory, previousRef, nativeChangeTargets,
				os.Getenv("NATIVE_IDENTITY_RUN_ID"), os.Getenv("GITHUB_RUN_ID"), publishProducerEvidence)
			if err != nil {
				log.Fatalf("refusing declared native refresh: %v", err)
			}
			nativeRefreshMode = nativeRefreshModeExplicit
		} else {
			nativePayloads, err = validateNativeRefreshEvidenceForTargets(temporaryDirectory, previousRef, nil)
			if err != nil {
				log.Fatalf("refusing publish: %v", err)
			}
			nativeRefreshMode = nativeRefreshModeFull
		}
	}

	var generationReceipt nativeGenerationReceipt
	if !publishGoOnly {
		generationReceipt, err = buildNativeGenerationReceipt(temporaryDirectory, mainCommit, expectedPreviousTip,
			nativeRefreshMode, nativeChangeTargets, nativePayloads)
		if err != nil {
			log.Fatalf("refusing publish: invalid native generation receipt: %v", err)
		}
		if publishDryRun {
			raw, err := json.MarshalIndent(generationReceipt, "", "  ")
			if err != nil {
				log.Fatalf("refusing dry-run: cannot encode native generation receipt: %v", err)
			}
			log.Printf("DRY-RUN: declared native change set validated; no ref was changed\n%s", raw)
			return
		}
		if err := writeNativeGenerationReceipt(temporaryDirectory, generationReceipt); err != nil {
			log.Fatalf("refusing publish: cannot write native generation receipt: %v", err)
		}
		runCommand(temporaryDirectory, "git", "add", "-f", "-A")
		log.Printf("Native generation receipt: %s (mode=%s; verified changed=%s; byte-identical=%s)", nativeGenerationReceiptPath,
			generationReceipt.Mode, strings.Join(nativeChangeTargets, ","), strings.Join(generationReceipt.ByteIdenticalNativeTargets, ","))
	}

	commitMessage := fmt.Sprintf("Build from %s", mainCommit[:8])
	if publishGoOnly {
		commitMessage += "\n\nGo-only update: native libraries, include files and lib module versions unchanged from " + previousRef
	} else if publishSeedUpgrade {
		commitMessage += "\n\nIdentity-only legacy seed upgrade: five native payloads byte-identical to " + previousRef + " and observed-identity evidence added by a fresh completed producer run"
	} else if len(nativeChangeTargets) > 0 {
		commitMessage += "\n\nDeclared native change targets verified changed: " + strings.Join(nativeChangeTargets, ", ")
		if len(generationReceipt.ByteIdenticalNativeTargets) > 0 {
			commitMessage += "\nByte-identical native payloads retained from " + previousRef + ": " + strings.Join(generationReceipt.ByteIdenticalNativeTargets, ", ")
		} else {
			commitMessage += "\nNo controlled native payload was byte-identical to " + previousRef
		}
		commitMessage += "\nAll five controlled lib modules carry new current-run identity records; declaration recorded in " + nativeGenerationReceiptPath
	} else if len(refreshedTargets) > 0 {
		commitMessage += "\n\nRebuilt native libraries: " + strings.Join(refreshedTargets, ", ")
	}
	runCommand(temporaryDirectory, "git", "commit", "-m", commitMessage)

	firstCommit := strings.TrimSpace(runCommandOutput(temporaryDirectory, "git", "rev-parse", "HEAD"))
	commitTime := getCommitTime(temporaryDirectory, firstCommit)
	allTargets, err := libTargetDirectories(temporaryDirectory)
	if err != nil {
		log.Fatalf("failed to read lib targets: %v", err)
	}

	// The lib submodules have no tags of their own - a tag such as v0.0.1-143.0.7499.109-2 belongs to
	// the root module - so their canonical pseudo-version is always the v0.0.0 form.
	libVersion := formatPseudoVersion(commitTime, firstCommit)

	previousVersions, err := parseLibraryVersionsFromAllGoMod(filepath.Join(temporaryDirectory, "all", "go.mod"), modulePath)
	if err != nil {
		log.Fatalf("failed to read previous lib versions: %v", err)
	}
	libVersions, err := libraryVersionsForPublish(allTargets, refreshedTargets, libVersion, previousVersions)
	if err != nil {
		log.Fatalf("failed to build published lib versions: %v", err)
	}
	if err := validateLibraryVersionMapping(allTargets, refreshedTargets, libVersion, previousVersions, libVersions); err != nil {
		log.Fatalf("refusing publish: %v", err)
	}

	// Nothing has been written to the consuming branch. Stage the first commit
	// on a disposable ref so the go command can resolve its canonical version;
	// only the fully generated and verified second commit may update the
	// published branch, through one lease-protected push below.
	stagingBranch := "publish-staging-" + firstCommit[:12]
	runCommand(temporaryDirectory, "git", "push", "--force", "origin", "HEAD:refs/heads/"+stagingBranch)
	defer func() {
		cleanup := exec.Command("git", "push", "origin", ":refs/heads/"+stagingBranch)
		cleanup.Dir = projectRoot
		if output, err := cleanup.CombinedOutput(); err != nil {
			log.Printf("warning: could not delete staging ref %s: %v (%s)", stagingBranch, err, strings.TrimSpace(string(output)))
		}
	}()

	// The root module does carry tags, so its pseudo-version has to be built on the highest tag that is
	// reachable from the commit. v0.0.0-<time>-<sha> is not that version: it sorts *below* the
	// v0.0.1-<chromium>-<n>.0.<time>-<sha> pin a consumer already holds, and a module graph that mixes
	// the two would keep the older commit and silently ignore this build. Ask the go command, which
	// computes the canonical version and, in doing so, proves the pushed commit is fetchable.
	rootVersion := resolveModuleVersion(temporaryDirectory, environment, modulePath, firstCommit)

	if publishGoOnly {
		log.Printf("First commit: %s, root module %s, existing lib versions retained", firstCommit[:12], rootVersion)
	} else {
		log.Printf("First commit: %s, root module %s, lib submodules %s", firstCommit[:12], rootVersion, libVersion)
	}

	// === Step 2: Generate and push all package ===
	log.Print("Step 2: Generating all package...")

	libDirectory := filepath.Join(temporaryDirectory, "lib")
	if len(allTargets) == 0 {
		log.Fatal("no lib directories found")
	}

	generateAllPackage(temporaryDirectory, modulePath, rootVersion, allTargets, libVersions)

	// Pin every refreshed lib submodule at the root module version it is published with. The submodules
	// do not import the root module, but a consumer that fetches a lib module alone then still sees
	// which binding release it belongs to. A go-only update leaves every lib module exactly as it
	// was published: changing a go.mod inside an already versioned module would mutate its identity.
	if publishGoOnly {
		log.Print("Go-only publish: keeping all existing lib submodule files and versions")
	} else {
		fixLibSubmoduleVersions(libDirectory, refreshedTargets, rootVersion)
	}

	allDirectory := filepath.Join(temporaryDirectory, "all")
	runGoModTidy(allDirectory, environment)

	// tidy is allowed to choose versions; it is not allowed to choose a different one than the
	// commit that was just pushed. If it did, the branch would advertise a revision it was not built
	// from, which is exactly the situation that this step exists to rule out.
	assertSelectedVersion(allDirectory, environment, modulePath, rootVersion)

	runCommand(temporaryDirectory, "git", "add", "-f", "-A")
	runCommand(temporaryDirectory, "git", "commit", "-m", fmt.Sprintf("Generate all package for %s", rootVersion))
	secondCommit := strings.TrimSpace(runCommandOutput(temporaryDirectory, "git", "rev-parse", "HEAD"))
	runCommand(temporaryDirectory, "git", "push", "--force", "origin", "HEAD:refs/heads/"+stagingBranch)

	var publishedVersion string
	err = pushPublishedTreeAfterValidation(temporaryDirectory, publishBranch, expectedPreviousTip, func() error {
		finalVersions, err := parseLibraryVersionsFromAllGoMod(filepath.Join(allDirectory, "go.mod"), modulePath)
		if err != nil {
			return fmt.Errorf("read final all/go.mod: %w", err)
		}
		if err := validateLibraryVersionMapping(allTargets, refreshedTargets, libVersion, previousVersions, finalVersions); err != nil {
			return fmt.Errorf("final all/go.mod mapping: %w", err)
		}
		version, err := resolveModuleVersionChecked(temporaryDirectory, environment, modulePath, secondCommit)
		if err != nil {
			return err
		}
		publishedVersion = version
		return nil
	})
	if err != nil {
		log.Fatalf("refusing publish: %v", err)
	}

	log.Printf("Published %s branch at %s", publishBranch, secondCommit)
	log.Printf("  root module %s", publishedVersion)
	if publishGoOnly {
		log.Print("  go-only update: existing lib submodule versions retained")
	} else {
		log.Printf("  lib submodules %s", libVersion)
	}
	log.Printf("  native targets: %s", strings.Join(allTargets, " "))
	if len(nativeChangeTargets) > 0 {
		log.Printf("  declared native change targets verified changed: %s", strings.Join(nativeChangeTargets, " "))
		log.Printf("  byte-identical native payloads retained: %s", strings.Join(generationReceipt.ByteIdenticalNativeTargets, " "))
		log.Printf("  native generation receipt: %s (all five controlled lib modules refreshed with current-run identities)", nativeGenerationReceiptPath)
	} else if len(refreshedTargets) > 0 {
		log.Printf("  rebuilt in this run: %s", strings.Join(refreshedTargets, " "))
	}
}

// parsePublishTargets reads the explicit list of lib directories refreshed by this publish.
// An empty list keeps the legacy behaviour: every lib in the checkout is published at the new
// version.
func parsePublishTargets(raw string) ([]string, error) {
	var targets []string
	seen := make(map[string]bool)
	for _, field := range strings.Split(raw, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		if strings.ContainsAny(field, `/\`) || field == "." || field == ".." {
			return nil, fmt.Errorf("invalid target %q", field)
		}
		if seen[field] {
			continue
		}
		seen[field] = true
		targets = append(targets, field)
	}
	sort.Strings(targets)
	return targets, nil
}

// validateControlledPublishTargets is the command-line gate for the `go`
// branch. The five targets are the only sources this fork has repeatedly built
// and verified; carrying any other set risks assigning the new pseudo-version
// to old native bytes.
func validateControlledPublishTargets(requested []string) error {
	if len(requested) == 0 {
		return fmt.Errorf("--targets is required; publishing every lib in the checkout is refused")
	}
	// parsePublishTargets sorts, but accept an unsorted explicit list from direct
	// callers/tests too and compare the set.
	sortedRequested := append([]string(nil), requested...)
	sort.Strings(sortedRequested)
	if strings.Join(sortedRequested, ",") != strings.Join(controlledPublishTargets, ",") {
		return fmt.Errorf("--targets must be exactly the complete controlled jiejiebox set %q, got %q",
			strings.Join(controlledPublishTargets, ","), strings.Join(sortedRequested, ","))
	}
	return nil
}

func validateRefreshedTargets(requested, actualChanged []string) error {
	want := append([]string(nil), requested...)
	got := append([]string(nil), actualChanged...)
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return fmt.Errorf("artifact manifest requests targets %q, but staged artifacts actually refresh %q",
			strings.Join(want, ","), strings.Join(got, ","))
	}
	return nil
}

type artifactManifestFile struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type artifactManifestEntry struct {
	Artifact string                          `json:"artifact"`
	Target   string                          `json:"target"`
	Files    map[string]artifactManifestFile `json:"files"`
}

type controlledArtifactManifest struct {
	SchemaVersion    int                     `json:"schema_version"`
	Profile          string                  `json:"profile"`
	SourceCommit     string                  `json:"source_commit"`
	ChromiumBaseline string                  `json:"chromium_baseline"`
	Artifacts        []artifactManifestEntry `json:"artifacts"`
}

func validateControlledArtifactManifest(manifestPath, projectRoot, expectedCommit string) error {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	var manifest controlledArtifactManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("decode manifest: %w", err)
	}
	if manifest.SchemaVersion != 1 {
		return fmt.Errorf("unsupported schema_version %d", manifest.SchemaVersion)
	}
	if manifest.Profile != "jiejiebox" {
		return fmt.Errorf("profile %q is build-only; only profile jiejiebox may publish the controlled set", manifest.Profile)
	}
	source := strings.ToLower(manifest.SourceCommit)
	sourceBytes, decodeErr := hex.DecodeString(source)
	if decodeErr != nil || len(sourceBytes) != 20 || len(manifest.SourceCommit) != 40 {
		return fmt.Errorf("source_commit %q is not a full 40-hex commit", manifest.SourceCommit)
	}
	if source != strings.ToLower(expectedCommit) {
		return fmt.Errorf("source_commit %s does not match checked-out source %s", manifest.SourceCommit, expectedCommit)
	}
	if strings.TrimSpace(manifest.ChromiumBaseline) == "" {
		return fmt.Errorf("chromium_baseline is empty")
	}
	if len(manifest.Artifacts) != len(controlledPublishTargets) {
		return fmt.Errorf("manifest carries %d artifacts, need exactly %d controlled targets", len(manifest.Artifacts), len(controlledPublishTargets))
	}
	entered := make(map[string]bool, len(manifest.Artifacts))
	for _, artifact := range manifest.Artifacts {
		if entered[artifact.Target] {
			return fmt.Errorf("target %q appears more than once", artifact.Target)
		}
		wantArtifact, allowed := controlledArtifactNames[artifact.Target]
		if !allowed {
			return fmt.Errorf("unexpected target %q", artifact.Target)
		}
		entered[artifact.Target] = true
		if artifact.Artifact != wantArtifact {
			return fmt.Errorf("target %s names artifact %q, want %q", artifact.Target, artifact.Artifact, wantArtifact)
		}
		requiredNative, ok := artifact.Files[controlledNativeFiles[artifact.Target]]
		if !ok {
			return fmt.Errorf("target %s is a partial artifact: missing required native payload %s", artifact.Target, controlledNativeFiles[artifact.Target])
		}
		if requiredNative.Bytes < 1024*1024 {
			return fmt.Errorf("target %s native payload is too small: %d bytes", artifact.Target, requiredNative.Bytes)
		}
		for _, requiredFile := range requiredControlledArtifactFiles(artifact.Target) {
			if _, ok := artifact.Files[requiredFile]; !ok {
				return fmt.Errorf("target %s is a partial artifact: manifest is missing required file %s", artifact.Target, requiredFile)
			}
		}
		if len(artifact.Files) == 0 {
			return fmt.Errorf("target %s has an empty artifact manifest", artifact.Target)
		}
		for relative, recorded := range artifact.Files {
			if relative == "" || strings.HasPrefix(relative, "/") || strings.Contains(relative, `\`) {
				return fmt.Errorf("target %s has unsafe artifact path %q", artifact.Target, relative)
			}
			for _, component := range strings.Split(relative, "/") {
				if component == "" || component == "." || component == ".." {
					return fmt.Errorf("target %s has unsafe artifact path %q", artifact.Target, relative)
				}
			}
			if strings.HasPrefix(relative, "lib/") && !strings.HasPrefix(relative, "lib/"+artifact.Target+"/") {
				return fmt.Errorf("target %s manifest lists another target's path %q", artifact.Target, relative)
			}
			digest, err := hex.DecodeString(recorded.SHA256)
			if err != nil || len(digest) != sha256.Size {
				return fmt.Errorf("target %s file %s has invalid sha256 %q", artifact.Target, relative, recorded.SHA256)
			}
			path := filepath.Join(projectRoot, filepath.FromSlash(relative))
			contents, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("target %s is a partial artifact: cannot read %s: %w", artifact.Target, relative, err)
			}
			if int64(len(contents)) != recorded.Bytes {
				return fmt.Errorf("target %s file %s has %d bytes, manifest says %d", artifact.Target, relative, len(contents), recorded.Bytes)
			}
			actual := sha256.Sum256(contents)
			if !strings.EqualFold(hex.EncodeToString(actual[:]), recorded.SHA256) {
				return fmt.Errorf("target %s file %s SHA-256 mismatch: got %x, manifest says %s", artifact.Target, relative, actual, recorded.SHA256)
			}
		}
	}
	for _, target := range controlledPublishTargets {
		if !entered[target] {
			return fmt.Errorf("manifest is missing required target %s", target)
		}
	}
	return nil
}

func validateLibraryVersionMapping(allTargets, refreshed []string, newVersion string, previous, actual map[string]string) error {
	expected, err := libraryVersionsForPublish(allTargets, refreshed, newVersion, previous)
	if err != nil {
		return err
	}
	if len(actual) != len(allTargets) {
		return fmt.Errorf("version mapping has %d entries for %d lib targets", len(actual), len(allTargets))
	}
	for _, target := range allTargets {
		if actual[target] != expected[target] {
			return fmt.Errorf("lib/%s maps to %q, want %q (refreshed=%t)", target, actual[target], expected[target], containsTarget(refreshed, target))
		}
	}
	return nil
}

func containsTarget(targets []string, target string) bool {
	for _, candidate := range targets {
		if candidate == target {
			return true
		}
	}
	return false
}

func libTargetDirectories(directory string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(directory, "lib"))
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, entry := range entries {
		if entry.IsDir() {
			targets = append(targets, entry.Name())
		}
	}
	sort.Strings(targets)
	return targets, nil
}

func validatePublishTargets(available, requested []string) error {
	known := make(map[string]bool, len(available))
	for _, target := range available {
		known[target] = true
	}
	for _, target := range requested {
		if !known[target] {
			return fmt.Errorf("unknown lib target %q", target)
		}
	}
	return nil
}

func parseLibraryVersionsFromAllGoMod(path, modulePath string) (map[string]string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	prefix := modulePath + "/lib/"
	versions := make(map[string]string)
	for _, line := range strings.Split(string(content), "\n") {
		if index := strings.Index(line, "//"); index >= 0 {
			line = line[:index]
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || !strings.HasPrefix(fields[0], prefix) {
			continue
		}
		target := strings.TrimPrefix(fields[0], prefix)
		if target == "" || strings.Contains(target, "/") {
			continue
		}
		versions[target] = fields[1]
	}
	if len(versions) == 0 {
		return nil, fmt.Errorf("%s has no %s/lib/* requirements", path, modulePath)
	}
	return versions, nil
}

// libraryVersionsForPublish assigns the new version only to the libs this publish refreshes.
// Every other lib keeps the version it had in the previous published tree, so all/go.mod keeps
// pointing a consumer at the bytes that were actually built for that module version.
func libraryVersionsForPublish(allTargets, refreshed []string, newVersion string, previous map[string]string) (map[string]string, error) {
	refreshedSet := make(map[string]bool, len(refreshed))
	for _, target := range refreshed {
		refreshedSet[target] = true
	}
	available := make(map[string]bool, len(allTargets))
	for _, target := range allTargets {
		available[target] = true
	}
	for target := range refreshedSet {
		if !available[target] {
			return nil, fmt.Errorf("unknown lib target %q", target)
		}
	}
	versions := make(map[string]string, len(allTargets))
	for _, target := range allTargets {
		if refreshedSet[target] {
			versions[target] = newVersion
			continue
		}
		oldVersion, ok := previous[target]
		if !ok || oldVersion == "" {
			return nil, fmt.Errorf("no previous version for carried-over lib/%s", target)
		}
		versions[target] = oldVersion
	}
	return versions, nil
}

func gitRefAvailable(directory, ref string) bool {
	command := exec.Command("git", "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	command.Dir = directory
	return command.Run() == nil
}

// readModulePath returns the module path declared by the go.mod at the project root.
func readModulePath(directory string) string {
	content, err := os.ReadFile(filepath.Join(directory, "go.mod"))
	if err != nil {
		log.Fatalf("failed to read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "module "))
		}
	}
	log.Fatal("go.mod has no module directive")
	return ""
}

// repositoryOfModule returns the repository that hosts a module path, e.g. github.com/sagernet/cronet-go
// for github.com/sagernet/cronet-go/lib/linux_amd64.
func repositoryOfModule(modulePath string) string {
	parts := strings.Split(modulePath, "/")
	if len(parts) < 3 || parts[0] != "github.com" {
		return ""
	}
	return strings.Join(parts[:3], "/")
}

// repositoryFromRemote returns the repository the origin remote points at, or "" when the remote is
// not a repository path this tool can name (a local path, for example).
func repositoryFromRemote(directory string) string {
	remote := strings.TrimSpace(runCommandOutput(directory, "git", "remote", "get-url", "origin"))
	if remote == "" {
		return ""
	}
	if strings.HasPrefix(remote, "git@") {
		remote = strings.TrimPrefix(remote, "git@")
		remote = strings.Replace(remote, ":", "/", 1)
	} else if index := strings.Index(remote, "://"); index >= 0 {
		remote = remote[index+3:]
		if index := strings.Index(remote, "@"); index >= 0 {
			remote = remote[index+1:]
		}
	}
	remote = strings.TrimSuffix(remote, ".git")
	remote = strings.TrimSuffix(remote, "/")
	parts := strings.Split(remote, "/")
	if len(parts) < 3 || parts[0] != "github.com" {
		return ""
	}
	return strings.Join(parts[:3], "/")
}

// publishEnvironment returns the environment the go command runs under while publishing.
//
// The released versions do not exist yet, so they cannot be fetched from a module proxy: the go
// command has to talk to the repository directly. When this repository is a fork, the module paths
// still name the upstream project, and the upstream repository does not have the commits that were
// just pushed to the fork - which is the "unknown revision" that used to fail go mod tidy here. The
// git configuration below resolves the upstream module path against the repository that actually
// publishes it, without changing what the published go.mod files say.
func publishEnvironment(directory, modulePath string) []string {
	environment := append(os.Environ(),
		"GOPROXY=direct",
		"GOSUMDB=off",
		"GOFLAGS=-mod=mod",
		"GIT_TERMINAL_PROMPT=0",
	)

	moduleRepository := repositoryOfModule(modulePath)
	originRepository := repositoryFromRemote(directory)
	if originRepository == "" || moduleRepository == "" || originRepository == moduleRepository {
		return environment
	}

	log.Printf("Module path %s is served by %s, but this checkout publishes it from %s", moduleRepository, moduleRepository, originRepository)
	return append(environment,
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=url.https://"+originRepository+".insteadOf",
		"GIT_CONFIG_VALUE_0=https://"+moduleRepository,
	)
}

// resolveModuleVersion asks the go command for the canonical version of a commit, and fails the
// publish when the commit cannot be resolved at all.
func resolveModuleVersion(directory string, environment []string, modulePath, revision string) string {
	version, err := resolveModuleVersionChecked(directory, environment, modulePath, revision)
	if err != nil {
		log.Fatal(err)
	}
	return version
}

func resolveModuleVersionChecked(directory string, environment []string, modulePath, revision string) (string, error) {
	log.Printf("Resolving %s@%s...", modulePath, revision[:12])
	command := exec.Command("go", "mod", "download", "-json", modulePath+"@"+revision)
	command.Dir = directory
	command.Env = environment
	command.Stderr = os.Stderr
	raw, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("resolve %s@%s: %w", modulePath, revision, err)
	}
	output := string(raw)
	var download struct {
		Version string
		Error   string
	}
	if err := json.Unmarshal(raw, &download); err != nil {
		return "", fmt.Errorf("parse go mod download output for %s@%s: %w\n%s", modulePath, revision, err, output)
	}
	if download.Error != "" {
		return "", fmt.Errorf("resolve %s@%s: %s", modulePath, revision, download.Error)
	}
	if download.Version == "" {
		return "", fmt.Errorf("go mod download returned no version for %s@%s:\n%s", modulePath, revision, output)
	}
	return download.Version, nil
}

func remoteBranchTip(directory, branch string) (string, error) {
	command := exec.Command("git", "ls-remote", "--heads", "origin", "refs/heads/"+branch)
	command.Dir = directory
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("git ls-remote %s: %w", branch, err)
	}
	fields := strings.Fields(string(output))
	if len(fields) == 0 {
		return "", nil
	}
	if len(fields) < 2 || fields[1] != "refs/heads/"+branch {
		return "", fmt.Errorf("unexpected ls-remote output for %s: %q", branch, string(output))
	}
	return fields[0], nil
}

func validatePreviousPublishedTip(previousRef, previousCommit, publishBranch, expectedPreviousTip string) error {
	if expectedPreviousTip != "" && previousCommit != expectedPreviousTip {
		return fmt.Errorf("previous-ref %q is %s but origin/%s is %s; fetch/archive the actual published tip before publishing",
			previousRef, previousCommit, publishBranch, expectedPreviousTip)
	}
	return nil
}

// pushPublishedTreeAfterValidation is the only writer of the consuming branch.
// It runs the final validation callback first, re-reads the old remote tip,
// and then performs one lease-protected push. If validation fails, is
// cancelled, or another writer moved the branch, official go does not change.
func pushPublishedTreeAfterValidation(directory, publishBranch, expectedPreviousTip string, validate func() error) error {
	if validate != nil {
		if err := validate(); err != nil {
			return err
		}
	}
	currentTip, err := remoteBranchTip(directory, publishBranch)
	if err != nil {
		return fmt.Errorf("re-read published tip before final push: %w", err)
	}
	if currentTip != expectedPreviousTip {
		return fmt.Errorf("published tip changed from %q to %q while staging; refusing to overwrite newer work", expectedPreviousTip, currentTip)
	}
	command := exec.Command("git", "push", "--force-with-lease=refs/heads/"+publishBranch+":"+expectedPreviousTip,
		"origin", "HEAD:refs/heads/"+publishBranch)
	command.Dir = directory
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("atomic update of %s failed: %w", publishBranch, err)
	}
	return nil
}

func formatPseudoVersion(commitTime time.Time, commitHash string) string {
	timestamp := commitTime.UTC().Format("20060102150405")
	return fmt.Sprintf("v0.0.0-%s-%s", timestamp, commitHash[:12])
}

func getCommitTime(directory, commitHash string) time.Time {
	output := runCommandOutput(directory, "git", "show", "-s", "--format=%cI", commitHash)
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(output))
	if err != nil {
		log.Fatalf("failed to parse commit time: %v", err)
	}
	return t
}

func generateAllPackage(directory, modulePath, rootVersion string, targets []string, libVersions map[string]string) {
	allDirectory := filepath.Join(directory, "all")
	err := os.MkdirAll(allDirectory, 0o755)
	if err != nil {
		log.Fatalf("failed to create all directory: %v", err)
	}

	generateAllGoMod(allDirectory, modulePath, rootVersion, targets, libVersions)

	for _, targetName := range targets {
		generatePlatformImportFile(allDirectory, modulePath, targetName)
	}

	log.Printf("Generated all package with %d platforms", len(targets))
}

func generateAllGoMod(allDirectory, modulePath, rootVersion string, targets []string, libVersions map[string]string) {
	var builder strings.Builder
	builder.WriteString("module " + modulePath + "/all\n\n")
	builder.WriteString("go 1.20\n\n")
	builder.WriteString("require (\n")
	fmt.Fprintf(&builder, "\t%s %s\n", modulePath, rootVersion)
	for _, targetName := range targets {
		version, ok := libVersions[targetName]
		if !ok || version == "" {
			log.Fatalf("no published version for lib/%s", targetName)
		}
		fmt.Fprintf(&builder, "\t%s/lib/%s %s\n", modulePath, targetName, version)
	}
	builder.WriteString(")\n")

	goModPath := filepath.Join(allDirectory, "go.mod")
	err := os.WriteFile(goModPath, []byte(builder.String()), 0o644)
	if err != nil {
		log.Fatalf("failed to write go.mod: %v", err)
	}
}

func generatePlatformImportFile(allDirectory, modulePath, targetName string) {
	buildTag := getBuildTagForTarget(targetName)
	packageName := strings.ReplaceAll(targetName, "-", "_")

	content := fmt.Sprintf(`//go:build %s

package all

import (
	_ "%s"
	_ "%s/lib/%s"
)
`, buildTag, modulePath, modulePath, targetName)

	fileName := packageName + ".go"
	filePath := filepath.Join(allDirectory, fileName)
	err := os.WriteFile(filePath, []byte(content), 0o644)
	if err != nil {
		log.Fatalf("failed to write %s: %v", fileName, err)
	}
}

// getBuildTagForTarget returns the build tag for a given target directory name.
// Directory names follow the pattern: {platform}_{goarch}[_simulator][_musl]
// where platform is goos (linux, darwin, windows, android) or tvos/ios for Apple platforms.
func getBuildTagForTarget(targetName string) string {
	parts := strings.Split(targetName, "_")
	if len(parts) < 2 {
		log.Fatalf("invalid target name: %s", targetName)
	}

	goos := parts[0]
	goarch := parts[1]

	isSimulator := false
	isMusl := false
	isTvOS := false

	for i := 2; i < len(parts); i++ {
		switch parts[i] {
		case "simulator":
			isSimulator = true
		case "musl":
			isMusl = true
		}
	}

	// Handle tvOS: directory prefix is "tvos" but GOOS is "ios"
	if goos == "tvos" {
		isTvOS = true
		goos = "ios"
	}

	// Handle iOS/tvOS with gomobile-compatible tags
	if goos == "ios" {
		tagParts := []string{"ios", goarch}

		if isTvOS {
			tagParts = append(tagParts, "tvos")
			if isSimulator {
				tagParts = append(tagParts, "tvossimulator")
			} else {
				tagParts = append(tagParts, "!tvossimulator")
			}
		} else {
			tagParts = append(tagParts, "!tvos")
			if isSimulator {
				tagParts = append(tagParts, "iossimulator")
			} else {
				tagParts = append(tagParts, "!iossimulator")
			}
		}

		return strings.Join(tagParts, " && ")
	}

	if isMusl {
		return fmt.Sprintf("%s && !android && %s && with_musl", goos, goarch)
	}

	if goos == "linux" {
		return fmt.Sprintf("%s && !android && %s && !with_musl", goos, goarch)
	}

	if goos == "darwin" {
		return fmt.Sprintf("%s && !ios && %s", goos, goarch)
	}

	// Windows: purego only
	if goos == "windows" {
		return fmt.Sprintf("%s && %s && with_purego", goos, goarch)
	}

	return fmt.Sprintf("%s && %s", goos, goarch)
}

// publishCommand and publishCommandOutput run a command with the environment publishing needs. They
// stay in this file because the build cache is keyed by the other command sources: publishing must not
// invalidate the toolchain and build caches of the platforms it ships.
func publishCommand(directory string, environment []string, name string, args ...string) {
	command := exec.Command(name, args...)
	command.Dir = directory
	command.Env = environment
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	err := command.Run()
	if err != nil {
		log.Fatalf("command failed: %s %s: %v", name, strings.Join(args, " "), err)
	}
}

func publishCommandOutput(directory string, environment []string, name string, args ...string) string {
	command := exec.Command(name, args...)
	command.Dir = directory
	command.Env = environment
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = os.Stderr
	err := command.Run()
	if err != nil {
		log.Fatalf("command failed: %s %s: %v", name, strings.Join(args, " "), err)
	}
	return stdout.String()
}

func runGoModTidy(directory string, environment []string) {
	log.Printf("Running go mod tidy in %s with GOPROXY=direct...", directory)
	publishCommand(directory, environment, "go", "mod", "tidy")
}

// assertSelectedVersion fails the publish when the module graph did not end up on the commit that was
// pushed. It reads the selected version only; it never rewrites go.mod to make the check pass.
func assertSelectedVersion(directory string, environment []string, modulePath, expected string) {
	selected := strings.TrimSpace(publishCommandOutput(directory, environment, "go", "list", "-m", "-f", "{{.Version}}", modulePath))
	if selected != expected {
		log.Fatalf("go mod tidy resolved %s to %s, but this run published %s", modulePath, selected, expected)
	}
	log.Printf("go mod tidy kept %s at %s", modulePath, selected)
}

// changedLibraryTargets lists the lib/<target> directories that the staged commit changes, i.e. the
// native libraries this publish actually refreshes.
func changedLibraryTargets(directory string) []string {
	output := runCommandOutput(directory, "git", "status", "--porcelain")
	return targetsFromGitPaths(output)
}

// changedLibraryTargetsFrom reports lib targets whose staged content differs
// from the previously published tree, not from main's checked-in lib/ mixture.
// The temporary publish worktree deliberately restores lib/ from previousRef,
// so comparing with git status against HEAD would count every carried-over
// target as refreshed and reject every valid controlled publish.
func changedLibraryTargetsFrom(directory, previousRef string) []string {
	output := runCommandOutput(directory, "git", "diff", "--cached", "--name-only", "--no-renames", previousRef, "--", "lib")
	return targetsFromGitPaths(output)
}

func targetsFromGitPaths(output string) []string {
	seen := make(map[string]bool)
	var targets []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		path := strings.Trim(fields[len(fields)-1], "\"")
		if !strings.HasPrefix(path, "lib/") {
			continue
		}
		remainder := strings.TrimPrefix(path, "lib/")
		target := remainder
		if index := strings.Index(remainder, "/"); index >= 0 {
			target = remainder[:index]
		}
		if target == "" || seen[target] {
			continue
		}
		seen[target] = true
		targets = append(targets, target)
	}
	sort.Strings(targets)
	return targets
}

// validateNativeRefreshEvidence is the default no-declaration rule: every
// controlled target must change its actual native payload, not only Go metadata
// such as go.mod or version constants. Explicit subset declarations use
// validateExplicitNativeRefreshEvidence and are checked separately.
func validateNativeRefreshEvidence(directory, previousRef string) error {
	_, err := validateNativeRefreshEvidenceForTargets(directory, previousRef, nil)
	return err
}

// controlledNativeInputPaths is kept as the descriptive name used by the
// publish tests. cmd_identity.go owns the list so plan/cache/publish callers
// cannot drift apart.
var controlledNativeInputPaths = nativeSourcePaths

// validateGoOnlyPublishEvidence is the narrow, explicit proof for a root Go
// source update without rebuilding any native library. It is intentionally not
// a relaxation of validateNativeRefreshEvidence: the normal path still rejects
// every byte-identical native payload. This proof accepts only the complete
// controlled set when both its source/build inputs and every native payload
// are exactly those of the previous published go tree. The caller has already
// validated the manifest's source commit and hashes against the checked-out
// artifact files.
func validateGoOnlyPublishEvidence(directory, mainCommit, previousRef, manifestPath string) error {
	diffArgs := []string{"diff", "--quiet", "--no-renames", previousRef, mainCommit, "--"}
	diffArgs = append(diffArgs, controlledNativeInputPaths...)
	command := exec.Command("git", diffArgs...)
	command.Dir = directory
	err := command.Run()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return fmt.Errorf("go-only publish requires native inputs (%s) unchanged from previous published ref %s",
				strings.Join(controlledNativeInputPaths, ", "), previousRef)
		}
		return fmt.Errorf("cannot compare native inputs with %s: %v", previousRef, err)
	}

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read manifest: %w", err)
	}
	var manifest controlledArtifactManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("decode manifest: %w", err)
	}
	if !strings.EqualFold(manifest.SourceCommit, mainCommit) {
		return fmt.Errorf("manifest source_commit %s does not match checked-out source %s", manifest.SourceCommit, mainCommit)
	}
	byTarget := make(map[string]artifactManifestEntry, len(manifest.Artifacts))
	for _, artifact := range manifest.Artifacts {
		byTarget[artifact.Target] = artifact
	}
	for _, target := range controlledPublishTargets {
		artifact, ok := byTarget[target]
		if !ok {
			return fmt.Errorf("go-only publish manifest is missing controlled target %s", target)
		}
		nativePath := controlledNativeFiles[target]
		recorded, ok := artifact.Files[nativePath]
		if !ok {
			return fmt.Errorf("go-only publish manifest for %s is missing native payload %s", target, nativePath)
		}
		previous, err := gitBlobAtRef(directory, previousRef, nativePath)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(previous)
		if recorded.Bytes != int64(len(previous)) || !strings.EqualFold(recorded.SHA256, hex.EncodeToString(digest[:])) {
			return fmt.Errorf("go-only publish requires %s native payload %s to match previous published %s exactly; manifest reports %d bytes sha256 %s",
				target, nativePath, previousRef, recorded.Bytes, recorded.SHA256)
		}
	}
	return validateGoOnlyNativeIdentityEvidence(directory, previousRef)
}

// validateGoOnlyStagedTree keeps the first go-only commit limited to the root
// Go source. Everything that belongs to the native/binding release is restored
// from previousRef and must remain byte-identical there before generation.
func validateGoOnlyStagedTree(directory, previousRef string) error {
	command := exec.Command("git", "diff", "--cached", "--name-only", "--no-renames", previousRef, "--",
		"lib", "include", "include_cgo.go", "all")
	command.Dir = directory
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("cannot compare staged native/binding tree with %s: %v", previousRef, err)
	}
	if changed := strings.Join(strings.Fields(string(output)), " "); changed != "" {
		return fmt.Errorf("go-only publish staged changes under protected library/binding paths: %s", changed)
	}
	return nil
}

func gitBlobAtRef(directory, ref, relativePath string) ([]byte, error) {
	command := exec.Command("git", "cat-file", "blob", ref+":"+relativePath)
	command.Dir = directory
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("read previous published %s:%s: %w", ref, relativePath, err)
	}
	return output, nil
}

// materializeValidatedGoOnlyCandidate creates the exact local source/library
// shape a go-only publication would stage, without creating a staging branch,
// tag, commit, or remote write. It is used by --validate-only and by tests that
// snapshot refs around the operation.
func materializeValidatedGoOnlyCandidate(directory, previousRef string, requestedTargets []string, candidateDirectory string) (string, func(), error) {
	candidate := candidateDirectory
	cleanup := func() {}
	if strings.TrimSpace(candidate) == "" {
		path, err := os.MkdirTemp("", "cronet-go-validate-only-")
		if err != nil {
			return "", nil, err
		}
		if err := os.Remove(path); err != nil {
			return "", nil, err
		}
		candidate = path
		cleanup = func() {
			command := exec.Command("git", "worktree", "remove", "--force", candidate)
			command.Dir = directory
			_ = command.Run()
			_ = os.RemoveAll(candidate)
		}
	} else {
		absolute, err := filepath.Abs(candidate)
		if err != nil {
			return "", nil, err
		}
		candidate = absolute
		if _, err := os.Stat(candidate); !os.IsNotExist(err) {
			if err == nil {
				return "", nil, fmt.Errorf("candidate directory %s already exists", candidate)
			}
			return "", nil, err
		}
	}
	runGit := func(args ...string) error {
		command := exec.Command("git", args...)
		command.Dir = directory
		output, err := command.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	if err := runGit("worktree", "add", "--detach", candidate, "HEAD"); err != nil {
		return "", nil, err
	}
	failed := true
	defer func() {
		if failed {
			cleanup()
		}
	}()
	if err := runGit("-C", candidate, "restore", "--source="+previousRef, "--staged", "--worktree", "--", "lib", "all", "include", "include_cgo.go"); err != nil {
		return "", nil, err
	}
	availableTargets, err := libTargetDirectories(candidate)
	if err != nil {
		return "", nil, err
	}
	if err := validatePublishTargets(availableTargets, requestedTargets); err != nil {
		return "", nil, err
	}
	if err := runGit("-C", candidate, "add", "-f", "-A"); err != nil {
		return "", nil, err
	}
	if refreshed := changedLibraryTargetsFrom(candidate, previousRef); len(refreshed) != 0 {
		return "", nil, fmt.Errorf("validate-only staged library changes %s", strings.Join(refreshed, ", "))
	}
	if err := validateGoOnlyStagedTree(candidate, previousRef); err != nil {
		return "", nil, err
	}
	failed = false
	return candidate, cleanup, nil
}

func fixLibSubmoduleVersions(libDirectory string, targets []string, version string) {
	log.Printf("Fixing lib submodule versions to %s...", version)
	for _, targetName := range targets {
		submoduleDirectory := filepath.Join(libDirectory, targetName)
		goModPath := filepath.Join(submoduleDirectory, "go.mod")

		// Check if go.mod exists
		if _, err := os.Stat(goModPath); os.IsNotExist(err) {
			continue
		}

		// Check if this submodule depends on main module
		content, err := os.ReadFile(goModPath)
		if err != nil {
			log.Fatalf("failed to read %s: %v", goModPath, err)
		}

		if !strings.Contains(string(content), "github.com/sagernet/cronet-go") {
			continue
		}

		// Force correct version
		runCommand(submoduleDirectory, "go", "mod", "edit", "-require=github.com/sagernet/cronet-go@"+version)
		log.Printf("  Fixed lib/%s", targetName)
	}
}
