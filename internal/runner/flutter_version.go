package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var flutterVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// PinnedFlutterVersion returns the version a project pins in .flutter-version,
// next to its pubspec.yaml or at the checkout root, or "" when it pins none.
// The value is a plain version number, so it is safe as a workflow output.
func PinnedFlutterVersion(sourceRoot, iosPath string) string {
	roots := []string{sourceRoot}
	if appRoot, err := FlutterProjectRoot(sourceRoot, iosPath); err == nil {
		roots = []string{appRoot, sourceRoot}
	}
	for _, root := range roots {
		path := filepath.Join(root, ".flutter-version")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64 {
			continue
		}
		contents, err := os.ReadFile(path)
		if version := strings.TrimSpace(string(contents)); err == nil && flutterVersionPattern.MatchString(version) {
			return version
		}
	}
	return ""
}
