package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type gitTreeObject struct {
	Mode   string
	Type   string
	Object string
	Path   string
}

type gitIndexObject struct {
	Mode   string
	Object string
	Stage  string
	Path   string
}

func gitModeDescription(mode string) string {
	switch mode {
	case "120000":
		return "symlink"
	case "160000":
		return "gitlink"
	case "040000":
		return "tree"
	default:
		return "non-regular mode " + mode
	}
}

func isOrdinaryGitFileMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

func parseGitTreeObjects(raw []byte) ([]gitTreeObject, error) {
	var objects []gitTreeObject
	for _, record := range bytes.Split(bytes.TrimSuffix(raw, []byte{0}), []byte{0}) {
		if len(record) == 0 {
			continue
		}
		tab := bytes.IndexByte(record, '\t')
		if tab < 0 {
			return nil, fmt.Errorf("malformed git ls-tree record %q", record)
		}
		fields := strings.Fields(string(record[:tab]))
		if len(fields) != 3 {
			return nil, fmt.Errorf("malformed git ls-tree header %q", record[:tab])
		}
		objects = append(objects, gitTreeObject{Mode: fields[0], Type: fields[1], Object: fields[2], Path: string(record[tab+1:])})
	}
	return objects, nil
}

func gitTreeObjectsAtRef(directory, ref string, paths ...string) ([]gitTreeObject, error) {
	args := append([]string{"ls-tree", "-r", "-z", ref, "--"}, paths...)
	raw, err := gitNativeIdentityOutput(directory, args...)
	if err != nil {
		return nil, fmt.Errorf("list git tree %s: %w", ref, err)
	}
	return parseGitTreeObjects(raw)
}

func gitTreeObjectAtRef(directory, ref, path string) (gitTreeObject, error) {
	objects, err := gitTreeObjectsAtRef(directory, ref, path)
	if err != nil {
		return gitTreeObject{}, err
	}
	var found []gitTreeObject
	for _, object := range objects {
		if object.Path == path {
			found = append(found, object)
		}
	}
	if len(found) != 1 {
		return gitTreeObject{}, fmt.Errorf("git tree %s has %d entries for %s, want exactly one", ref, len(found), path)
	}
	object := found[0]
	if object.Type != "blob" || !isOrdinaryGitFileMode(object.Mode) {
		return gitTreeObject{}, fmt.Errorf("git tree %s path %s has type %s mode %s (%s); an ordinary regular file is required and links are refused",
			ref, path, object.Type, object.Mode, gitModeDescription(object.Mode))
	}
	return object, nil
}

func parseGitIndexObjects(raw []byte) ([]gitIndexObject, error) {
	var objects []gitIndexObject
	for _, record := range bytes.Split(bytes.TrimSuffix(raw, []byte{0}), []byte{0}) {
		if len(record) == 0 {
			continue
		}
		tab := bytes.IndexByte(record, '\t')
		if tab < 0 {
			return nil, fmt.Errorf("malformed git ls-files record %q", record)
		}
		fields := strings.Fields(string(record[:tab]))
		if len(fields) != 3 {
			return nil, fmt.Errorf("malformed git ls-files header %q", record[:tab])
		}
		objects = append(objects, gitIndexObject{Mode: fields[0], Object: fields[1], Stage: fields[2], Path: string(record[tab+1:])})
	}
	return objects, nil
}

func gitIndexObjects(directory string, paths ...string) ([]gitIndexObject, error) {
	args := append([]string{"ls-files", "--stage", "-z", "--"}, paths...)
	raw, err := gitNativeIdentityOutput(directory, args...)
	if err != nil {
		return nil, fmt.Errorf("list git staged tree: %w", err)
	}
	return parseGitIndexObjects(raw)
}

func gitIndexObjectForPath(directory, path string) (gitIndexObject, error) {
	objects, err := gitIndexObjects(directory, path)
	if err != nil {
		return gitIndexObject{}, err
	}
	var found []gitIndexObject
	for _, object := range objects {
		if object.Path == path {
			found = append(found, object)
		}
	}
	if len(found) != 1 {
		return gitIndexObject{}, fmt.Errorf("staged tree has %d entries for %s, want exactly one", len(found), path)
	}
	object := found[0]
	if object.Stage != "0" {
		return gitIndexObject{}, fmt.Errorf("staged path %s is at unmerged stage %s", path, object.Stage)
	}
	if !isOrdinaryGitFileMode(object.Mode) {
		return gitIndexObject{}, fmt.Errorf("staged path %s has mode %s (%s); an ordinary regular file is required and links are refused",
			path, object.Mode, gitModeDescription(object.Mode))
	}
	return object, nil
}

func readGitBlobObject(directory, object string) ([]byte, error) {
	raw, err := gitNativeIdentityOutput(directory, "cat-file", "blob", object)
	if err != nil {
		return nil, fmt.Errorf("read git blob %s: %w", object, err)
	}
	return raw, nil
}

func readStagedRegularBlob(directory, path string) ([]byte, error) {
	object, err := gitIndexObjectForPath(directory, path)
	if err != nil {
		return nil, err
	}
	return readGitBlobObject(directory, object.Object)
}

func readReferencedRegularBlob(directory, ref, path string) ([]byte, error) {
	object, err := gitTreeObjectAtRef(directory, ref, path)
	if err != nil {
		return nil, err
	}
	return readGitBlobObject(directory, object.Object)
}

// validatePreviousPublishedNativeTree pins the comparison baseline and refuses
// executable-link objects left in any path that a native publication can copy.
// Git stores a symlink as a 120000 blob, so cat-file alone cannot distinguish
// it from an ordinary payload without also checking the tree mode.
func validatePreviousPublishedNativeTree(directory, baseline string) error {
	entries, err := gitTreeObjectsAtRef(directory, baseline, "lib", "include", "include_cgo.go")
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if seen[entry.Path] {
			return fmt.Errorf("previous published tree %s contains duplicate path %s", baseline, entry.Path)
		}
		seen[entry.Path] = true
		if entry.Type != "blob" || !isOrdinaryGitFileMode(entry.Mode) {
			return fmt.Errorf("previous published tree %s path %s has type %s mode %s (%s); ordinary regular files are required and symlinks/gitlinks are refused",
				baseline, entry.Path, entry.Type, entry.Mode, gitModeDescription(entry.Mode))
		}
	}
	return nil
}

var controlledSharedNativeFiles = []string{
	"include/bidirectional_stream_c.h",
	"include/cronet.idl_c.h",
	"include/cronet_c.h",
	"include/cronet_export.h",
	"include/dummy.go",
	"include_cgo.go",
}

func expectedStagedTargetFiles(target string) []string {
	prefix := "lib/" + target + "/"
	var files []string
	for _, relative := range requiredControlledArtifactFiles(target) {
		if strings.HasPrefix(relative, prefix) {
			files = append(files, relative)
		}
	}
	sort.Strings(files)
	return files
}

func expectedControlledArtifactFileSet(target string) map[string]bool {
	files := make(map[string]bool)
	for _, relative := range requiredControlledArtifactFiles(target) {
		files[relative] = true
	}
	return files
}

func readControlledArtifactManifest(manifestPath string) (controlledArtifactManifest, error) {
	info, err := os.Lstat(manifestPath)
	if err != nil {
		return controlledArtifactManifest{}, fmt.Errorf("stat manifest: %w", err)
	}
	if !info.Mode().IsRegular() {
		return controlledArtifactManifest{}, fmt.Errorf("manifest %s is not an ordinary regular file (mode %s); symlinks are refused", manifestPath, info.Mode())
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return controlledArtifactManifest{}, fmt.Errorf("read manifest: %w", err)
	}
	var manifest controlledArtifactManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return controlledArtifactManifest{}, fmt.Errorf("decode manifest: %w", err)
	}
	return manifest, nil
}

func stagedArtifactMatches(blob []byte, recorded artifactManifestFile) bool {
	digest := sha256.Sum256(blob)
	return int64(len(blob)) == recorded.Bytes && strings.EqualFold(hex.EncodeToString(digest[:]), recorded.SHA256)
}

// validateStagedControlledNativeTree checks the actual staged Git tree, not
// merely the project working directory or the manifest's claims. Every
// protected path must be a regular file, the controlled target and shared
// inventories must be exact, and every staged blob must match the verified
// artifact manifest. An old file that directory-overlay failed to remove is
// therefore an unexpected staged file and fails closed.
func validateStagedControlledNativeTree(directory, manifestPath string) error {
	manifest, err := readControlledArtifactManifest(manifestPath)
	if err != nil {
		return err
	}
	artifacts := make(map[string]artifactManifestEntry, len(manifest.Artifacts))
	for _, artifact := range manifest.Artifacts {
		artifacts[artifact.Target] = artifact
	}
	objects, err := gitIndexObjects(directory, "lib", "include", "include_cgo.go")
	if err != nil {
		return err
	}
	byPath := make(map[string]gitIndexObject, len(objects))
	for _, object := range objects {
		if _, duplicate := byPath[object.Path]; duplicate {
			return fmt.Errorf("staged tree contains duplicate path %s", object.Path)
		}
		if object.Stage != "0" {
			return fmt.Errorf("staged path %s is at unmerged stage %s", object.Path, object.Stage)
		}
		if !isOrdinaryGitFileMode(object.Mode) {
			return fmt.Errorf("staged path %s has mode %s (%s); ordinary regular files are required and symlinks/gitlinks are refused",
				object.Path, object.Mode, gitModeDescription(object.Mode))
		}
		byPath[object.Path] = object
	}
	actualTargetPaths := make(map[string]map[string]bool, len(controlledPublishTargets))
	actualSharedPaths := make(map[string]bool)
	for path := range byPath {
		if strings.HasPrefix(path, "include/") || path == "include_cgo.go" || strings.HasPrefix(path, "include_cgo.go/") {
			actualSharedPaths[path] = true
			continue
		}
		for _, target := range controlledPublishTargets {
			if strings.HasPrefix(path, "lib/"+target+"/") {
				if actualTargetPaths[target] == nil {
					actualTargetPaths[target] = make(map[string]bool)
				}
				actualTargetPaths[target][path] = true
				break
			}
		}
	}
	firstArtifact := artifacts[controlledPublishTargets[0]]
	expectedShared := make(map[string]bool, len(controlledSharedNativeFiles))
	for _, path := range controlledSharedNativeFiles {
		expectedShared[path] = true
		if !actualSharedPaths[path] {
			return fmt.Errorf("staged tree is missing shared header/binding %s", path)
		}
		object := byPath[path]
		blob, err := readGitBlobObject(directory, object.Object)
		if err != nil {
			return fmt.Errorf("read staged shared file %s: %w", path, err)
		}
		recorded, ok := firstArtifact.Files[path]
		if !ok || !stagedArtifactMatches(blob, recorded) {
			return fmt.Errorf("staged shared header/binding %s does not match the validated artifact manifest", path)
		}
	}
	for path := range actualSharedPaths {
		if !expectedShared[path] {
			return fmt.Errorf("staged shared tree has unexpected extra file %s (stale or residual file refused)", path)
		}
	}
	for _, target := range controlledPublishTargets {
		expected := expectedStagedTargetFiles(target)
		expectedSet := make(map[string]bool, len(expected))
		artifact, ok := artifacts[target]
		if !ok {
			return fmt.Errorf("artifact manifest is missing controlled target %s", target)
		}
		for _, path := range expected {
			expectedSet[path] = true
			if !actualTargetPaths[target][path] {
				return fmt.Errorf("staged tree is missing required file %s", path)
			}
			object := byPath[path]
			blob, err := readGitBlobObject(directory, object.Object)
			if err != nil {
				return fmt.Errorf("read staged target file %s: %w", path, err)
			}
			recorded, ok := artifact.Files[path]
			if !ok || !stagedArtifactMatches(blob, recorded) {
				return fmt.Errorf("staged file %s does not match the validated artifact manifest", path)
			}
		}
		for path := range actualTargetPaths[target] {
			if !expectedSet[path] {
				return fmt.Errorf("staged target %s has unexpected extra file %s (stale or residual file refused)", target, path)
			}
		}
	}
	return nil
}

func lstatRegularFileWithoutSymlinkComponents(root, relative string) (os.FileInfo, error) {
	current := root
	var info os.FileInfo
	for _, component := range strings.Split(filepath.ToSlash(relative), "/") {
		current = filepath.Join(current, filepath.FromSlash(component))
		observed, err := os.Lstat(current)
		if err != nil {
			return nil, err
		}
		if observed.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a symlink; only ordinary regular files are accepted", filepath.ToSlash(relative))
		}
		info = observed
	}
	if info == nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not an ordinary regular file", filepath.ToSlash(relative))
	}
	return info, nil
}

func ensureOrdinaryPathComponents(directory, relative string) error {
	current := directory
	for _, component := range strings.Split(filepath.ToSlash(relative), "/") {
		current = filepath.Join(current, filepath.FromSlash(component))
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("destination path %s is a symlink; refusing to write through it", current)
		}
	}
	return nil
}

func copyPublishFile(source, destination string) (err error) {
	info, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("stat publish source %s: %w", source, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("publish source %s is not ordinary regular file (mode %s); symlinks are refused", source, info.Mode())
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	if err := ensureOrdinaryPathComponents(filepath.Dir(destination), filepath.Base(destination)); err != nil {
		return err
	}
	sourceFile, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open publish source %s: %w", source, err)
	}
	defer sourceFile.Close()
	destinationFile, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create publish destination %s: %w", destination, err)
	}
	_, copyErr := io.Copy(destinationFile, sourceFile)
	closeErr := destinationFile.Close()
	if copyErr != nil {
		return fmt.Errorf("copy %s to %s: %w", source, destination, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", destination, closeErr)
	}
	return nil
}

func copyPublishDirectory(source, destination string) error {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return err
	}
	if err := ensureOrdinaryPathComponents(filepath.Dir(destination), filepath.Base(destination)); err != nil {
		return err
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read publish source directory %s: %w", source, err)
	}
	for _, entry := range entries {
		sourcePath := filepath.Join(source, entry.Name())
		destinationPath := filepath.Join(destination, entry.Name())
		info, err := os.Lstat(sourcePath)
		if err != nil {
			return err
		}
		switch {
		case info.Mode().IsDir():
			if err := copyPublishDirectory(sourcePath, destinationPath); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyPublishFile(sourcePath, destinationPath); err != nil {
				return err
			}
		default:
			return fmt.Errorf("publish source %s is not an ordinary regular file or directory (mode %s); symlinks and special files are refused", sourcePath, info.Mode())
		}
	}
	return nil
}
