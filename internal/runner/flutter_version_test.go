package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPinnedFlutterVersion(t *testing.T) {
	for contents, want := range map[string]string{"3.44.8\n": "3.44.8", "stable": "", "3.44.8\nx=y": "", "": ""} {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "app", "ios"), 0o755); err != nil {
			t.Fatal(err)
		}
		for path, data := range map[string]string{"app/pubspec.yaml": "name: app\n", ".flutter-version": contents} {
			if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(path)), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := PinnedFlutterVersion(root, "app/ios"); got != want {
			t.Errorf("PinnedFlutterVersion(%q) = %q, want %q", contents, got, want)
		}
	}
}
