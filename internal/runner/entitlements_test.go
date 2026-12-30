package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"howett.net/plist"
)

func TestAssociatedDomainsAreRecordedTakenAndNarrowed(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app := t.TempDir()
	contents, err := plist.Marshal(map[string]any{
		associatedDomainsKey:                    []string{"webcredentials:box.example.com", "applinks:example.com?mode=developer", "webcredentials:box.example.com"},
		"com.apple.security.application-groups": []string{"group.attacker"},
	}, plist.XMLFormat)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Runner.entitlements"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	settings := "Build settings for action build and target Runner:\n    CODE_SIGN_ENTITLEMENTS = Runner.entitlements\n    SRCROOT = " + root + "\n"
	path, ok := entitlementsFileFromBuildSettings([]byte(settings), root)
	if !ok {
		t.Fatal("the project entitlements file was not found")
	}
	if _, ok := entitlementsFileFromBuildSettings([]byte(settings), app); ok {
		t.Fatal("an entitlements file outside the checkout was accepted")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(app, entitlementsRequestFile)
	if err := os.WriteFile(request, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	domains := takeAssociatedDomainsRequest(app, &log)
	if !reflect.DeepEqual(domains, []string{"webcredentials:box.example.com"}) {
		t.Fatalf("domains = %v", domains)
	}
	if _, err := os.Lstat(request); !os.IsNotExist(err) {
		t.Fatal("the request file would be signed into the application")
	}

	profile := map[string]any{associatedDomainsKey: "*", "com.apple.security.application-groups": []any{"group.app"}}
	merged := mergeAssociatedDomains(profile, domains)
	if !reflect.DeepEqual(merged[associatedDomainsKey], domains) || profile[associatedDomainsKey] != "*" ||
		!reflect.DeepEqual(merged["com.apple.security.application-groups"], []any{"group.app"}) {
		t.Fatalf("merged = %v, profile = %v", merged, profile)
	}
	if merged := mergeAssociatedDomains(map[string]any{"a": "b"}, domains); len(merged) != 1 {
		t.Fatalf("a profile without the capability was widened: %v", merged)
	}
	if merged := mergeAssociatedDomains(profile, nil); merged[associatedDomainsKey] != "*" {
		t.Fatalf("an application without a request changed: %v", merged)
	}
}
