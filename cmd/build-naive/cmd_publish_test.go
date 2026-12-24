package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func gitRepository(t *testing.T, remote string) string {
	t.Helper()
	directory := t.TempDir()
	commands := [][]string{{"init"}}
	if remote != "" {
		commands = append(commands, []string{"remote", "add", "origin", remote})
	}
	for _, args := range commands {
		if err := runTestCommand(directory, append([]string{"git"}, args...)...); err != nil {
			t.Fatalf("git %s: %v", strings.Join(args, " "), err)
		}
	}
	return directory
}

func runTestCommand(directory string, args ...string) error {
	command := exec.Command(args[0], args[1:]...)
	command.Dir = directory
	output, err := command.CombinedOutput()
	if err != nil {
		return &commandError{err: err, output: string(output)}
	}
	return nil
}

type commandError struct {
	err    error
	output string
}

func (e *commandError) Error() string {
	return e.err.Error() + ": " + strings.TrimSpace(e.output)
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRepositoryOfModule(t *testing.T) {
	cases := map[string]string{
		"github.com/sagernet/cronet-go":                 "github.com/sagernet/cronet-go",
		"github.com/sagernet/cronet-go/all":             "github.com/sagernet/cronet-go",
		"github.com/sagernet/cronet-go/lib/linux_amd64": "github.com/sagernet/cronet-go",
		"github.com/sagernet":                           "",
		"example.com/owner/repository/lib/x":            "",
	}
	for modulePath, expected := range cases {
		if got := repositoryOfModule(modulePath); got != expected {
			t.Errorf("repositoryOfModule(%q) = %q, want %q", modulePath, got, expected)
		}
	}
}

func TestRepositoryFromRemote(t *testing.T) {
	cases := map[string]string{
		"https://github.com/Piggy-Cat-bit-shadow/cronet-go.git":        "github.com/Piggy-Cat-bit-shadow/cronet-go",
		"https://github.com/Piggy-Cat-bit-shadow/cronet-go":            "github.com/Piggy-Cat-bit-shadow/cronet-go",
		"https://x-access-token:secret@github.com/owner/cronet-go.git": "github.com/owner/cronet-go",
		"git@github.com:owner/cronet-go.git":                           "github.com/owner/cronet-go",
		"ssh://git@github.com/owner/cronet-go":                         "github.com/owner/cronet-go",
		"https://github.com/owner":                                     "",
		"file:///C:/somewhere/cronet-go.git":                           "",
		"C:/somewhere/cronet-go.git":                                   "",
	}
	for remote, expected := range cases {
		directory := gitRepository(t, remote)
		if got := repositoryFromRemote(directory); got != expected {
			t.Errorf("repositoryFromRemote(%q) = %q, want %q", remote, got, expected)
		}
	}
}

func environmentValue(environment []string, name string) (string, bool) {
	for _, entry := range environment {
		key, value, found := strings.Cut(entry, "=")
		if found && key == name {
			return value, true
		}
	}
	return "", false
}

func TestPublishEnvironmentResolvesTheModulePathFromAFork(t *testing.T) {
	directory := gitRepository(t, "https://github.com/Piggy-Cat-bit-shadow/cronet-go.git")
	environment := publishEnvironment(directory, "github.com/sagernet/cronet-go")

	key, found := environmentValue(environment, "GIT_CONFIG_KEY_0")
	if !found {
		t.Fatal("a fork checkout must resolve the upstream module path from the fork")
	}
	if want := "url.https://github.com/Piggy-Cat-bit-shadow/cronet-go.insteadOf"; key != want {
		t.Errorf("rewrite key = %q, want %q", key, want)
	}
	value, _ := environmentValue(environment, "GIT_CONFIG_VALUE_0")
	if want := "https://github.com/sagernet/cronet-go"; value != want {
		t.Errorf("rewrite value = %q, want %q", value, want)
	}
	if count, _ := environmentValue(environment, "GIT_CONFIG_COUNT"); count != "1" {
		t.Errorf("GIT_CONFIG_COUNT = %q, want 1", count)
	}
	if proxy, _ := environmentValue(environment, "GOPROXY"); proxy != "direct" {
		t.Errorf("GOPROXY = %q, want direct", proxy)
	}
}

func TestPublishEnvironmentLeavesTheUpstreamRepositoryAlone(t *testing.T) {
	directory := gitRepository(t, "https://github.com/sagernet/cronet-go.git")
	environment := publishEnvironment(directory, "github.com/sagernet/cronet-go")

	if _, found := environmentValue(environment, "GIT_CONFIG_KEY_0"); found {
		t.Error("publishing from the upstream repository must not rewrite the module path")
	}
}

func TestChangedLibraryTargets(t *testing.T) {
	directory := gitRepository(t, "https://github.com/sagernet/cronet-go.git")
	writeTestFile(t, filepath.Join(directory, "lib", "linux_amd64", "libcronet.a"), "a")
	writeTestFile(t, filepath.Join(directory, "lib", "darwin_arm64", "libcronet.a"), "a")
	writeTestFile(t, filepath.Join(directory, "include_cgo.go"), "package cronet")
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	targets := changedLibraryTargets(directory)
	if got, want := strings.Join(targets, " "), "darwin_arm64 linux_amd64"; got != want {
		t.Errorf("changedLibraryTargets() = %q, want %q", got, want)
	}
}

// setupPreviousRefRestoreFixture reproduces the real shape of the controlled
// publish: main's checked-in lib/ carries a mixed generation, origin/go is a
// whole different 29-target generation, and publish first restores lib/all/
// include from previousRef before copying the five fresh artifacts.
func setupPreviousRefRestoreFixture(t *testing.T) string {
	t.Helper()
	directory := gitRepository(t, "")
	for _, args := range [][]string{
		{"git", "config", "user.name", "publish-gate-test"},
		{"git", "config", "user.email", "publish-gate-test@example.invalid"},
	} {
		if err := runTestCommand(directory, args...); err != nil {
			t.Fatal(err)
		}
	}
	allTargets := append([]string(nil), controlledPublishTargets...)
	for index := 0; len(allTargets) < 29; index++ {
		allTargets = append(allTargets, fmt.Sprintf("legacy_%02d", index))
	}
	writeTestFile(t, filepath.Join(directory, "all", "go.mod"), "module example/all\n")
	writeTestFile(t, filepath.Join(directory, "include", "dummy.go"), "package include\n")
	writeTestFile(t, filepath.Join(directory, "include", "cronet_c.h"), "// fixture retained header\n")
	writeTestFile(t, filepath.Join(directory, "include_cgo.go"), "package cronet\n")
	writeTestFile(t, filepath.Join(directory, "naive_conn.go"), "package cronet\n")
	writeTestFile(t, filepath.Join(directory, "all", "android_arm64.go"), "package all\n")
	repositoryRoot := filepath.Join("..", "..")
	for _, nativeInput := range controlledNativeInputPaths {
		if nativeInput == "naiveproxy" {
			writeTestFile(t, filepath.Join(directory, "naiveproxy", "native-input-fixture.txt"), "native input fixture: "+nativeInput+"\n")
			continue
		}
		contents, err := os.ReadFile(filepath.Join(repositoryRoot, filepath.FromSlash(nativeInput)))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(directory, filepath.FromSlash(nativeInput)), string(contents))
	}
	builderEntries, err := os.ReadDir(filepath.Join(repositoryRoot, "cmd", "build-naive"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range builderEntries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(repositoryRoot, "cmd", "build-naive", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(directory, "cmd", "build-naive", entry.Name()), string(contents))
	}
	workflow, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "naive-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(directory, filepath.FromSlash(nativeIdentityWorkflow)), string(workflow))
	for _, target := range allTargets {
		writeTestFile(t, filepath.Join(directory, "lib", target, "libcronet.a"), "go-old-generation-for-"+target)
		if target == "windows_amd64" {
			writeTestFile(t, filepath.Join(directory, "lib", target, "libcronet.dll"), "go-old-generation-for-"+target)
		}
		writeTestFile(t, filepath.Join(directory, "lib", target, "go.mod"), "module example/lib/"+target+"\n")
		if target != "windows_amd64" {
			writeTestFile(t, filepath.Join(directory, "lib", target, "libcronet_cgo.go"), "// fixture generated cgo binding for "+target+"\n")
		}
	}
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "-m", "old go generation"); err != nil {
		t.Fatal(err)
	}
	writeNativeIdentityRecordsForFixture(t, directory, nil)
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "--amend", "--no-edit"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "branch", "go"); err != nil {
		t.Fatal(err)
	}
	// The main-side checkout is a different generation for every one of the 29
	// targets, exactly the condition that broke comparison against HEAD.
	for _, target := range allTargets {
		writeTestFile(t, filepath.Join(directory, "lib", target, "libcronet.a"), "candidate-main-mixture-for-"+target)
		if target == "windows_amd64" {
			writeTestFile(t, filepath.Join(directory, "lib", target, "libcronet.dll"), "candidate-main-mixture-for-"+target)
		}
		writeTestFile(t, filepath.Join(directory, "lib", target, "go.mod"), "module example/lib/"+target+"\n")
	}
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "commit", "-m", "candidate main differs on all targets"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(directory, "git", "restore", "--source=go", "--staged", "--worktree", "--", "lib", "all", "include", "include_cgo.go"); err != nil {
		t.Fatal(err)
	}
	return directory
}

const (
	fixtureProducerRunID      = "424242"
	fixtureProducerRepo       = "Piggy-Cat-bit-shadow/cronet-go"
	fixtureProducerRunAttempt = 1
)

func fixtureProducerJob(target string) string {
	switch target {
	case "android_amd64", "android_arm64":
		return "android"
	case "windows_amd64":
		return "windows"
	default:
		return "darwin"
	}
}

func writeNativeProducerEvidenceForFixture(t *testing.T, directory, runID, headSHA string, attempt int) string {
	t.Helper()
	evidence := nativeProducerEvidence{
		Run: githubRunEvidence{
			ID:         mustInt64Fixture(t, runID),
			RunAttempt: attempt,
			HeadSHA:    headSHA,
			Path:       nativeIdentityWorkflow,
			HeadBranch: "main",
			Event:      "workflow_dispatch",
			WorkflowID: 1234567,
			Status:     "in_progress",
			Conclusion: "",
		},
		Workflow: githubWorkflowEvidence{ID: 1234567, Path: nativeIdentityWorkflow, Name: "Build", State: "active"},
	}
	evidence.Run.Repository.FullName = fixtureProducerRepo
	for _, target := range controlledPublishTargets {
		evidence.Jobs.Jobs = append(evidence.Jobs.Jobs, githubJobEvidence{
			ID:         int64(1000 + len(evidence.Jobs.Jobs)),
			RunID:      evidence.Run.ID,
			RunAttempt: attempt,
			HeadSHA:    headSHA,
			Name:       expectedProducerJobNames[target],
			Status:     "completed",
			Conclusion: "success",
			Steps:      []githubStepEvidence{{Name: "Build", Status: "completed", Conclusion: "success"}},
		})
	}
	evidence.Jobs.TotalCount = len(evidence.Jobs.Jobs)
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "producer-evidence.json")
	writeTestFile(t, path, string(append(raw, '\n')))
	return path
}

func mustInt64Fixture(t *testing.T, value string) int64 {
	t.Helper()
	var parsed int64
	if _, err := fmt.Sscan(value, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed
}

func fixtureNativeToolchain(target string) nativeToolchainIdentity {
	hostOS, ok := expectedBuildHostOSForTarget(target)
	if !ok {
		panic("fixture target is not known: " + target)
	}
	outputDirectory, ok := expectedOutputDirectoryForTarget(target)
	if !ok {
		panic("fixture target has no output directory: " + target)
	}
	observedRuntime := nativeRuntimeIdentity{
		SchemaVersion: nativeIdentitySchemaVersion,
		GOOS:          hostOS,
		GOARCH:        "amd64",
		Environment:   []string{"ImageOS=fixture", "ImageVersion=fixture-1"},
		Probes: []nativeProbe{
			{Name: "go version", Status: "ok", Output: "go version go1.25.5 " + hostOS + "/amd64"},
		},
	}
	runtimeSHA, err := runtimeIdentityDigest(observedRuntime)
	if err != nil {
		panic(err)
	}
	observedRuntime.SHA256 = runtimeSHA
	return nativeToolchainIdentity{
		SchemaVersion:   nativeIdentitySchemaVersion,
		OutputDirectory: outputDirectory,
		GOOS:            hostOS,
		GOARCH:          "amd64",
		Runtime:         observedRuntime,
		RuntimeSHA256:   runtimeSHA,
		Probes: []nativeProbe{
			{Name: "chromium clang --version", Status: "ok", Output: "clang version fixture"},
			{Name: "chromium gn --version", Status: "ok", Output: "fixture-gn-version"},
		},
	}
}

func writeNativeIdentityRecordsForFixture(t *testing.T, directory string, mutate func(target string, record *nativeIdentityRecord)) {
	t.Helper()
	identity, err := staticNativeIdentityAt(directory, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range controlledPublishTargets {
		workflowRef := fixtureProducerRepo + "/" + nativeIdentityWorkflow + "@refs/heads/main"
		toolchain := fixtureNativeToolchain(target)
		canonicalToolchain, err := json.Marshal(toolchain)
		if err != nil {
			t.Fatal(err)
		}
		toolchainDigest := sha256.Sum256(canonicalToolchain)
		record := nativeIdentityRecord{
			SchemaVersion:        nativeIdentitySchemaVersion,
			Target:               target,
			SourceSHA256:         identity.SourceSHA256,
			RecipeSHA256:         identity.RecipeSHA256,
			RuntimeSHA256:        toolchain.RuntimeSHA256,
			ToolchainSHA256:      hex.EncodeToString(toolchainDigest[:]),
			Toolchain:            toolchain,
			ProducerRunID:        fixtureProducerRunID,
			ProducerRunAttempt:   fixtureProducerRunAttempt,
			ProducerCommit:       strings.TrimSpace(runCommandOutput(directory, "git", "rev-parse", "HEAD")),
			ProducerRepository:   fixtureProducerRepo,
			ProducerWorkflowRef:  workflowRef,
			ProducerWorkflowPath: nativeIdentityWorkflow,
			ProducerRef:          "refs/heads/main",
			ProducerEvent:        "workflow_dispatch",
			ProducerHeadBranch:   "main",
			ProducerJob:          fixtureProducerJob(target),
		}
		if mutate != nil {
			mutate(target, &record)
		}
		raw, err := json.MarshalIndent(record, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(directory, filepath.FromSlash(nativeIdentityRecordPath(target))), string(append(raw, '\n')))
	}
}

func TestChangedLibraryTargetsFromPreviousRefAfterMultiGenerationRestore(t *testing.T) {
	type targetCase struct {
		name       string
		copyFresh  func(target string) bool
		extraFresh string
		want       []string
		shouldPass bool
	}
	cases := []targetCase{
		{name: "normal complete fresh five", copyFresh: func(string) bool { return true }, want: controlledPublishTargets, shouldPass: true},
		{name: "missing one target", copyFresh: func(target string) bool { return target != "ios_arm64" }, want: []string{"android_amd64", "android_arm64", "darwin_arm64", "windows_amd64"}},
		{name: "extra target", copyFresh: func(string) bool { return true }, extraFresh: "legacy_00", want: []string{"android_amd64", "android_arm64", "darwin_arm64", "ios_arm64", "legacy_00", "windows_amd64"}},
		{name: "one stale old-generation artifact", copyFresh: func(target string) bool { return target != "windows_amd64" }, want: []string{"android_amd64", "android_arm64", "darwin_arm64", "ios_arm64"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			directory := setupPreviousRefRestoreFixture(t)
			for _, target := range controlledPublishTargets {
				if !testCase.copyFresh(target) {
					continue
				}
				writeTestFile(t, filepath.Join(directory, "lib", target, "libcronet.a"), "fresh-artifact-for-"+target)
			}
			if testCase.extraFresh != "" {
				writeTestFile(t, filepath.Join(directory, "lib", testCase.extraFresh, "libcronet.a"), "unexpected-fresh-artifact")
			}
			if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
				t.Fatal(err)
			}
			// The old helper compares against HEAD and reports all 29 targets on
			// the normal path. Keep that assertion as the red baseline for this
			// regression's discriminating power.
			if got := strings.Join(changedLibraryTargets(directory), ","); got != strings.Join(sortedAll29(), ",") {
				t.Fatalf("control assumption: status-vs-HEAD reported %q, want all 29 targets", got)
			}
			actual := changedLibraryTargetsFrom(directory, "go")
			if got, want := strings.Join(actual, ","), strings.Join(testCase.want, ","); got != want {
				t.Fatalf("diff vs previousRef reported %q, want %q", got, want)
			}
			err := validateRefreshedTargets(controlledPublishTargets, actual)
			if testCase.shouldPass && err != nil {
				t.Fatalf("normal controlled publish must pass exact-five validation: %v", err)
			}
			if !testCase.shouldPass && err == nil {
				t.Fatal("missing/extra/stale target difference must fail closed")
			}
		})
	}
}

func TestValidateNativeRefreshEvidenceRejectsOldNativeWithNewMetadata(t *testing.T) {
	directory := setupPreviousRefRestoreFixture(t)
	for _, target := range controlledPublishTargets {
		if target == "windows_amd64" {
			// New Go metadata only. The native DLL bytes stay identical to go.
			writeTestFile(t, filepath.Join(directory, "lib", target, "go.mod"), "module example/lib/"+target+"\n\n// regenerated metadata for a newer root version\n")
			continue
		}
		writeTestFile(t, filepath.Join(directory, "lib", target, "libcronet.a"), "fresh-artifact-for-"+target)
	}
	if err := runTestCommand(directory, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	// Both earlier gates pass: the target changed by metadata, and all five
	// targets are present. Only native-payload evidence catches the old DLL.
	actual := changedLibraryTargetsFrom(directory, "go")
	if err := validateRefreshedTargets(controlledPublishTargets, actual); err != nil {
		t.Fatalf("the metadata-only target should reach native refresh validation: %v", err)
	}
	err := validateNativeRefreshEvidence(directory, "go")
	if err == nil || !strings.Contains(err.Error(), "metadata-only") || !strings.Contains(err.Error(), "windows_amd64") {
		t.Fatalf("old native with new metadata must be rejected, got %v", err)
	}

	// Positive control: replacing all five native payloads passes the same gate.
	fresh := setupPreviousRefRestoreFixture(t)
	for _, target := range controlledPublishTargets {
		writeTestFile(t, filepath.Join(fresh, "lib", target, filepath.Base(controlledNativeFiles[target])), "fresh-native-"+target)
	}
	if err := runTestCommand(fresh, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeRefreshEvidence(fresh, "go"); err != nil {
		t.Fatalf("five freshly changed native payloads must pass: %v", err)
	}
}

func sortedAll29() []string {
	allTargets := append([]string(nil), controlledPublishTargets...)
	for index := 0; len(allTargets) < 29; index++ {
		allTargets = append(allTargets, fmt.Sprintf("legacy_%02d", index))
	}
	sort.Strings(allTargets)
	return allTargets
}

func setupAtomicPublishRemote(t *testing.T) (work, oldTip, finalTip string) {
	t.Helper()
	remote := filepath.Join(t.TempDir(), "remote.git")
	if err := runTestCommand(t.TempDir(), "git", "init", "--bare", remote); err != nil {
		t.Fatal(err)
	}
	work = gitRepository(t, remote)
	for _, args := range [][]string{
		{"git", "config", "user.name", "publish-atomic-test"},
		{"git", "config", "user.email", "publish-atomic-test@example.invalid"},
	} {
		if err := runTestCommand(work, args...); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(work, "lib", "state.txt"), "old generation\n")
	if err := runTestCommand(work, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(work, "git", "commit", "-m", "old official tip"); err != nil {
		t.Fatal(err)
	}
	oldTip = strings.TrimSpace(runCommandOutput(work, "git", "rev-parse", "HEAD"))
	if err := runTestCommand(work, "git", "push", "origin", "HEAD:refs/heads/go"); err != nil {
		t.Fatal(err)
	}
	// Candidate first commit (stageable native tree) and final generated commit.
	writeTestFile(t, filepath.Join(work, "lib", "state.txt"), "new native generation\n")
	if err := runTestCommand(work, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(work, "git", "commit", "-m", "candidate native commit"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(work, "all", "go.mod"), "module example/all\n")
	if err := runTestCommand(work, "git", "add", "-f", "-A"); err != nil {
		t.Fatal(err)
	}
	if err := runTestCommand(work, "git", "commit", "-m", "generated all package"); err != nil {
		t.Fatal(err)
	}
	finalTip = strings.TrimSpace(runCommandOutput(work, "git", "rev-parse", "HEAD"))
	if err := runTestCommand(work, "git", "push", "--force", "origin", "HEAD:refs/heads/publish-staging-test"); err != nil {
		t.Fatal(err)
	}
	if got, err := remoteBranchTip(work, "go"); err != nil || got != oldTip {
		t.Fatalf("official go must still be old while staging exists: got %q err=%v", got, err)
	}
	return work, oldTip, finalTip
}

func TestAtomicPublishedTipOnlyMovesAfterFinalValidation(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		validate func() error
	}{
		{name: "success", validate: func() error { return nil }},
		{name: "final module validation failure", validate: func() error { return fmt.Errorf("simulated final resolve failure") }},
		{name: "cancelled before atomic update", validate: func() error { return context.Canceled }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			work, oldTip, finalTip := setupAtomicPublishRemote(t)
			err := pushPublishedTreeAfterValidation(work, "go", oldTip, testCase.validate)
			gotTip, tipErr := remoteBranchTip(work, "go")
			if tipErr != nil {
				t.Fatal(tipErr)
			}
			if err != nil {
				if gotTip != oldTip {
					t.Fatalf("failed validation moved official go from %s to %s", oldTip, gotTip)
				}
				if gotTip == finalTip {
					t.Fatal("failed validation exposed staged final commit on official go")
				}
				return
			}
			if gotTip != finalTip {
				t.Fatalf("successful atomic publish: official go = %s, want %s", gotTip, finalTip)
			}
		})
	}
}

func TestAtomicPublishedTipRefusesNewerConcurrentWriter(t *testing.T) {
	work, oldTip, finalTip := setupAtomicPublishRemote(t)
	remote := strings.TrimSpace(runCommandOutput(work, "git", "remote", "get-url", "origin"))
	competitor := filepath.Join(t.TempDir(), "competitor")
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
	writeTestFile(t, filepath.Join(competitor, "lib", "other.txt"), "another writer won\n")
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
	err := pushPublishedTreeAfterValidation(work, "go", oldTip, nil)
	if err == nil || !strings.Contains(err.Error(), "published tip changed") {
		t.Fatalf("expected stale-tip refusal, got %v", err)
	}
	gotTip, tipErr := remoteBranchTip(work, "go")
	if tipErr != nil {
		t.Fatal(tipErr)
	}
	if gotTip != otherTip || gotTip == finalTip || gotTip == oldTip {
		t.Fatalf("concurrent writer's official tip changed: got %s want %s", gotTip, otherTip)
	}
}

func TestParsePublishTargets(t *testing.T) {
	targets, err := parsePublishTargets(" ios_arm64,darwin_arm64, ios_arm64 ")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(targets, " "), "darwin_arm64 ios_arm64"; got != want {
		t.Errorf("parsePublishTargets() = %q, want %q", got, want)
	}
	empty, err := parsePublishTargets(" ")
	if err != nil || len(empty) != 0 {
		t.Errorf("empty --targets must parse as an empty set for validateControlledPublishTargets to reject: %v, %v", empty, err)
	}
	if _, err := parsePublishTargets("linux/amd64"); err == nil {
		t.Error("a target must be a lib directory name, not an os/arch pair")
	}
}

func TestLibraryVersionsForPublishKeepsCarriedOverVersions(t *testing.T) {
	all := []string{"android_amd64", "darwin_arm64", "ios_arm64", "linux_amd64", "windows_amd64"}
	previous := map[string]string{
		"android_amd64": "v0.0.0-old",
		"darwin_arm64":  "v0.0.0-old",
		"ios_arm64":     "v0.0.0-old",
		"linux_amd64":   "v0.0.0-old",
		"windows_amd64": "v0.0.0-old",
	}
	refreshed := []string{"android_amd64", "darwin_arm64", "ios_arm64", "windows_amd64"}
	versions, err := libraryVersionsForPublish(all, refreshed, "v0.0.0-new", previous)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range refreshed {
		if versions[target] != "v0.0.0-new" {
			t.Errorf("refreshed lib/%s = %q, want the new version", target, versions[target])
		}
	}
	if versions["linux_amd64"] != "v0.0.0-old" {
		t.Errorf("carried-over lib/linux_amd64 = %q, want v0.0.0-old", versions["linux_amd64"])
	}

	delete(previous, "linux_amd64")
	if _, err := libraryVersionsForPublish(all, refreshed, "v0.0.0-new", previous); err == nil {
		t.Error("a carried-over target without a previous version must fail")
	}
	if _, err := libraryVersionsForPublish(all, []string{"not_a_target"}, "v0.0.0-new", previous); err == nil {
		t.Error("an unknown refreshed target must fail")
	}
}

func TestParseLibraryVersionsFromAllGoMod(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.mod")
	writeTestFile(t, path, strings.Join([]string{
		"module github.com/sagernet/cronet-go/all",
		"",
		"go 1.25.0",
		"",
		"require (",
		"\tgithub.com/sagernet/cronet-go v0.0.1-new-root",
		"\tgithub.com/sagernet/cronet-go/lib/android_amd64 v0.0.0-old",
		"\tgithub.com/sagernet/cronet-go/lib/linux_amd64 v0.0.0-old // indirect",
		"\tgithub.com/sagernet/cronet-go/all v0.0.0-not-a-lib",
		")",
	}, "\n"))
	versions, err := parseLibraryVersionsFromAllGoMod(path, "github.com/sagernet/cronet-go")
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != 2 || versions["android_amd64"] != "v0.0.0-old" || versions["linux_amd64"] != "v0.0.0-old" {
		t.Errorf("unexpected versions: %v", versions)
	}
}

func TestGenerateAllGoModUsesPerTargetVersions(t *testing.T) {
	directory := t.TempDir()
	targets := []string{"android_amd64", "darwin_arm64", "linux_amd64"}
	versions := map[string]string{
		"android_amd64": "v0.0.0-new",
		"darwin_arm64":  "v0.0.0-new",
		"linux_amd64":   "v0.0.0-old",
	}
	generateAllGoMod(directory, "github.com/sagernet/cronet-go", "v0.0.1-new-root", targets, versions)
	content, err := os.ReadFile(filepath.Join(directory, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(content)
	for _, want := range []string{
		"github.com/sagernet/cronet-go v0.0.1-new-root",
		"github.com/sagernet/cronet-go/lib/android_amd64 v0.0.0-new",
		"github.com/sagernet/cronet-go/lib/darwin_arm64 v0.0.0-new",
		"github.com/sagernet/cronet-go/lib/linux_amd64 v0.0.0-old",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("all/go.mod does not contain %q:\n%s", want, text)
		}
	}
}

func TestValidateControlledPublishTargetsRequiresExactSet(t *testing.T) {
	if err := validateControlledPublishTargets(controlledPublishTargets); err != nil {
		t.Fatalf("the complete controlled set must be accepted: %v", err)
	}
	unsorted := []string{"windows_amd64", "ios_arm64", "android_arm64", "darwin_arm64", "android_amd64"}
	if err := validateControlledPublishTargets(unsorted); err != nil {
		t.Fatalf("the same complete set in input order must be accepted: %v", err)
	}
	for name, targets := range map[string][]string{
		"empty/main":       nil,
		"missing one":      {"android_amd64", "android_arm64", "darwin_arm64", "ios_arm64"},
		"unexpected extra": {"android_amd64", "android_arm64", "darwin_arm64", "ios_arm64", "linux_amd64", "windows_amd64"},
	} {
		if err := validateControlledPublishTargets(targets); err == nil {
			t.Errorf("%s: expected fail-closed target rejection", name)
		}
	}
}

func TestValidateRefreshedTargetsRequiresExactArtifactMatch(t *testing.T) {
	if err := validateRefreshedTargets(controlledPublishTargets, controlledPublishTargets); err != nil {
		t.Fatalf("identical sets must pass: %v", err)
	}
	missingOne := append([]string(nil), controlledPublishTargets[1:]...)
	if err := validateRefreshedTargets(controlledPublishTargets, missingOne); err == nil {
		t.Error("one target missing from the actual refreshed set must fail")
	}
	extra := append(append([]string(nil), controlledPublishTargets...), "linux_amd64")
	if err := validateRefreshedTargets(controlledPublishTargets, extra); err == nil {
		t.Error("an unexpected refreshed target must fail")
	}
}

func TestValidateLibraryVersionMappingRejectsDrift(t *testing.T) {
	all := append(append([]string(nil), controlledPublishTargets...), "linux_amd64")
	previous := make(map[string]string, len(all))
	for _, target := range all {
		previous[target] = "v0.0.0-old"
	}
	const newVersion = "v0.0.0-new"
	actual, err := libraryVersionsForPublish(all, controlledPublishTargets, newVersion, previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateLibraryVersionMapping(all, controlledPublishTargets, newVersion, previous, actual); err != nil {
		t.Fatalf("valid mapping rejected: %v", err)
	}
	bad := make(map[string]string, len(actual))
	for k, v := range actual {
		bad[k] = v
	}
	bad["linux_amd64"] = newVersion
	if err := validateLibraryVersionMapping(all, controlledPublishTargets, newVersion, previous, bad); err == nil {
		t.Error("relabeling a carried-over target must fail")
	}
	delete(bad, "android_amd64")
	if err := validateLibraryVersionMapping(all, controlledPublishTargets, newVersion, previous, bad); err == nil {
		t.Error("an incomplete version mapping must fail")
	}
	delete(previous, "linux_amd64")
	if _, err := libraryVersionsForPublish(all, controlledPublishTargets, newVersion, previous); err == nil {
		t.Error("missing previous version for a carried-over target must fail")
	}
}

func writeControlledArtifactManifestFixture(t *testing.T) (string, string, controlledArtifactManifest) {
	t.Helper()
	root := t.TempDir()
	manifest := controlledArtifactManifest{
		SchemaVersion:    1,
		Profile:          "jiejiebox",
		SourceCommit:     strings.Repeat("ab", 20),
		ChromiumBaseline: "154.0.8037.49",
	}
	for index, target := range controlledPublishTargets {
		files := make(map[string]artifactManifestFile)
		for _, relative := range requiredControlledArtifactFiles(target) {
			var payload []byte
			if relative == controlledNativeFiles[target] {
				payload = []byte(strings.Repeat(string(rune('a'+index)), 1024*1024+index+1))
			} else {
				payload = []byte("// fixture " + relative + "\n")
			}
			writeTestFile(t, filepath.Join(root, filepath.FromSlash(relative)), string(payload))
			digest := sha256.Sum256(payload)
			files[relative] = artifactManifestFile{SHA256: hex.EncodeToString(digest[:]), Bytes: int64(len(payload))}
		}
		manifest.Artifacts = append(manifest.Artifacts, artifactManifestEntry{Artifact: controlledArtifactNames[target], Target: target, Files: files})
	}
	return root, filepath.Join(root, "cronet-artifacts-manifest.json"), manifest
}

func writeArtifactManifest(t *testing.T, path string, manifest controlledArtifactManifest) {
	t.Helper()
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestValidateControlledArtifactManifestNormalAndNegatives(t *testing.T) {
	const sourceCommit = "abababababababababababababababababababab"
	// Fresh fixture for each case: normal, missing target, bad SHA, partial
	// artifact, wrong source SHA, and an unpublishable build-only profile.
	cases := []struct {
		name   string
		mutate func(t *testing.T, root string, manifest *controlledArtifactManifest)
		want   string
	}{
		{name: "valid complete controlled manifest"},
		{name: "missing one target", mutate: func(_ *testing.T, _ string, manifest *controlledArtifactManifest) {
			manifest.Artifacts = manifest.Artifacts[:len(manifest.Artifacts)-1]
		}, want: "need exactly 5"},
		{name: "wrong SHA", mutate: func(_ *testing.T, _ string, manifest *controlledArtifactManifest) {
			target := controlledNativeFiles["android_amd64"]
			entry := manifest.Artifacts[0].Files[target]
			entry.SHA256 = strings.Repeat("00", 32)
			manifest.Artifacts[0].Files[target] = entry
		}, want: "SHA-256 mismatch"},
		{name: "partial artifact missing payload", mutate: func(_ *testing.T, _ string, manifest *controlledArtifactManifest) {
			delete(manifest.Artifacts[0].Files, controlledNativeFiles["android_amd64"])
		}, want: "partial artifact"},
		{name: "partial artifact missing header", mutate: func(_ *testing.T, _ string, manifest *controlledArtifactManifest) {
			delete(manifest.Artifacts[0].Files, "include/cronet_c.h")
		}, want: "partial artifact: manifest is missing required file include/cronet_c.h"},
		{name: "partial artifact missing copied file", mutate: func(t *testing.T, root string, _ *controlledArtifactManifest) {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(controlledNativeFiles["windows_amd64"]))); err != nil {
				t.Fatal(err)
			}
		}, want: "cannot read"},
		{name: "wrong source SHA", mutate: func(_ *testing.T, _ string, manifest *controlledArtifactManifest) {
			manifest.SourceCommit = strings.Repeat("cd", 20)
		}, want: "does not match checked-out source"},
		{name: "main profile cannot publish", mutate: func(_ *testing.T, _ string, manifest *controlledArtifactManifest) {
			manifest.Profile = "main"
		}, want: "profile \"main\" is build-only"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			root, manifestPath, manifest := writeControlledArtifactManifestFixture(t)
			if testCase.mutate != nil {
				testCase.mutate(t, root, &manifest)
			}
			writeArtifactManifest(t, manifestPath, manifest)
			err := validateControlledArtifactManifest(manifestPath, root, sourceCommit)
			if testCase.want == "" {
				if err != nil {
					t.Fatalf("valid manifest rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want substring %q", err, testCase.want)
			}
		})
	}
}

func TestNaiveBuildWorkflowCannotAutoPublishWideProfile(t *testing.T) {
	path := filepath.Join("..", "..", ".github", "workflows", "naive-build.yml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "\n  publish:\n")
	if start < 0 {
		t.Fatal("naive-build.yml has no publish job")
	}
	end := strings.Index(text[start:], "\n  consume:\n")
	if end < 0 {
		t.Fatal("naive-build.yml has no consume boundary after publish")
	}
	publishJob := text[start : start+end]
	for _, required := range []string{
		"github.event_name == 'workflow_dispatch'",
		"inputs.publish",
		"inputs.profile == 'jiejiebox'",
		"--artifact-manifest cronet-artifacts-manifest.json",
		`--targets "android_arm64,android_amd64,windows_amd64,darwin_arm64,ios_arm64"`,
		"Archive the previous published tip",
		"Verify the reusable artifacts came from the same native inputs",
	} {
		if !strings.Contains(publishJob, required) {
			t.Errorf("publish job is missing fail-closed requirement %q", required)
		}
	}
	if strings.Contains(publishJob, "github.event_name == 'push'") {
		t.Error("a push event must never be able to publish native libraries")
	}
	releaseStart := strings.Index(text, "\n  release:\n")
	if releaseStart < 0 {
		t.Fatal("naive-build.yml has no release job")
	}
	releaseJob := text[releaseStart:]
	if !strings.Contains(releaseJob, "if: github.event_name == 'workflow_dispatch' && needs.plan.outputs.profile == 'full'") {
		t.Error("the legacy draft release must remain explicit manual full-profile only")
	}
	if !strings.Contains(releaseJob, "if: github.event.inputs.version != ''") {
		t.Error("the legacy draft release must require its explicit version input")
	}
	if strings.Contains(publishJob, "gh release") {
		t.Error("the controlled jiejiebox publish job must not create GitHub Releases")
	}
}

func TestDarwinWorkflowPrefersAppleSiliconAndNeverInstallsHomebrewBuildTools(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "naive-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	dispatchStart := strings.Index(text, "\n  workflow_dispatch:\n")
	dispatchEnd := strings.Index(text[dispatchStart:], "\n  push:\n")
	if dispatchStart < 0 || dispatchEnd < 0 {
		t.Fatal("cannot find workflow_dispatch inputs block")
	}
	inputs := text[dispatchStart : dispatchStart+dispatchEnd]
	for _, required := range []string{
		"      macos_runner:\n",
		"        type: choice\n",
		"        options: [macos-15, macos-15-intel, cronet-mac]",
		"        default: macos-15",
		"        options: [main, jiejiebox, full]",
	} {
		if !strings.Contains(inputs, required) {
			t.Errorf("workflow inputs missing %q", required)
		}
	}
	darwinStart := strings.Index(text, "\n  darwin:\n")
	darwinEndRelative := strings.Index(text[darwinStart:], "\n  windows:\n")
	if darwinStart < 0 || darwinEndRelative < 0 {
		t.Fatal("cannot find darwin job block")
	}
	darwin := text[darwinStart : darwinStart+darwinEndRelative]
	for _, required := range []string{
		`runs-on: ${{ inputs.macos_runner == 'cronet-mac' && fromJSON('["self-hosted", "macOS", "ARM64", "cronet-mac"]') || inputs.macos_runner || 'macos-15' }}`,
		"timeout-minutes: 5",
		"HOMEBREW_NO_AUTO_UPDATE",
		"if ! command -v ninja >/dev/null 2>&1; then",
		"if command -v ccache >/dev/null 2>&1; then",
		"ccache is unavailable on this runner; continuing without optional compiler cache",
		"Chromium Clang and GN come from naiveproxy/src/get-clang.sh",
		"ccache -s || true",
	} {
		if !strings.Contains(darwin, required) {
			t.Errorf("darwin job missing bounded/no-brew tool policy %q", required)
		}
	}
	for _, forbidden := range []string{"runs-on: macos-15-intel", "runs-on: macos-15\n", "|| brew install", "command -v ccache || brew"} {
		if strings.Contains(darwin, forbidden) {
			t.Errorf("darwin job still contains forced/legacy tool path %q", forbidden)
		}
	}
	for _, line := range strings.Split(darwin, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "brew install") {
			t.Errorf("darwin job must not install Homebrew packages: %q", strings.TrimSpace(line))
		}
	}

	// jiejiebox must build only the five consumed native targets. linux is
	// gated off below; its matrix entry is inert for this profile.
	profileStart := strings.Index(text, "elif [ \"$profile\" = jiejiebox ]; then")
	profileEnd := strings.Index(text[profileStart:], "else\n            echo 'linux=")
	if profileStart < 0 || profileEnd < 0 {
		t.Fatal("cannot find jiejiebox matrix block")
	}
	jiejiebox := text[profileStart : profileStart+profileEnd]
	for _, required := range []string{
		`windows={"arch":["amd64"]}`,
		`android={"include":[{"arch":"arm64","cc":"aarch64-linux-android23-clang"},{"arch":"amd64","cc":"x86_64-linux-android23-clang"}]}`,
		`darwin={"include":[{"target":"darwin/arm64","name":"darwin-arm64"},{"target":"ios/arm64","name":"ios-arm64"}]}`,
	} {
		if !strings.Contains(jiejiebox, required) {
			t.Errorf("jiejiebox matrix missing %q", required)
		}
	}
	if strings.Contains(jiejiebox, `"target":"darwin/amd64"`) || strings.Contains(jiejiebox, `"target":"ios/amd64"`) || strings.Contains(jiejiebox, `"target":"tvos/`) {
		t.Error("jiejiebox Darwin matrix must contain only darwin/arm64 and ios/arm64")
	}
	linuxStart := strings.Index(text, "\n  linux:\n")
	if linuxStart < 0 || !strings.Contains(text[linuxStart:linuxStart+300], "if: needs.plan.outputs.profile != 'jiejiebox'") {
		t.Error("the linux build job must remain skipped for the controlled jiejiebox profile")
	}
}
