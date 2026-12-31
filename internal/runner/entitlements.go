package runner

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"howett.net/plist"
)

// Apple provisioning profiles list Associated Domains as the wildcard "*", so
// the profile alone can never yield an app that declares a concrete
// "applinks:<host>" or "webcredentials:<host>" entry, and Universal Links or
// Password AutoFill then never associate with the app. The project's own
// entitlements are therefore consulted for exactly this one key, and only for a
// deliberately narrow value shape.
//
// Trust boundary: the request file is produced by untrusted project code. It is
// carried inside the encrypted unsigned IPA, then removed from the application,
// parsed and sanitised by the signing job. Every other project-declared entitlement is ignored: the profile stays
// the only authority for them. Claiming a host the project does not control is
// harmless because iOS also requires that host to publish a matching
// apple-app-site-association file.
const (
	entitlementsRequestFile     = ".entitlements-request.xcent"
	associatedDomainsKey        = "com.apple.developer.associated-domains"
	maxEntitlementsRequestBytes = 64 * 1024
	maxAssociatedDomains        = 20
	maxAssociatedDomainLength   = 253 + len("webcredentials:*.")
)

// associatedDomainPattern accepts only applinks:<hostname> and
// webcredentials:<hostname>, each with an optional leading "*." label. Query
// parameters such as ?mode=developer, other service prefixes, ports, paths and
// single-label hosts are rejected.
var associatedDomainPattern = regexp.MustCompile(
	`^(applinks|webcredentials):(\*\.)?[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$`)

// sanitizeAssociatedDomains keeps the valid, de-duplicated entries in a stable
// order and reports how many were discarded. It never returns the discarded
// values so callers can log the count without echoing project-controlled text.
func sanitizeAssociatedDomains(values []string) (kept []string, dropped int) {
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if len(value) > maxAssociatedDomainLength || !associatedDomainPattern.MatchString(value) || seen[value] {
			dropped++
			continue
		}
		seen[value] = true
		kept = append(kept, value)
	}
	sort.Strings(kept)
	if len(kept) > maxAssociatedDomains {
		dropped += len(kept) - maxAssociatedDomains
		kept = kept[:maxAssociatedDomains]
	}
	return kept, dropped
}

// copyEntitlementsRequest makes the entitlements Xcode computed for the
// unsigned build available to the trusted packager. With code signing disabled
// they are not embedded in the app, but Xcode still writes them to a
// "<name>.app.xcent" file in the intermediates directory. The name follows the
// target, which need not match the product name, so every .xcent of the
// configuration is considered and the first that requests Associated Domains is
// used. It reports whether a request was recorded; a miss only means the
// profile's own entitlements are used, as before.
func copyEntitlementsRequest(derivedData, appPath, configuration string, log io.Writer) bool {
	root := filepath.Join(derivedData, "Build", "Intermediates.noindex")
	marker := string(filepath.Separator) + configuration + "-iphoneos" + string(filepath.Separator)
	var matches []string
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".app.xcent") && strings.Contains(path, marker) {
			matches = append(matches, path)
		}
		return nil
	})
	sort.Strings(matches)
	for _, match := range matches {
		data, err := readBoundedRegularFile(match, maxEntitlementsRequestBytes)
		if err != nil || !requestsAssociatedDomains(data) {
			continue
		}
		if err := os.WriteFile(filepath.Join(appPath, entitlementsRequestFile), data, 0600); err != nil {
			_, _ = fmt.Fprintln(log, "The build entitlements file could not be recorded.")
			return false
		}
		return true
	}
	_, _ = fmt.Fprintf(log, "Examined %d build entitlements file(s); none requested associated domains.\n", len(matches))
	return false
}

// requestsAssociatedDomains reports whether the project entitlements ask for
// associated domains, the only key this package honours.
func requestsAssociatedDomains(data []byte) bool {
	var request entitlementsRequest
	_, err := plist.Unmarshal(data, &request)
	return err == nil && len(request.Domains) > 0
}

// entitlementsRequest is the part of the project's entitlements that is read.
type entitlementsRequest struct {
	Domains []string `plist:"com.apple.developer.associated-domains"`
}

// entitlementsFileFromBuildSettings finds the project's own entitlements file
// from `xcodebuild -showBuildSettings` output. It is the fallback for builds in
// which no .xcent is produced. The file must resolve inside sourceRoot.
func entitlementsFileFromBuildSettings(settings []byte, sourceRoot string) (string, bool) {
	var entitlements, srcroot string
	flush := func() (string, bool) {
		if entitlements == "" || srcroot == "" {
			return "", false
		}
		path := entitlements
		if !filepath.IsAbs(path) {
			path = filepath.Join(srcroot, path)
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || !pathWithin(sourceRoot, resolved) {
			return "", false
		}
		return resolved, true
	}
	for _, line := range strings.Split(string(settings), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "Build settings for action"):
			if path, ok := flush(); ok {
				return path, true
			}
			entitlements, srcroot = "", ""
		case strings.HasPrefix(trimmed, "CODE_SIGN_ENTITLEMENTS = "):
			entitlements = strings.TrimSpace(strings.TrimPrefix(trimmed, "CODE_SIGN_ENTITLEMENTS = "))
		case strings.HasPrefix(trimmed, "SRCROOT = "):
			srcroot = strings.TrimSpace(strings.TrimPrefix(trimmed, "SRCROOT = "))
		}
	}
	return flush()
}

// recordEntitlementsFromSettings is the fallback for copyEntitlementsRequest.
func recordEntitlementsFromSettings(run executor, iosRoot, sourceRoot string, container []string, scheme, configuration, appPath string) {
	args := append(append([]string{}, container...), "-scheme", scheme, "-configuration", configuration,
		"-destination", "generic/platform=iOS", "-showBuildSettings")
	output, err := run.capture(iosRoot, "xcodebuild", args...)
	if err != nil {
		return
	}
	path, ok := entitlementsFileFromBuildSettings(output, sourceRoot)
	if !ok {
		_, _ = fmt.Fprintln(run.log, "No project entitlements file was found in the build settings.")
		return
	}
	data, err := readBoundedRegularFile(path, maxEntitlementsRequestBytes)
	if err != nil || !requestsAssociatedDomains(data) {
		_, _ = fmt.Fprintln(run.log, "The project entitlements file does not request associated domains.")
		return
	}
	if err := os.WriteFile(filepath.Join(appPath, entitlementsRequestFile), data, 0600); err != nil {
		_, _ = fmt.Fprintln(run.log, "The project entitlements file could not be recorded.")
	}
}

// recordFlutterEntitlements records the request of a Flutter project. `flutter
// build ios` runs xcodebuild itself, on the Runner scheme and in its own derived
// data, so the entitlements file is read from the build settings.
func recordFlutterEntitlements(run executor, iosRoot, sourceRoot, configuration, appPath string) {
	workspace, project, err := findXcodeContainer(iosRoot)
	if err != nil {
		_, _ = fmt.Fprintln(run.log, "No Xcode project was found to read the project entitlements from.")
		return
	}
	container := []string{"-project", project}
	if workspace != "" {
		container = []string{"-workspace", workspace}
	}
	if configuration == "" {
		configuration = "Release"
	}
	recordEntitlementsFromSettings(run, iosRoot, sourceRoot, container, "Runner", configuration, appPath)
}

// takeAssociatedDomainsRequest reads and deletes the request file from an
// extracted application and returns the sanitised domains. The file is always
// removed so it can never be signed into the bundle. Problems never fail the
// deployment; they only mean no domains are requested.
func takeAssociatedDomainsRequest(appPath string, log io.Writer) []string {
	path := filepath.Join(appPath, entitlementsRequestFile)
	data, err := readBoundedRegularFile(path, maxEntitlementsRequestBytes)
	_ = os.RemoveAll(path)
	if err != nil {
		return nil
	}
	var request entitlementsRequest
	if _, err := plist.Unmarshal(data, &request); err != nil {
		_, _ = fmt.Fprintln(log, "The recorded build entitlements were not a valid property list and were ignored.")
		return nil
	}
	kept, dropped := sanitizeAssociatedDomains(request.Domains)
	_, _ = fmt.Fprintf(log, "Accepted associated domains %v; ignored %d.\n", kept, dropped)
	return kept
}

func readBoundedRegularFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("not a bounded regular file")
	}
	return os.ReadFile(path)
}

// mergeAssociatedDomains returns the entitlements to sign with: the profile's
// entitlements, with only the Associated Domains value narrowed to the
// requested hosts the profile permits. The profile's map is never modified.
// A profile without the key, or without any permitted request, is returned
// unchanged, so this can only ever narrow what the profile already grants.
func mergeAssociatedDomains(profileEntitlements map[string]any, requested []string) map[string]any {
	if len(requested) == 0 {
		return profileEntitlements
	}
	current, ok := profileEntitlements[associatedDomainsKey]
	if !ok {
		return profileEntitlements
	}
	allowAll := false
	allowed := map[string]bool{}
	switch value := current.(type) {
	case string:
		allowAll = value == "*"
		allowed[value] = true
	case []any:
		for _, item := range value {
			if text, isText := item.(string); isText {
				allowAll = allowAll || text == "*"
				allowed[text] = true
			}
		}
	case []string:
		for _, text := range value {
			allowAll = allowAll || text == "*"
			allowed[text] = true
		}
	default:
		return profileEntitlements
	}
	granted := make([]string, 0, len(requested))
	for _, domain := range requested {
		if allowAll || allowed[domain] {
			granted = append(granted, domain)
		}
	}
	if len(granted) == 0 {
		return profileEntitlements
	}
	merged := make(map[string]any, len(profileEntitlements))
	for key, value := range profileEntitlements {
		merged[key] = value
	}
	merged[associatedDomainsKey] = granted
	return merged
}
