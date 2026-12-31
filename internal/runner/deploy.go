package runner

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- Apple profile certificate identifiers are SHA-1 fingerprints, not signatures.
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"filippo.io/age"
	"howett.net/plist"
)

const (
	maxDeployIPABytes = int64(1024 * 1024 * 1024)
	maxDeployEntries  = 100000
	maxSecretBytes    = 2 * 1024 * 1024
	maxProfiles       = 100
	maxProfileBytes   = 512 * 1024
	maxAppExtensions  = 16
	maxWatchApps      = 1
)

var (
	ErrDeployFailed = errors.New("private TestFlight deployment failed; download the encrypted diagnostic log")
	appleIDPattern  = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	issuerPattern   = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)
	identityPattern = regexp.MustCompile(`(?m)^\s*[0-9]+\)\s+([0-9A-Fa-f]{40})\s+"([^"\r\n]+)"`)
	buildPattern    = regexp.MustCompile(`^[1-9][0-9]{0,17}(?:\.[1-9][0-9]{0,17}){0,2}$`)
)

// TestFlightOptions identifies only trusted-runner temporary files. Secret
// values are read from and immediately removed from the process environment.
type TestFlightOptions struct {
	EncryptedIPAPath string
	LogPath          string
	BuildNumber      string
	// Platform is PlatformIOS (also when empty) or PlatformMacOS, whose
	// unsigned package holds a macOS application bundle to sign for the Mac
	// App Store and upload as an installer package.
	Platform string
}

type appleCredentials struct {
	ageIdentity string
	p12         string
	p12Password string
	profile     string
	profiles    string
	teamID      string
	apiKey      string
	apiKeyID    string
	issuerID    string
	// The Mac Installer Distribution identity that signs a macOS installer
	// package. Optional: without it a macOS deployment creates one through
	// the App Store Connect API and returns it encrypted for storage.
	installerP12         string
	installerP12Password string
}

type provisioningProfile struct {
	UUID                  string         `plist:"UUID"`
	Name                  string         `plist:"Name"`
	ExpirationDate        time.Time      `plist:"ExpirationDate"`
	Platform              []string       `plist:"Platform"`
	TeamIdentifier        []string       `plist:"TeamIdentifier"`
	DeveloperCertificates [][]byte       `plist:"DeveloperCertificates"`
	ProvisionedDevices    []string       `plist:"ProvisionedDevices"`
	ProvisionsAllDevices  bool           `plist:"ProvisionsAllDevices"`
	Entitlements          map[string]any `plist:"Entitlements"`
}

type provisioningProfileCandidate struct {
	path    string
	profile provisioningProfile
}

// embeddedKind says what an embedded bundle is, which decides how its bundle
// identifier is validated against the bundle that contains it.
type embeddedKind int

const (
	embeddedExtension embeddedKind = iota // PlugIns/*.appex, in the app or in a watch app
	embeddedWatchApp                      // Watch/*.app
)

// embeddedBundle is one bundle nested in the application: an app extension
// from a PlugIns directory or a watch application from the Watch directory.
// Each is its own App ID, so it is provisioned and signed with its own App
// Store profile before the bundle that contains it. parent is the path of
// that containing bundle (the application, or a watch application).
type embeddedBundle struct {
	path   string
	parent string
	kind   embeddedKind
}

// embeddedBundleLabel names the bundle kind in error messages.
func (kind embeddedKind) label() string {
	if kind == embeddedWatchApp {
		return "watch application"
	}
	return "app extension"
}

// signingTarget is one bundle and the entitlements it is signed with.
type signingTarget struct {
	path             string
	entitlementsPath string
}

// ExecuteTestFlight decrypts an authenticated unsigned IPA, signs it without
// executing private project code, uploads it, encrypts diagnostics for the
// local CLI, and removes every plaintext and credential file.
func ExecuteTestFlight(ctx context.Context, options *TestFlightOptions, recipient, encryptedDir string) error {
	if err := options.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(options.LogPath), 0700); err != nil {
		return fmt.Errorf("prepare private deployment output")
	}
	logFile, err := os.OpenFile(options.LogPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("prepare private deployment log")
	}
	credentials, credentialErr := takeAppleCredentials()
	deployErr := credentialErr
	var createdInstaller *macInstallerIdentity
	if deployErr == nil {
		if options.Platform == PlatformMacOS {
			deployErr = deployMacAppStore(ctx, options, credentials, logFile, &createdInstaller)
		} else {
			deployErr = deployTestFlight(ctx, options, credentials, logFile)
		}
	}
	if deployErr != nil {
		_, _ = fmt.Fprintf(logFile, "\nDeployment failed: %v\n", deployErr)
	}
	_ = logFile.Sync()
	_ = logFile.Close()
	if err := EncryptArtifacts(recipient, options.LogPath, "", encryptedDir); err != nil {
		return fmt.Errorf("encrypt private deployment diagnostics")
	}
	// A created installer identity is returned even when the upload failed,
	// so the certificate it holds is never wasted.
	if createdInstaller != nil {
		if err := encryptMacInstallerIdentity(recipient, createdInstaller, encryptedDir); err != nil {
			return fmt.Errorf("encrypt created Mac installer identity")
		}
	}
	if deployErr != nil {
		return ErrDeployFailed
	}
	return nil
}

func (options *TestFlightOptions) validate() error {
	if options == nil || !filepath.IsAbs(options.EncryptedIPAPath) || !filepath.IsAbs(options.LogPath) {
		return fmt.Errorf("deployment paths must be absolute")
	}
	if filepath.Base(options.EncryptedIPAPath) != "App.ipa.age" || filepath.Base(options.LogPath) != "build.log" {
		return fmt.Errorf("invalid deployment paths")
	}
	if !buildPattern.MatchString(options.BuildNumber) {
		return fmt.Errorf("invalid TestFlight build number")
	}
	if options.Platform != "" && options.Platform != PlatformIOS && options.Platform != PlatformMacOS {
		return fmt.Errorf("invalid deployment platform")
	}
	return nil
}

func takeAppleCredentials() (*appleCredentials, error) {
	takeRaw := func(name string) string {
		value := os.Getenv(name)
		_ = os.Unsetenv(name)
		return value
	}
	take := func(name string) string { return strings.TrimSpace(takeRaw(name)) }
	credentials := &appleCredentials{
		ageIdentity: take("APPLE_SIGNING_AGE_IDENTITY"),
		p12:         take("APPLE_DISTRIBUTION_P12"),
		p12Password: takeRaw("APPLE_DISTRIBUTION_P12_PASSWORD"),
		profile:     take("APPLE_PROVISIONING_PROFILE"),
		profiles:    take("APPLE_PROVISIONING_PROFILES"),
		teamID:      take("APPLE_TEAM_ID"),
		apiKey:      take("ASC_API_KEY_P8"),
		apiKeyID:    take("ASC_KEY_ID"),
		issuerID:    take("ASC_ISSUER_ID"),

		installerP12:         take("MAC_INSTALLER_P12"),
		installerP12Password: takeRaw("MAC_INSTALLER_P12_PASSWORD"),
	}
	if credentials.ageIdentity == "" || credentials.p12 == "" || credentials.p12Password == "" ||
		(credentials.profile == "" && credentials.profiles == "" && credentials.issuerID == "") || credentials.teamID == "" ||
		credentials.apiKey == "" || credentials.apiKeyID == "" {
		return nil, fmt.Errorf("protected Apple environment is incomplete")
	}
	if !appleIDPattern.MatchString(credentials.teamID) || !appleIDPattern.MatchString(credentials.apiKeyID) ||
		(credentials.issuerID != "" && !issuerPattern.MatchString(credentials.issuerID)) {
		return nil, fmt.Errorf("protected Apple environment contains invalid identifiers")
	}
	return credentials, nil
}

func deployTestFlight(ctx context.Context, options *TestFlightOptions, credentials *appleCredentials, privateLog io.Writer) error {
	workRoot, err := os.MkdirTemp(filepath.Dir(options.LogPath), ".testflight-")
	if err != nil {
		return fmt.Errorf("prepare deployment workspace")
	}
	defer func() { _ = os.RemoveAll(workRoot) }()
	privateHome := filepath.Join(workRoot, "home")
	if err := os.Mkdir(privateHome, 0700); err != nil {
		return fmt.Errorf("prepare isolated deployment home")
	}
	signingHome := strings.TrimSpace(os.Getenv("HOME"))
	if !filepath.IsAbs(signingHome) {
		return fmt.Errorf("prepare signing environment")
	}
	run := executor{ctx: ctx, env: ChildEnvironment(workRoot, signingHome), log: privateLog}
	uploadRun := executor{ctx: ctx, env: ChildEnvironment(workRoot, privateHome), log: privateLog}

	identity, err := age.ParseX25519Identity(credentials.ageIdentity)
	if err != nil {
		return fmt.Errorf("parse signing transport identity")
	}
	unsignedIPA := filepath.Join(workRoot, "unsigned.ipa")
	if err := decryptFileBounded(identity, options.EncryptedIPAPath, unsignedIPA, maxDeployIPABytes); err != nil {
		return err
	}
	payloadRoot := filepath.Join(workRoot, "unsigned")
	appPath, err := extractUnsignedIPA(unsignedIPA, payloadRoot)
	_ = os.Remove(unsignedIPA)
	if err != nil {
		return err
	}
	associatedDomains := takeAssociatedDomainsRequest(appPath, privateLog)
	embedded, err := discoverEmbeddedBundles(appPath)
	if err != nil {
		return err
	}
	if err := setExportComplianceIfUnset(filepath.Join(appPath, "Info.plist")); err != nil {
		return err
	}
	bundleID, err := readBundleID(filepath.Join(appPath, "Info.plist"))
	if err != nil {
		return err
	}
	shortVersion, err := readBundleShortVersion(filepath.Join(appPath, "Info.plist"))
	if err != nil {
		return err
	}
	embeddedIDs, err := validateEmbeddedBundles(embedded, appPath, bundleID)
	if err != nil {
		return err
	}

	// A profile stashed in APPLE_PROVISIONING_PROFILE(S) is a manual, write-only
	// secret that has to be re-uploaded whenever a project's bundle identifier
	// changes. When an App Store Connect issuer ID is configured, discover or
	// create a matching profile through the API instead, so a new bundle
	// identifier never needs a person to touch these secrets by hand. The same
	// client reads which build numbers are already taken.
	var publisher *appStoreConnectClient
	if credentials.issuerID != "" {
		publisher, err = newAppStoreConnectClient(credentials.apiKeyID, credentials.issuerID, credentials.apiKey)
		if err != nil {
			return err
		}
	}
	buildNumber := options.BuildNumber
	if publisher != nil && shortVersion != "" {
		free, numberErr := monotonicBuildNumber(ctx, publisher, bundleID, shortVersion, buildNumber)
		if numberErr != nil {
			// Apple still refuses a number that is taken, so nothing is at risk.
			_, _ = fmt.Fprintf(privateLog, "Could not read the existing TestFlight builds: %v\n", numberErr)
		} else {
			buildNumber = free
		}
	}
	_, _ = fmt.Fprintf(privateLog, "Using TestFlight build number %s.\n", buildNumber)
	if err := setBundleBuildNumber(filepath.Join(appPath, "Info.plist"), buildNumber); err != nil {
		return err
	}
	for _, bundle := range embedded {
		// App Store Connect refuses an embedded bundle whose build number
		// differs from its application's, and the application's was just
		// replaced. A watch application and its extensions must also carry
		// the companion application's marketing version.
		infoPath := filepath.Join(bundle.path, "Info.plist")
		if err := setBundleBuildNumber(infoPath, buildNumber); err != nil {
			return err
		}
		if shortVersion != "" && isInsideWatchApp(embedded, bundle) {
			if err := setBundleShortVersion(infoPath, shortVersion); err != nil {
				return err
			}
		}
	}

	secretsDir := filepath.Join(workRoot, "credentials")
	if err := os.Mkdir(secretsDir, 0700); err != nil {
		return fmt.Errorf("prepare credential files")
	}
	p12Path := filepath.Join(secretsDir, "distribution.p12")
	apiKeyPath := filepath.Join(workRoot, "private_keys", "AuthKey_"+credentials.apiKeyID+".p8")
	if err := writeBase64Secret(credentials.p12, p12Path); err != nil {
		return fmt.Errorf("decode distribution certificate")
	}
	profilePaths, err := materializeProvisioningProfiles(credentials.profile, credentials.profiles, secretsDir)
	if err != nil {
		return err
	}
	if err := writeTextOrBase64Secret(credentials.apiKey, apiKeyPath, "PRIVATE KEY"); err != nil {
		return fmt.Errorf("decode App Store Connect key")
	}

	keychainPath := filepath.Join(workRoot, "signing.keychain-db")
	keychainPassword, err := randomPassword()
	if err != nil {
		return fmt.Errorf("create temporary keychain password")
	}
	defer func() { _ = run.runSecurity(workRoot, "delete-keychain", keychainPath) }()
	if err := run.runSecurity(workRoot, "create-keychain", "-p", keychainPassword, keychainPath); err != nil {
		return err
	}
	if err := run.runSecurity(workRoot, "set-keychain-settings", "-lut", "21600", keychainPath); err != nil {
		return err
	}
	if err := run.runSecurity(workRoot, "unlock-keychain", "-p", keychainPassword, keychainPath); err != nil {
		return err
	}
	if err := run.runSecurity(workRoot, "import", p12Path, "-P", credentials.p12Password,
		"-T", "/usr/bin/codesign", "-t", "cert", "-f", "pkcs12", "-k", keychainPath); err != nil {
		return err
	}
	if err := run.runSecurity(workRoot, "set-key-partition-list", "-S", "apple-tool:,apple:,codesign:", "-s", "-k", keychainPassword, keychainPath); err != nil {
		return err
	}
	if err := run.runSecurity(workRoot, "list-keychains", "-d", "user", "-s", keychainPath); err != nil {
		return err
	}
	// Keep code-signing identity discovery scoped to the disposable keychain.
	identityOutput, err := run.capture(workRoot, "/usr/bin/security", "find-identity", "-v", "-p", "codesigning", keychainPath)
	if err != nil {
		return err
	}
	identityMatch := identityPattern.FindStringSubmatch(string(identityOutput))
	if len(identityMatch) != 3 || !strings.HasPrefix(identityMatch[2], "Apple Distribution: ") ||
		!strings.HasSuffix(identityMatch[2], "("+credentials.teamID+")") {
		return fmt.Errorf("distribution signing identity was not imported")
	}
	identityFingerprint, signingIdentity := identityMatch[1], identityMatch[2]

	parseCandidate := func(candidatePath string) (provisioningProfileCandidate, error) {
		profileOutput, captureErr := run.capture(workRoot, "/usr/bin/security", "cms", "-D", "-i", candidatePath, "-k", keychainPath)
		if captureErr != nil {
			return provisioningProfileCandidate{}, captureErr
		}
		var candidate provisioningProfile
		if _, unmarshalErr := plist.Unmarshal(profileOutput, &candidate); unmarshalErr != nil {
			return provisioningProfileCandidate{}, fmt.Errorf("parse provisioning profile bundle")
		}
		return provisioningProfileCandidate{path: candidatePath, profile: candidate}, nil
	}

	stored := make([]provisioningProfileCandidate, 0, len(profilePaths))
	for _, candidatePath := range profilePaths {
		candidate, parseErr := parseCandidate(candidatePath)
		if parseErr != nil {
			return parseErr
		}
		stored = append(stored, candidate)
	}

	// Resolves the profile for one bundle identifier: the protected stored
	// profiles plus whatever App Store Connect already holds for it, creating
	// one only when none of those authorizes the imported certificate. Each
	// bundle downloads into its own directory, because the API file names
	// repeat from one identifier to the next.
	resolveProfile := func(identifier, destinationDir string) (provisioningProfileCandidate, error) {
		candidates := append([]provisioningProfileCandidate(nil), stored...)
		var bundleResourceID string
		if publisher != nil {
			if err := os.Mkdir(destinationDir, 0700); err != nil {
				return provisioningProfileCandidate{}, fmt.Errorf("prepare provisioning profile workspace")
			}
			resourceID, downloaded, discoverErr := downloadASCProvisioningProfiles(ctx, publisher, identifier, destinationDir)
			if discoverErr != nil {
				if len(stored) == 0 {
					return provisioningProfileCandidate{}, discoverErr
				}
				_, _ = fmt.Fprintf(privateLog, "App Store Connect profile discovery for %s failed: %v\nTrying protected fallback profiles.\n", identifier, discoverErr)
			} else {
				bundleResourceID = resourceID
				for _, candidatePath := range downloaded {
					candidate, parseErr := parseCandidate(candidatePath)
					if parseErr != nil {
						return provisioningProfileCandidate{}, parseErr
					}
					candidates = append(candidates, candidate)
				}
			}
		}
		selected, selectErr := selectProvisioningProfile(candidates, credentials.teamID, identifier, identityFingerprint)
		if selectErr != nil && publisher != nil && bundleResourceID != "" {
			createdPath, createErr := createASCProvisioningProfile(ctx, publisher, bundleResourceID, identifier, identityFingerprint, destinationDir)
			if createErr != nil {
				return provisioningProfileCandidate{}, createErr
			}
			created, parseErr := parseCandidate(createdPath)
			if parseErr != nil {
				return provisioningProfileCandidate{}, parseErr
			}
			candidates = append(candidates, created)
			selected, selectErr = selectProvisioningProfile(candidates, credentials.teamID, identifier, identityFingerprint)
			if selectErr == nil {
				_, _ = fmt.Fprintf(privateLog, "Created an App Store provisioning profile for %s through the App Store Connect API.\n", identifier)
			}
		}
		return selected, selectErr
	}

	// Installs a bundle's selected profile, embeds it, and writes the
	// entitlements it is signed with: what the profile grants, with Associated
	// Domains narrowed to the hosts the project asked for.
	prepareBundle := func(bundlePath string, selected provisioningProfileCandidate, entitlementsPath string, domains []string) error {
		installedProfile := filepath.Join(privateHome, "Library", "MobileDevice", "Provisioning Profiles", selected.profile.UUID+".mobileprovision")
		if err := copyPrivateFile(selected.path, installedProfile); err != nil {
			return fmt.Errorf("install provisioning profile")
		}
		if err := copyPrivateFile(selected.path, filepath.Join(bundlePath, "embedded.mobileprovision")); err != nil {
			return fmt.Errorf("embed provisioning profile")
		}
		entitlements, err := plist.Marshal(mergeAssociatedDomains(selected.profile.Entitlements, domains), plist.XMLFormat)
		if err != nil || os.WriteFile(entitlementsPath, entitlements, 0600) != nil {
			return fmt.Errorf("prepare signing entitlements")
		}
		return nil
	}

	selected, err := resolveProfile(bundleID, filepath.Join(secretsDir, "profiles-app"))
	if err != nil {
		return err
	}
	application := signingTarget{path: appPath, entitlementsPath: filepath.Join(secretsDir, "entitlements.plist")}
	if err := prepareBundle(application.path, selected, application.entitlementsPath, associatedDomains); err != nil {
		return err
	}
	embeddedTargets := make([]signingTarget, 0, len(embedded))
	for index, bundle := range embedded {
		selected, err := resolveProfile(embeddedIDs[index], filepath.Join(secretsDir, fmt.Sprintf("profiles-embedded-%02d", index)))
		if err != nil {
			return fmt.Errorf("%s %s: %w", bundle.kind.label(), embeddedIDs[index], err)
		}
		target := signingTarget{
			path:             bundle.path,
			entitlementsPath: filepath.Join(secretsDir, fmt.Sprintf("entitlements-embedded-%02d.plist", index)),
		}
		if err := prepareBundle(target.path, selected, target.entitlementsPath, nil); err != nil {
			return err
		}
		embeddedTargets = append(embeddedTargets, target)
	}
	if err := signApplication(run, application, embeddedTargets, signingIdentity, keychainPath); err != nil {
		return err
	}

	signedIPA := filepath.Join(workRoot, "App.ipa")
	if err := run.run(payloadRoot, "/usr/bin/ditto", "-c", "-k", "--sequesterRsrc", "--keepParent", "Payload", signedIPA); err != nil {
		return err
	}
	info, err := os.Stat(signedIPA)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("signed IPA packaging produced no output")
	}
	if err := uploadRun.runAltool(workRoot, altoolArgs("--validate-app", signedIPA, credentials)...); err != nil {
		return fmt.Errorf("validation with App Store Connect failed")
	}
	if err := uploadRun.runAltool(workRoot, altoolArgs("--upload-app", signedIPA, credentials)...); err != nil {
		return fmt.Errorf("upload to App Store Connect failed")
	}
	_, _ = fmt.Fprintln(privateLog, "App Store Connect accepted the signed IPA upload.")
	return nil
}

// runSecurity runs /usr/bin/security, whose arguments carry keychain secrets.
func (e executor) runSecurity(dir string, args ...string) error {
	_, err := e.runSensitiveOutput(dir, "/usr/bin/security", args...)
	return err
}

// runSensitiveOutput runs a command whose arguments carry secrets: the log gets
// its output but not its arguments. The output is also returned.
func (e executor) runSensitiveOutput(dir, program string, args ...string) (string, error) {
	var output bytes.Buffer
	_, _ = fmt.Fprintf(e.log, "\n$ %s [arguments redacted]\n", filepath.Base(program))
	cmd := exec.CommandContext(e.ctx, program, args...)
	cmd.Dir, cmd.Env = dir, e.env
	cmd.Stdout = io.MultiWriter(e.log, &output)
	cmd.Stderr = io.MultiWriter(e.log, &output)
	if err := cmd.Run(); err != nil {
		return output.String(), fmt.Errorf("%s failed: %w", filepath.Base(program), err)
	}
	return output.String(), nil
}

// runAltool runs altool like runSensitive and also reads what it printed: altool
// can exit 0 after "UPLOAD FAILED" or "VERIFY FAILED" (App Store Connect refused
// the package), which must not be reported as an accepted upload.
func (e executor) runAltool(dir string, args ...string) error {
	output, err := e.runSensitiveOutput(dir, "/usr/bin/xcrun", args...)
	if err != nil {
		return err
	}
	if altoolReportedFailure(output) {
		return fmt.Errorf("altool reported a failure")
	}
	return nil
}

// altoolReportedFailure reports whether altool's output says App Store Connect
// refused the package, whatever its exit status was.
func altoolReportedFailure(output string) bool {
	for _, marker := range []string{"UPLOAD FAILED", "VERIFY FAILED", "Failed to upload package", "Failed to validate package"} {
		if strings.Contains(output, marker) {
			return true
		}
	}
	return false
}

func decryptFileBounded(identity age.Identity, sourcePath, destinationPath string, limit int64) error {
	source, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("open encrypted unsigned IPA")
	}
	defer source.Close()
	reader, err := age.Decrypt(source, identity)
	if err != nil {
		return fmt.Errorf("decrypt unsigned IPA")
	}
	destination, err := os.OpenFile(destinationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("prepare unsigned IPA")
	}
	defer destination.Close()
	written, err := io.Copy(destination, io.LimitReader(reader, limit+1))
	if err != nil || written == 0 || written > limit {
		_ = os.Remove(destinationPath)
		return fmt.Errorf("invalid unsigned IPA ciphertext")
	}
	return nil
}

func extractUnsignedIPA(ipaPath, destinationRoot string) (string, error) {
	reader, err := zip.OpenReader(ipaPath)
	if err != nil {
		return "", fmt.Errorf("open unsigned IPA")
	}
	defer func() { _ = reader.Close() }()
	if len(reader.File) == 0 || len(reader.File) > maxDeployEntries {
		return "", fmt.Errorf("invalid unsigned IPA entry count")
	}
	var total uint64
	for _, entry := range reader.File {
		rawName := entry.Name
		name := strings.TrimSuffix(rawName, "/")
		clean := path.Clean(name)
		if name == "" || clean != name || strings.HasPrefix(rawName, "/") || strings.Contains(rawName, `\`) ||
			(clean != "Payload" && !strings.HasPrefix(clean, "Payload/")) || entry.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("unsafe unsigned IPA member")
		}
		if entry.UncompressedSize64 > uint64(maxDeployIPABytes*2) || total > uint64(maxDeployIPABytes*2)-entry.UncompressedSize64 {
			return "", fmt.Errorf("unsigned IPA expands beyond the allowed size")
		}
		total += entry.UncompressedSize64
		destination := filepath.Join(destinationRoot, filepath.FromSlash(clean))
		if !pathWithin(destinationRoot, destination) {
			return "", fmt.Errorf("unsigned IPA member escapes extraction root")
		}
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(destination, 0700); err != nil {
				return "", fmt.Errorf("extract unsigned IPA")
			}
			mode := entry.Mode().Perm() & 0755
			if mode == 0 {
				mode = 0755
			}
			if err := os.Chmod(destination, mode); err != nil {
				return "", fmt.Errorf("extract unsigned IPA")
			}
			continue
		}
		if !entry.Mode().IsRegular() {
			return "", fmt.Errorf("unsupported unsigned IPA member")
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			return "", fmt.Errorf("extract unsigned IPA")
		}
		source, err := entry.Open()
		if err != nil {
			return "", fmt.Errorf("extract unsigned IPA")
		}
		mode := entry.Mode().Perm() & 0755
		if mode == 0 {
			mode = 0644
		}
		if entry.Mode().Perm()&0111 != 0 {
			mode |= 0111
		}
		target, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			source.Close()
			return "", fmt.Errorf("extract unsigned IPA")
		}
		_, copyErr := io.Copy(target, source)
		closeErr := target.Close()
		source.Close()
		if copyErr != nil || closeErr != nil {
			return "", fmt.Errorf("extract unsigned IPA")
		}
	}
	payload := filepath.Join(destinationRoot, "Payload")
	entries, err := os.ReadDir(payload)
	if err != nil {
		return "", fmt.Errorf("unsigned IPA has no Payload directory")
	}
	var apps []string
	for _, entry := range entries {
		if entry.IsDir() && strings.HasSuffix(entry.Name(), ".app") {
			apps = append(apps, filepath.Join(payload, entry.Name()))
		}
	}
	if len(apps) != 1 {
		return "", fmt.Errorf("unsigned IPA must contain exactly one application")
	}
	return apps[0], nil
}

// discoverEmbeddedBundles returns every embedded bundle this runner signs, in
// signing order (inside out), and fails closed on any other nested bundle.
//
// Two layouts are signed. PlugIns/*.appex in the application is an app
// extension. Watch/*.app is a watch application, and a watch application may
// itself hold PlugIns/*.appex. Each is an App ID of its own whose App Store
// profile comes from the same discovery that serves the application. The
// result lists the application's extensions first, then for each watch
// application its extensions followed by the watch application itself, so
// every bundle is signed before the bundle that contains it.
//
// App Clips, XPC services, ExtensionKit extensions, a second Watch or PlugIns
// directory elsewhere, and bundles nested deeper than a watch application's
// extensions need provisioning this runner does not perform, so they are
// refused rather than uploaded half-signed.
func discoverEmbeddedBundles(appPath string) ([]embeddedBundle, error) {
	pluginsRoot := filepath.Join(appPath, "PlugIns")
	watchRoot := filepath.Join(appPath, "Watch")
	var extensions, watchApps, watchExtensions []embeddedBundle
	counts := map[string]int{}
	isWatchApp := func(dir string) bool {
		for _, watch := range watchApps {
			if watch.path == dir {
				return true
			}
		}
		return false
	}
	err := filepath.WalkDir(appPath, func(current string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if current == appPath || !entry.IsDir() {
			return nil
		}
		name := strings.ToLower(entry.Name())
		parent := filepath.Dir(current)
		switch {
		case parent == pluginsRoot:
			if !strings.HasSuffix(name, ".appex") {
				return fmt.Errorf("PlugIns may contain only app extension bundles")
			}
			if counts[appPath]++; counts[appPath] > maxAppExtensions {
				return fmt.Errorf("application contains more than %d app extensions", maxAppExtensions)
			}
			extensions = append(extensions, embeddedBundle{path: current, parent: appPath, kind: embeddedExtension})
			return nil
		case parent == watchRoot:
			if !strings.HasSuffix(name, ".app") {
				return fmt.Errorf("the Watch directory may contain only watch application bundles")
			}
			if len(watchApps) == maxWatchApps {
				return fmt.Errorf("application contains more than %d watch application", maxWatchApps)
			}
			watchApps = append(watchApps, embeddedBundle{path: current, parent: appPath, kind: embeddedWatchApp})
			return nil
		case current == pluginsRoot || current == watchRoot:
			return nil
		case entry.Name() == "PlugIns" && isWatchApp(parent):
			return nil
		case filepath.Base(parent) == "PlugIns" && isWatchApp(filepath.Dir(parent)):
			if !strings.HasSuffix(name, ".appex") {
				return fmt.Errorf("a watch application's PlugIns may contain only app extension bundles")
			}
			watch := filepath.Dir(parent)
			if counts[watch]++; counts[watch] > maxAppExtensions {
				return fmt.Errorf("watch application contains more than %d app extensions", maxAppExtensions)
			}
			watchExtensions = append(watchExtensions, embeddedBundle{path: current, parent: watch, kind: embeddedExtension})
			return nil
		}
		if strings.HasSuffix(name, ".appex") || strings.HasSuffix(name, ".app") ||
			strings.HasSuffix(name, ".xpc") || name == "plugins" || name == "watch" ||
			name == "appclips" || name == "xpcservices" {
			for _, extension := range append(append([]embeddedBundle(nil), extensions...), watchExtensions...) {
				if pathWithin(extension.path, current) {
					return fmt.Errorf("bundles nested inside an app extension are not supported")
				}
			}
			return fmt.Errorf("embedded applications other than PlugIns app extensions and the Watch application require provisioning that is not supported")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	ordered := append([]embeddedBundle(nil), extensions...)
	for _, watch := range watchApps {
		for _, extension := range watchExtensions {
			if extension.parent == watch.path {
				ordered = append(ordered, extension)
			}
		}
		ordered = append(ordered, watch)
	}
	return ordered, nil
}

// isInsideWatchApp reports whether bundle is a watch application or one of its
// extensions.
func isInsideWatchApp(all []embeddedBundle, bundle embeddedBundle) bool {
	if bundle.kind == embeddedWatchApp {
		return true
	}
	for _, other := range all {
		if other.kind == embeddedWatchApp && other.path == bundle.parent {
			return true
		}
	}
	return false
}

// validateEmbeddedBundles reads every embedded bundle's identifier (in the
// order of bundles) and enforces what ties it to the bundle that contains it.
// An identifier must extend its container's, as App Store Connect requires;
// holding it to that here is also what keeps a project from steering this
// runner into registering or provisioning an arbitrary identifier in the
// team's account. A watch application must also name the application as its
// companion in WKCompanionAppBundleIdentifier. Identifiers must be unique.
func validateEmbeddedBundles(bundles []embeddedBundle, appPath, applicationBundleID string) ([]string, error) {
	ids := map[string]string{appPath: applicationBundleID}
	result := make([]string, len(bundles))
	seen := map[string]bool{applicationBundleID: true}
	// bundles is in signing order, so a watch application is read after its
	// extensions; read the watch applications first, since an extension is
	// held to its watch application's identifier.
	for pass := 0; pass < 2; pass++ {
		for index, bundle := range bundles {
			if (pass == 0) != (bundle.kind == embeddedWatchApp) {
				continue
			}
			containerID := ids[bundle.parent]
			bundleID, err := readEmbeddedBundleID(bundle.path, containerID, bundle.kind)
			if err != nil {
				return nil, err
			}
			if seen[bundleID] {
				return nil, fmt.Errorf("embedded bundle identifiers must be unique")
			}
			seen[bundleID] = true
			if bundle.kind == embeddedWatchApp {
				companion, err := readWatchCompanionID(bundle.path)
				if err != nil {
					return nil, err
				}
				if companion != applicationBundleID {
					return nil, fmt.Errorf("watch application WKCompanionAppBundleIdentifier must equal the application's bundle identifier")
				}
				ids[bundle.path] = bundleID
			}
			result[index] = bundleID
		}
	}
	return result, nil
}

// readEmbeddedBundleID reads an embedded bundle's identifier and requires it
// to extend its container's identifier.
func readEmbeddedBundleID(bundlePath, containerBundleID string, kind embeddedKind) (string, error) {
	bundleID, err := readBundleID(filepath.Join(bundlePath, "Info.plist"))
	if err != nil {
		return "", fmt.Errorf("read %s bundle identifier", kind.label())
	}
	suffix, extendsContainer := strings.CutPrefix(bundleID, containerBundleID+".")
	if !extendsContainer || suffix == "" || strings.HasPrefix(suffix, ".") ||
		strings.HasSuffix(suffix, ".") || !bundleIDPattern.MatchString(bundleID) {
		return "", fmt.Errorf("%s bundle identifier must extend the containing bundle's identifier", kind.label())
	}
	return bundleID, nil
}

// readWatchCompanionID reads the iOS application a watch application declares
// as its companion.
func readWatchCompanionID(watchPath string) (string, error) {
	data, err := os.ReadFile(filepath.Join(watchPath, "Info.plist"))
	if err != nil || len(data) > 4*1024*1024 {
		return "", fmt.Errorf("read watch application Info.plist")
	}
	var info struct {
		Companion string `plist:"WKCompanionAppBundleIdentifier"`
	}
	if _, err := plist.Unmarshal(data, &info); err != nil || info.Companion == "" {
		return "", fmt.Errorf("watch application has no WKCompanionAppBundleIdentifier")
	}
	return info.Companion, nil
}

// readBundleShortVersion returns CFBundleShortVersionString, or "" if unset.
func readBundleShortVersion(infoPath string) (string, error) {
	data, err := os.ReadFile(infoPath)
	if err != nil || len(data) > 4*1024*1024 {
		return "", fmt.Errorf("read application Info.plist")
	}
	var info struct {
		Version string `plist:"CFBundleShortVersionString"`
	}
	if _, err := plist.Unmarshal(data, &info); err != nil || strings.ContainsAny(info.Version, "\r\n\x00") {
		return "", fmt.Errorf("read application version")
	}
	return info.Version, nil
}

// setBundleShortVersion sets CFBundleShortVersionString.
func setBundleShortVersion(infoPath, version string) error {
	info, err := os.Lstat(infoPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4*1024*1024 {
		return fmt.Errorf("inspect embedded bundle Info.plist")
	}
	data, err := os.ReadFile(infoPath)
	if err != nil {
		return fmt.Errorf("read embedded bundle Info.plist")
	}
	var values map[string]any
	if _, err := plist.Unmarshal(data, &values); err != nil || values == nil {
		return fmt.Errorf("parse embedded bundle Info.plist")
	}
	values["CFBundleShortVersionString"] = version
	updated, err := plist.Marshal(values, plist.BinaryFormat)
	if err != nil || os.WriteFile(infoPath, updated, info.Mode().Perm()) != nil {
		return fmt.Errorf("update embedded bundle version")
	}
	return nil
}

func setBundleBuildNumber(infoPath, buildNumber string) error {
	if !buildPattern.MatchString(buildNumber) {
		return fmt.Errorf("invalid TestFlight build number")
	}
	info, err := os.Lstat(infoPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4*1024*1024 {
		return fmt.Errorf("inspect application Info.plist")
	}
	data, err := os.ReadFile(infoPath)
	if err != nil {
		return fmt.Errorf("read application Info.plist")
	}
	var values map[string]any
	if _, err := plist.Unmarshal(data, &values); err != nil {
		return fmt.Errorf("parse application Info.plist")
	}
	if values == nil {
		return fmt.Errorf("parse application Info.plist")
	}
	values["CFBundleVersion"] = buildNumber
	updated, err := plist.Marshal(values, plist.BinaryFormat)
	if err != nil {
		return fmt.Errorf("update application build number")
	}
	if err := os.WriteFile(infoPath, updated, info.Mode().Perm()); err != nil {
		return fmt.Errorf("update application build number")
	}
	return nil
}

// setExportComplianceIfUnset declares that the application uses no encryption
// beyond what App Store Connect exempts (standard HTTPS/TLS), unless the
// project already set ITSAppUsesNonExemptEncryption itself. Without either an
// explicit declaration or this key, Apple asks the export-compliance
// questionnaire on every single TestFlight build and blocks external testers
// until a human answers it in App Store Connect; almost every app that only
// talks to its backend over HTTPS qualifies for the exemption. A project that
// genuinely ships non-exempt cryptography must still declare that itself.
func setExportComplianceIfUnset(infoPath string) error {
	info, err := os.Lstat(infoPath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > 4*1024*1024 {
		return fmt.Errorf("inspect application Info.plist")
	}
	data, err := os.ReadFile(infoPath)
	if err != nil {
		return fmt.Errorf("read application Info.plist")
	}
	var values map[string]any
	if _, err := plist.Unmarshal(data, &values); err != nil {
		return fmt.Errorf("parse application Info.plist")
	}
	if values == nil {
		return fmt.Errorf("parse application Info.plist")
	}
	if _, declared := values["ITSAppUsesNonExemptEncryption"]; declared {
		return nil
	}
	values["ITSAppUsesNonExemptEncryption"] = false
	updated, err := plist.Marshal(values, plist.BinaryFormat)
	if err != nil {
		return fmt.Errorf("update application export compliance declaration")
	}
	if err := os.WriteFile(infoPath, updated, info.Mode().Perm()); err != nil {
		return fmt.Errorf("update application export compliance declaration")
	}
	return nil
}

func altoolArgs(operation, ipaPath string, credentials *appleCredentials) []string {
	return altoolPlatformArgs(operation, ipaPath, "ios", credentials)
}

// altoolPlatformArgs is altoolArgs for an altool platform type: ios or macos.
func altoolPlatformArgs(operation, packagePath, platformType string, credentials *appleCredentials) []string {
	args := []string{"altool", operation, "-f", packagePath, "-t", platformType, "--apiKey", credentials.apiKeyID}
	if credentials.issuerID != "" {
		args = append(args, "--apiIssuer", credentials.issuerID)
	}
	return args
}

// signApplication signs from the inside out: embedded lists every extension
// and watch application with each bundle ahead of the one that contains it, so
// each is signed with its own nested code and entitlements, and only after
// that the application, whose seal records every signature inside it.
func signApplication(run executor, application signingTarget, embedded []signingTarget, identity, keychainPath string) error {
	for _, bundle := range embedded {
		if err := signBundle(run, bundle, identity, keychainPath); err != nil {
			return err
		}
	}
	if err := signBundle(run, application, identity, keychainPath); err != nil {
		return err
	}
	return run.run(filepath.Dir(application.path), "/usr/bin/codesign", "--verify", "--deep", "--strict", application.path)
}

// signBundle signs a bundle's own frameworks and dynamic libraries and then
// the bundle. Its PlugIns and Watch directories are left alone: what they hold
// was already signed with entitlements of its own.
func signBundle(run executor, target signingTarget, identity, keychainPath string) error {
	nested, err := nestedCode(target.path, filepath.Join(target.path, "PlugIns"), filepath.Join(target.path, "Watch"))
	if err != nil {
		return err
	}
	for _, code := range nested {
		if err := run.run(filepath.Dir(code), "/usr/bin/codesign", "--force", "--sign", identity, "--keychain", keychainPath, "--timestamp=none", code); err != nil {
			return err
		}
	}
	return run.run(filepath.Dir(target.path), "/usr/bin/codesign", "--force", "--sign", identity, "--keychain", keychainPath, "--timestamp=none", "--generate-entitlement-der", "--entitlements", target.entitlementsPath, target.path)
}

// nestedCode lists the frameworks and dynamic libraries inside a bundle,
// deepest first, leaving out the skip directories: the PlugIns and Watch
// bundles that are already signed by then.
func nestedCode(bundlePath string, skip ...string) ([]string, error) {
	var nested []string
	err := filepath.WalkDir(bundlePath, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == bundlePath {
			return nil
		}
		if entry.IsDir() {
			for _, skipped := range skip {
				if skipped != "" && path == skipped {
					return filepath.SkipDir
				}
			}
		}
		if entry.IsDir() && strings.HasSuffix(entry.Name(), ".framework") {
			nested = append(nested, path)
			return filepath.SkipDir
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".dylib") {
			nested = append(nested, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("inspect nested code")
	}
	sort.Slice(nested, func(i, j int) bool {
		return strings.Count(nested[i], string(filepath.Separator)) > strings.Count(nested[j], string(filepath.Separator))
	})
	return nested, nil
}

func readBundleID(infoPath string) (string, error) {
	data, err := os.ReadFile(infoPath)
	if err != nil || len(data) > 4*1024*1024 {
		return "", fmt.Errorf("read application Info.plist")
	}
	var info struct {
		BundleID string `plist:"CFBundleIdentifier"`
	}
	if _, err := plist.Unmarshal(data, &info); err != nil || info.BundleID == "" || strings.ContainsAny(info.BundleID, "\r\n\x00") {
		return "", fmt.Errorf("read application bundle identifier")
	}
	return info.BundleID, nil
}

func profileMatchesBundle(applicationID, teamID, bundleID string) bool {
	prefix := teamID + "."
	return strings.HasPrefix(applicationID, prefix) && strings.TrimPrefix(applicationID, prefix) == bundleID
}

func materializeProvisioningProfiles(singleProfile, profileBundle, destinationDir string) ([]string, error) {
	var paths []string
	if singleProfile != "" {
		profilePath := filepath.Join(destinationDir, "profile-legacy.mobileprovision")
		if err := writeBase64Secret(singleProfile, profilePath); err != nil {
			return nil, fmt.Errorf("decode legacy provisioning profile")
		}
		paths = append(paths, profilePath)
	}
	if profileBundle == "" {
		return paths, nil
	}

	archive, err := decodeBase64Secret(profileBundle)
	if err != nil {
		return nil, fmt.Errorf("decode provisioning profile bundle")
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil || len(reader.File) == 0 || len(reader.File) > maxProfiles {
		return nil, fmt.Errorf("invalid provisioning profile bundle")
	}
	var declaredTotal, actualTotal uint64
	for index, entry := range reader.File {
		clean := path.Clean(entry.Name)
		if clean != entry.Name || path.Base(clean) != clean || strings.HasPrefix(clean, ".") ||
			!strings.HasSuffix(strings.ToLower(clean), ".mobileprovision") || !entry.Mode().IsRegular() ||
			entry.UncompressedSize64 == 0 || entry.UncompressedSize64 > maxProfileBytes ||
			declaredTotal > uint64(maxSecretBytes)-entry.UncompressedSize64 {
			return nil, fmt.Errorf("invalid provisioning profile bundle member")
		}
		declaredTotal += entry.UncompressedSize64
		source, openErr := entry.Open()
		if openErr != nil {
			return nil, fmt.Errorf("read provisioning profile bundle")
		}
		data, readErr := io.ReadAll(io.LimitReader(source, maxProfileBytes+1))
		closeErr := source.Close()
		if readErr != nil || closeErr != nil || len(data) == 0 || len(data) > maxProfileBytes ||
			actualTotal > uint64(maxSecretBytes)-uint64(len(data)) {
			return nil, fmt.Errorf("read provisioning profile bundle")
		}
		actualTotal += uint64(len(data))
		profilePath := filepath.Join(destinationDir, fmt.Sprintf("profile-%03d.mobileprovision", index))
		if err := writePrivateFile(profilePath, data); err != nil {
			return nil, fmt.Errorf("write provisioning profile bundle")
		}
		paths = append(paths, profilePath)
	}
	return paths, nil
}

func selectProvisioningProfile(candidates []provisioningProfileCandidate, teamID, bundleID, identityFingerprint string) (provisioningProfileCandidate, error) {
	var matching []provisioningProfileCandidate
	for i := range candidates {
		profile := &candidates[i].profile
		if profile.UUID == "" || profile.Name == "" || len(profile.TeamIdentifier) != 1 || profile.TeamIdentifier[0] != teamID {
			return provisioningProfileCandidate{}, fmt.Errorf("provisioning profile bundle does not match APPLE_TEAM_ID")
		}
		applicationID, ok := profile.Entitlements["application-identifier"].(string)
		if !ok || applicationID == "" {
			return provisioningProfileCandidate{}, fmt.Errorf("provisioning profile bundle has no application identifier")
		}
		if profileMatchesBundle(applicationID, teamID, bundleID) {
			matching = append(matching, candidates[i])
		}
	}
	if len(matching) == 0 {
		return provisioningProfileCandidate{}, fmt.Errorf("no provisioning profile matches the application bundle identifier")
	}
	sort.SliceStable(matching, func(i, j int) bool {
		return matching[i].profile.ExpirationDate.After(matching[j].profile.ExpirationDate)
	})
	for i := range matching {
		candidate := &matching[i]
		if validateAppStoreProfile(&candidate.profile) == nil &&
			profileAuthorizesIdentity(candidate.profile.DeveloperCertificates, identityFingerprint) {
			return *candidate, nil
		}
	}
	return provisioningProfileCandidate{}, fmt.Errorf("no current matching provisioning profile authorizes the distribution certificate")
}

func validateAppStoreProfile(profile *provisioningProfile) error {
	if profile.ExpirationDate.IsZero() || !profile.ExpirationDate.After(time.Now().Add(5*time.Minute)) {
		return fmt.Errorf("provisioning profile is expired or near expiry")
	}
	var supportsIOS bool
	for _, platform := range profile.Platform {
		if platform == "iOS" {
			supportsIOS = true
		}
	}
	if !supportsIOS || len(profile.DeveloperCertificates) != 1 || len(profile.ProvisionedDevices) != 0 || profile.ProvisionsAllDevices {
		return fmt.Errorf("provisioning profile is not an App Store iOS distribution profile")
	}
	if getTaskAllow, ok := profile.Entitlements["get-task-allow"]; ok && getTaskAllow != false {
		return fmt.Errorf("provisioning profile allows debugging")
	}
	return nil
}

func profileAuthorizesIdentity(certificates [][]byte, identity string) bool {
	for _, certificate := range certificates {
		fingerprint := sha1.Sum(certificate) // #nosec G401 -- required to compare Apple's certificate fingerprint.
		if strings.EqualFold(hex.EncodeToString(fingerprint[:]), identity) {
			return true
		}
	}
	return false
}

func writeBase64Secret(value, destination string) error {
	data, err := decodeBase64Secret(value)
	if err != nil {
		return err
	}
	return writePrivateFile(destination, data)
}

func decodeBase64Secret(value string) ([]byte, error) {
	if len(value) > maxSecretBytes*2 {
		return nil, fmt.Errorf("secret is too large")
	}
	data, err := base64.StdEncoding.DecodeString(strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, value))
	if err != nil || len(data) == 0 || len(data) > maxSecretBytes {
		return nil, fmt.Errorf("invalid base64 secret")
	}
	return data, nil
}

func writeTextOrBase64Secret(value, destination, marker string) error {
	if strings.Contains(value, "-----BEGIN "+marker+"-----") {
		if len(value) > maxSecretBytes {
			return fmt.Errorf("secret is too large")
		}
		return writePrivateFile(destination, []byte(value+"\n"))
	}
	return writeBase64Secret(value, destination)
}

func writePrivateFile(destination string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	return os.WriteFile(destination, data, 0600)
}

func copyPrivateFile(source, destination string) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	return writePrivateFile(destination, data)
}

func randomPassword() (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}
