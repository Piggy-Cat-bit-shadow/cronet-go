package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
}
