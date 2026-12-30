package helps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	homekv "github.com/router-for-me/CLIProxyAPI/v7/internal/home"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

const (
	defaultClaudeFingerprintUserAgent      = "claude-cli/2.1.354 (external, cli)"
	defaultClaudeFingerprintPackageVersion = "0.128.0"
	defaultClaudeFingerprintRuntimeVersion = "v26.12.1"
	defaultClaudeFingerprintOS             = "MacOS"
	defaultClaudeFingerprintArch           = "arm64"
	claudeDeviceProfileTTL                 = 7 * 24 * time.Hour
	claudeDeviceProfileLockTTL             = 5 * time.Second
	claudeDeviceProfileCleanupPeriod       = time.Hour
)

var (
	claudeCLIVersionPattern     = regexp.MustCompile(`^claude-cli/(\d+)\.(\d+)\.(\d+)`)
	claudePackageVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	claudeRuntimeVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

	claudeDeviceProfileCache            = make(map[string]claudeDeviceProfileCacheEntry)
	claudeDeviceProfileCacheMu          sync.RWMutex
	claudeDeviceProfileCacheCleanupOnce sync.Once

	ClaudeDeviceProfileBeforeCandidateStore func(ClaudeDeviceProfile)
)

type claudeDeviceProfileKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error)
	KVSetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

var currentClaudeDeviceProfileKVClient = func() (claudeDeviceProfileKVClient, bool, error) {
	return homekv.CurrentKVClient()
}

type claudeCLIVersion struct {
	major int
	minor int
	patch int
}

func (v claudeCLIVersion) Compare(other claudeCLIVersion) int {
	switch {
	case v.major != other.major:
		if v.major > other.major {
			return 1
		}
		return -1
	case v.minor != other.minor:
		if v.minor > other.minor {
			return 1
		}
		return -1
	case v.patch != other.patch:
		if v.patch > other.patch {
			return 1
		}
		return -1
	default:
		return 0
	}
}

type ClaudeDeviceProfile struct {
	UserAgent      string
	PackageVersion string
	RuntimeVersion string
	OS             string
	Arch           string
	version        claudeCLIVersion
	hasVersion     bool
}

type claudeDeviceProfileCacheEntry struct {
	profile ClaudeDeviceProfile
	expire  time.Time
}

type claudeDeviceProfileKVValue struct {
	UserAgent      string `json:"user_agent"`
	PackageVersion string `json:"package_version"`
	RuntimeVersion string `json:"runtime_version"`
	OS             string `json:"os"`
	Arch           string `json:"arch"`
}

func ClaudeDeviceProfileStabilizationEnabled(cfg *config.Config) bool {
	if cfg == nil || cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile == nil {
		return false
	}
	return *cfg.ClaudeHeaderDefaults.StabilizeDeviceProfile
}

func ResetClaudeDeviceProfileCache() {
	claudeDeviceProfileCacheMu.Lock()
	claudeDeviceProfileCache = make(map[string]claudeDeviceProfileCacheEntry)
	claudeDeviceProfileCacheMu.Unlock()
}

func MapStainlessOS() string {
	return mapStainlessOS()
}

func MapStainlessArch() string {
	return mapStainlessArch()
}

// claudeMeasuredSoftwareVersions keeps known generated software components together.
// An unknown native version is preserved only when its caller supplies a full tuple.
func claudeMeasuredSoftwareVersions(userAgent string) (string, string, bool) {
	switch ClaudeVersionFromUserAgent(userAgent) {
	case "2.1.258", "2.1.280":
		return "0.112.1", "v26.3.0", true
	case "2.1.321", "2.1.351", "2.1.354":
		return "0.128.0", "v26.12.1", true
	default:
		return "", "", false
	}
}

// ClaudeVersionFromUserAgent returns a parsed Claude CLI version or an empty string.
func ClaudeVersionFromUserAgent(userAgent string) string {
	version, ok := parseClaudeCLIVersion(userAgent)
	if !ok {
		return ""
	}
	return strconv.Itoa(version.major) + "." + strconv.Itoa(version.minor) + "." + strconv.Itoa(version.patch)
}

// ClaudeBillingIdentityFromUserAgent resolves only a complete, supported client
// identity. Opaque operator gateway identifiers must not rewrite attribution.
func ClaudeBillingIdentityFromUserAgent(userAgent string) (version, entrypoint string) {
	parsed, ok := parseClaudeCodeUserAgent(userAgent)
	if !ok || !nativeClaudeEntrypoints[parsed.entrypoint] {
		return "", ""
	}
	version = strconv.Itoa(parsed.version.major) + "." + strconv.Itoa(parsed.version.minor) + "." + strconv.Itoa(parsed.version.patch)
	return version, parsed.entrypoint
}

// ClaudeNativeDeviceProfile preserves a confirmed caller's software as a unit.
// Stabilization may pin its platform, but must not relabel an otherwise native body.
// Explicit operator software settings retain authority over this passthrough path.
func ClaudeNativeDeviceProfile(headers http.Header, cfg *config.Config, stabilize bool) (ClaudeDeviceProfile, bool) {
	if cfg != nil && (strings.TrimSpace(cfg.ClaudeHeaderDefaults.UserAgent) != "" ||
		strings.TrimSpace(cfg.ClaudeHeaderDefaults.PackageVersion) != "" ||
		strings.TrimSpace(cfg.ClaudeHeaderDefaults.RuntimeVersion) != "") {
		return ClaudeDeviceProfile{}, false
	}
	userAgent := HeaderValueCaseInsensitive(headers, "User-Agent")
	if !plausibleClaudeCodeUserAgent(userAgent, cfg) {
		return ClaudeDeviceProfile{}, false
	}
	profile := defaultClaudeDeviceProfile(cfg)
	profile.UserAgent = userAgent
	packageVersion, runtimeVersion, known := claudeMeasuredSoftwareVersions(userAgent)
	if !known {
		packageVersion = HeaderValueCaseInsensitive(headers, "X-Stainless-Package-Version")
		runtimeVersion = HeaderValueCaseInsensitive(headers, "X-Stainless-Runtime-Version")
		if !claudePackageVersionPattern.MatchString(packageVersion) || !claudeRuntimeVersionPattern.MatchString(runtimeVersion) {
			return ClaudeDeviceProfile{}, false
		}
	}
	profile.PackageVersion, profile.RuntimeVersion = packageVersion, runtimeVersion
	profile.version, profile.hasVersion = parseClaudeCLIVersion(userAgent)
	if !stabilize {
		profile.OS = firstNonEmptyHeader(headers, "X-Stainless-Os", mapStainlessOS())
		profile.Arch = firstNonEmptyHeader(headers, "X-Stainless-Arch", mapStainlessArch())
	}
	return profile, true
}

// AlignClaudeCustomSoftwareHeaders fills the measured companions of an explicit
// credential UA override. Explicit SDK/runtime overrides remain operator-owned.
func AlignClaudeCustomSoftwareHeaders(r *http.Request, attrs map[string]string, cfg *config.Config, incoming http.Header) {
	if r == nil {
		return
	}
	explicit := make(map[string]bool)
	for key, value := range attrs {
		value = strings.TrimSpace(value)
		if !strings.HasPrefix(key, "header:") || value == "" {
			continue
		}
		if strings.HasPrefix(value, "$") && HeaderValueCaseInsensitive(incoming, strings.TrimSpace(value[1:])) == "" {
			continue
		}
		explicit[strings.ToLower(strings.TrimSpace(key[len("header:"):]))] = true
	}
	if !explicit["user-agent"] {
		return
	}
	packageVersion, runtimeVersion, known := claudeMeasuredSoftwareVersions(r.Header.Get("User-Agent"))
	if !known {
		return
	}
	var hd config.ClaudeHeaderDefaults
	if cfg != nil {
		hd = cfg.ClaudeHeaderDefaults
	}
	if !explicit["x-stainless-package-version"] && strings.TrimSpace(hd.PackageVersion) == "" {
		r.Header.Set("X-Stainless-Package-Version", packageVersion)
	}
	if !explicit["x-stainless-runtime-version"] && strings.TrimSpace(hd.RuntimeVersion) == "" {
		r.Header.Set("X-Stainless-Runtime-Version", runtimeVersion)
	}
}

func defaultClaudeDeviceProfile(cfg *config.Config) ClaudeDeviceProfile {
	hdrDefault := func(cfgVal, fallback string) string {
		if strings.TrimSpace(cfgVal) != "" {
			return strings.TrimSpace(cfgVal)
		}
		return fallback
	}

	var hd config.ClaudeHeaderDefaults
	if cfg != nil {
		hd = cfg.ClaudeHeaderDefaults
	}

	userAgent := hdrDefault(hd.UserAgent, defaultClaudeFingerprintUserAgent)
	packageVersion, runtimeVersion, known := claudeMeasuredSoftwareVersions(userAgent)
	if !known {
		packageVersion, runtimeVersion = defaultClaudeFingerprintPackageVersion, defaultClaudeFingerprintRuntimeVersion
	}
	profile := ClaudeDeviceProfile{
		UserAgent:      userAgent,
		PackageVersion: hdrDefault(hd.PackageVersion, packageVersion),
		RuntimeVersion: hdrDefault(hd.RuntimeVersion, runtimeVersion),
		OS:             hdrDefault(hd.OS, defaultClaudeFingerprintOS),
		Arch:           hdrDefault(hd.Arch, defaultClaudeFingerprintArch),
	}
	if version, ok := parseClaudeCLIVersion(profile.UserAgent); ok {
		profile.version = version
		profile.hasVersion = true
	}
	return profile
}

// mapStainlessOS maps runtime.GOOS to Stainless SDK OS names.
func mapStainlessOS() string {
	switch runtime.GOOS {
	case "darwin":
		return "MacOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	case "freebsd":
		return "FreeBSD"
	default:
		return "Other::" + runtime.GOOS
	}
}

// mapStainlessArch maps runtime.GOARCH to Stainless SDK architecture names.
func mapStainlessArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	default:
		return "other::" + runtime.GOARCH
	}
}

func parseClaudeCLIVersion(userAgent string) (claudeCLIVersion, bool) {
	matches := claudeCLIVersionPattern.FindStringSubmatch(strings.TrimSpace(userAgent))
	if len(matches) != 4 {
		return claudeCLIVersion{}, false
	}
	major, err := strconv.Atoi(matches[1])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	minor, err := strconv.Atoi(matches[2])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	patch, err := strconv.Atoi(matches[3])
	if err != nil {
		return claudeCLIVersion{}, false
	}
	return claudeCLIVersion{major: major, minor: minor, patch: patch}, true
}

func shouldUpgradeClaudeDeviceProfile(candidate, current ClaudeDeviceProfile) bool {
	if candidate.UserAgent == "" || !candidate.hasVersion {
		return false
	}
	if current.UserAgent == "" || !current.hasVersion {
		return true
	}
	return candidate.version.Compare(current.version) > 0
}

// plausibleClaudeCLIVersion treats the baseline as a floor for patch releases.
// Claude Code auto-updates in the background; allow newer patch versions in the
// same major/minor line to preserve native passthrough and prompt caching.
func plausibleClaudeCLIVersion(candidate, baseline claudeCLIVersion) bool {
	return candidate.major == baseline.major &&
		candidate.minor == baseline.minor &&
		candidate.patch >= baseline.patch
}

func meetsClaudeDeviceProfileBaseline(candidate, baseline ClaudeDeviceProfile) bool {
	if candidate.UserAgent == "" || !candidate.hasVersion {
		return false
	}
	if baseline.UserAgent == "" || !baseline.hasVersion {
		return false
	}
	return candidate.version.Compare(baseline.version) == 0 &&
		candidate.PackageVersion == baseline.PackageVersion &&
		candidate.RuntimeVersion == baseline.RuntimeVersion
}

func pinClaudeDeviceProfilePlatform(profile, baseline ClaudeDeviceProfile) ClaudeDeviceProfile {
	profile.OS = baseline.OS
	profile.Arch = baseline.Arch
	return profile
}

// normalizeClaudeDeviceProfile pins stabilized profiles to the configured platform
// and replaces any software tuple that does not exactly match the measured baseline.
func normalizeClaudeDeviceProfile(profile, baseline ClaudeDeviceProfile) ClaudeDeviceProfile {
	profile = pinClaudeDeviceProfilePlatform(profile, baseline)
	if !meetsClaudeDeviceProfileBaseline(profile, baseline) {
		profile.UserAgent = baseline.UserAgent
		profile.PackageVersion = baseline.PackageVersion
		profile.RuntimeVersion = baseline.RuntimeVersion
		profile.version = baseline.version
		profile.hasVersion = baseline.hasVersion
	}
	return profile
}

func extractClaudeDeviceProfile(headers http.Header, cfg *config.Config) (ClaudeDeviceProfile, bool) {
	if headers == nil {
		return ClaudeDeviceProfile{}, false
	}

	userAgent, ok := parseClaudeCodeUserAgent(headers.Get("User-Agent"))
	if !ok {
		return ClaudeDeviceProfile{}, false
	}

	baseline := defaultClaudeDeviceProfile(cfg)
	packageVersion := firstNonEmptyHeader(headers, "X-Stainless-Package-Version", baseline.PackageVersion)
	if !claudePackageVersionPattern.MatchString(packageVersion) {
		packageVersion = baseline.PackageVersion
	}
	runtimeVersion := firstNonEmptyHeader(headers, "X-Stainless-Runtime-Version", baseline.RuntimeVersion)
	if !claudeRuntimeVersionPattern.MatchString(runtimeVersion) {
		runtimeVersion = baseline.RuntimeVersion
	}
	// The prior measured CLI used the same SDK and runtime. Carry its stable
	// entrypoint and agent SDK fields through the version upgrade. Request-only
	// fields have already been removed by the User-Agent parser.
	if baseline.version == (claudeCLIVersion{major: 2, minor: 1, patch: 354}) &&
		(userAgent.version == (claudeCLIVersion{major: 2, minor: 1, patch: 321}) || userAgent.version == (claudeCLIVersion{major: 2, minor: 1, patch: 351})) &&
		packageVersion == baseline.PackageVersion && runtimeVersion == baseline.RuntimeVersion && nativeClaudeEntrypoints[userAgent.entrypoint] && (cfg == nil || cfg.ClaudeHeaderDefaults.UserAgent == "") {
		userAgent.profileUserAgent = claudeCLIVersionPattern.ReplaceAllString(userAgent.profileUserAgent, "claude-cli/2.1.354")
		userAgent.version = baseline.version
	}
	profile := ClaudeDeviceProfile{
		UserAgent:      userAgent.profileUserAgent,
		PackageVersion: packageVersion,
		RuntimeVersion: runtimeVersion,
		OS:             firstNonEmptyHeader(headers, "X-Stainless-Os", baseline.OS),
		Arch:           firstNonEmptyHeader(headers, "X-Stainless-Arch", baseline.Arch),
		version:        userAgent.version,
		hasVersion:     true,
	}
	return profile, true
}

func firstNonEmptyHeader(headers http.Header, name, fallback string) string {
	if headers == nil {
		return fallback
	}
	if value := strings.TrimSpace(headers.Get(name)); value != "" {
		return value
	}
	return fallback
}

func claudeDeviceProfileScopeKey(auth *cliproxyauth.Auth, apiKey string) string {
	switch {
	case auth != nil && strings.TrimSpace(auth.ID) != "":
		return "auth:" + strings.TrimSpace(auth.ID)
	case strings.TrimSpace(apiKey) != "":
		return "api_key:" + strings.TrimSpace(apiKey)
	default:
		return "global"
	}
}

// claudeDeviceProfileSubclientScope keeps first-party clients with distinct
// wire identities from replacing one another in a credential's stabilized
// profile. The CLI retains the legacy base scope for cache compatibility.
func claudeDeviceProfileSubclientScope(profile ClaudeDeviceProfile) string {
	entrypoint, _ := parseClaudeCodeUserAgentDetails(profile.UserAgent)
	if entrypoint == "" || entrypoint == "cli" {
		return ""
	}
	if nativeClaudeEntrypoints[entrypoint] {
		return entrypoint
	}
	return "other"
}

func claudeDeviceProfileScopedKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile) string {
	key := claudeDeviceProfileScopeKey(auth, apiKey)
	if subclient := claudeDeviceProfileSubclientScope(profile); subclient != "" {
		key += "|subclient:" + subclient
	}
	return key
}

func claudeDeviceProfileCacheKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile) string {
	sum := sha256.Sum256([]byte(claudeDeviceProfileScopedKey(auth, apiKey, profile)))
	return hex.EncodeToString(sum[:])
}

func claudeDeviceProfileKVKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile) string {
	return "cpa:claude:device-profile:" + homekv.HashKeyPart(claudeDeviceProfileScopedKey(auth, apiKey, profile))
}

func claudeDeviceProfileLockKVKey(auth *cliproxyauth.Auth, apiKey string, profile ClaudeDeviceProfile) string {
	return "cpa:claude:device-profile-lock:" + homekv.HashKeyPart(claudeDeviceProfileScopedKey(auth, apiKey, profile))
}

func startClaudeDeviceProfileCacheCleanup() {
	go func() {
		ticker := time.NewTicker(claudeDeviceProfileCleanupPeriod)
		defer ticker.Stop()
		for range ticker.C {
			purgeExpiredClaudeDeviceProfiles()
		}
	}()
}

func purgeExpiredClaudeDeviceProfiles() {
	now := time.Now()
	claudeDeviceProfileCacheMu.Lock()
	for key, entry := range claudeDeviceProfileCache {
		if !entry.expire.After(now) {
			delete(claudeDeviceProfileCache, key)
		}
	}
	claudeDeviceProfileCacheMu.Unlock()
}

func ResolveClaudeDeviceProfile(auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) ClaudeDeviceProfile {
	profile, errProfile := ResolveClaudeDeviceProfileRequired(context.Background(), auth, apiKey, headers, cfg)
	if errProfile != nil {
		return defaultClaudeDeviceProfile(cfg)
	}
	return profile
}

// ResolveClaudeDeviceProfileRequired resolves a stable Claude Code device profile for request-time paths.
func ResolveClaudeDeviceProfileRequired(ctx context.Context, auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) (ClaudeDeviceProfile, error) {
	client, homeMode, errClient := currentClaudeDeviceProfileKVClient()
	if homeMode {
		if errClient != nil {
			return ClaudeDeviceProfile{}, errClient
		}
		return resolveClaudeDeviceProfileHome(ctx, client, auth, apiKey, headers, cfg)
	}
	return resolveClaudeDeviceProfileLocal(auth, apiKey, headers, cfg), nil
}

func resolveClaudeDeviceProfileLocal(auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) ClaudeDeviceProfile {
	claudeDeviceProfileCacheCleanupOnce.Do(startClaudeDeviceProfileCacheCleanup)

	now := time.Now()
	baseline := defaultClaudeDeviceProfile(cfg)
	candidate, hasCandidate := extractClaudeDeviceProfile(headers, cfg)
	if hasCandidate {
		candidate = pinClaudeDeviceProfilePlatform(candidate, baseline)
	}
	if hasCandidate && !meetsClaudeDeviceProfileBaseline(candidate, baseline) {
		hasCandidate = false
	}
	cacheProfile := ClaudeDeviceProfile{}
	if hasCandidate {
		cacheProfile = candidate
	}
	cacheKey := claudeDeviceProfileCacheKey(auth, apiKey, cacheProfile)

	claudeDeviceProfileCacheMu.RLock()
	entry, hasCached := claudeDeviceProfileCache[cacheKey]
	cachedValid := hasCached && entry.expire.After(now) && entry.profile.UserAgent != ""
	claudeDeviceProfileCacheMu.RUnlock()

	if hasCandidate {
		if ClaudeDeviceProfileBeforeCandidateStore != nil {
			ClaudeDeviceProfileBeforeCandidateStore(candidate)
		}

		claudeDeviceProfileCacheMu.Lock()
		entry, hasCached = claudeDeviceProfileCache[cacheKey]
		cachedValid = hasCached && entry.expire.After(now) && entry.profile.UserAgent != ""
		if cachedValid {
			entry.profile = normalizeClaudeDeviceProfile(entry.profile, baseline)
		}
		if cachedValid && !shouldUpgradeClaudeDeviceProfile(candidate, entry.profile) {
			entry.expire = now.Add(claudeDeviceProfileTTL)
			claudeDeviceProfileCache[cacheKey] = entry
			claudeDeviceProfileCacheMu.Unlock()
			return entry.profile
		}

		claudeDeviceProfileCache[cacheKey] = claudeDeviceProfileCacheEntry{
			profile: candidate,
			expire:  now.Add(claudeDeviceProfileTTL),
		}
		claudeDeviceProfileCacheMu.Unlock()
		return candidate
	}

	if cachedValid {
		claudeDeviceProfileCacheMu.Lock()
		entry = claudeDeviceProfileCache[cacheKey]
		if entry.expire.After(now) && entry.profile.UserAgent != "" {
			entry.profile = normalizeClaudeDeviceProfile(entry.profile, baseline)
			entry.expire = now.Add(claudeDeviceProfileTTL)
			claudeDeviceProfileCache[cacheKey] = entry
			claudeDeviceProfileCacheMu.Unlock()
			return entry.profile
		}
		claudeDeviceProfileCacheMu.Unlock()
	}

	return baseline
}

func resolveClaudeDeviceProfileHome(ctx context.Context, client claudeDeviceProfileKVClient, auth *cliproxyauth.Auth, apiKey string, headers http.Header, cfg *config.Config) (ClaudeDeviceProfile, error) {
	baseline := defaultClaudeDeviceProfile(cfg)
	candidate, hasCandidate := extractClaudeDeviceProfile(headers, cfg)
	if hasCandidate {
		candidate = pinClaudeDeviceProfilePlatform(candidate, baseline)
	}
	if hasCandidate && !meetsClaudeDeviceProfileBaseline(candidate, baseline) {
		hasCandidate = false
	}

	cacheProfile := ClaudeDeviceProfile{}
	if hasCandidate {
		cacheProfile = candidate
	}
	valueKey := claudeDeviceProfileKVKey(auth, apiKey, cacheProfile)
	if !hasCandidate {
		return readClaudeDeviceProfileFromHome(ctx, client, valueKey, baseline)
	}

	lockKey := claudeDeviceProfileLockKVKey(auth, apiKey, cacheProfile)
	gotLock, errLock := client.KVSetNX(ctx, lockKey, []byte("1"), claudeDeviceProfileLockTTL)
	if errLock != nil {
		return ClaudeDeviceProfile{}, errLock
	}
	if ClaudeDeviceProfileBeforeCandidateStore != nil {
		ClaudeDeviceProfileBeforeCandidateStore(candidate)
	}

	cached, found, errRead := readClaudeDeviceProfileValueFromHome(ctx, client, valueKey, baseline)
	if errRead != nil {
		return ClaudeDeviceProfile{}, errRead
	}
	if found && !shouldUpgradeClaudeDeviceProfile(candidate, cached) {
		if _, errExpire := client.KVExpire(ctx, valueKey, claudeDeviceProfileTTL); errExpire != nil {
			return ClaudeDeviceProfile{}, errExpire
		}
		return cached, nil
	}
	if !gotLock {
		if found {
			return cached, nil
		}
		return ClaudeDeviceProfile{}, fmt.Errorf("home kv device profile lock not acquired and profile missing")
	}

	if errWrite := writeClaudeDeviceProfileToHome(ctx, client, valueKey, candidate); errWrite != nil {
		return ClaudeDeviceProfile{}, errWrite
	}
	return candidate, nil
}

func readClaudeDeviceProfileFromHome(ctx context.Context, client claudeDeviceProfileKVClient, key string, baseline ClaudeDeviceProfile) (ClaudeDeviceProfile, error) {
	profile, found, errRead := readClaudeDeviceProfileValueFromHome(ctx, client, key, baseline)
	if errRead != nil {
		return ClaudeDeviceProfile{}, errRead
	}
	if !found {
		return baseline, nil
	}
	if _, errExpire := client.KVExpire(ctx, key, claudeDeviceProfileTTL); errExpire != nil {
		return ClaudeDeviceProfile{}, errExpire
	}
	return profile, nil
}

func readClaudeDeviceProfileValueFromHome(ctx context.Context, client claudeDeviceProfileKVClient, key string, baseline ClaudeDeviceProfile) (ClaudeDeviceProfile, bool, error) {
	raw, found, errGet := client.KVGet(ctx, key)
	if errGet != nil || !found {
		return ClaudeDeviceProfile{}, false, errGet
	}
	var value claudeDeviceProfileKVValue
	if errUnmarshal := json.Unmarshal(raw, &value); errUnmarshal != nil {
		return ClaudeDeviceProfile{}, false, errUnmarshal
	}
	profile := value.ToProfile()
	if strings.TrimSpace(profile.UserAgent) == "" {
		return ClaudeDeviceProfile{}, false, nil
	}
	return normalizeClaudeDeviceProfile(profile, baseline), true, nil
}

func writeClaudeDeviceProfileToHome(ctx context.Context, client claudeDeviceProfileKVClient, key string, profile ClaudeDeviceProfile) error {
	raw, errMarshal := json.Marshal(claudeDeviceProfileKVValueFromProfile(profile))
	if errMarshal != nil {
		return errMarshal
	}
	written, errSet := client.KVSet(ctx, key, raw, homekv.KVSetOptions{EX: claudeDeviceProfileTTL})
	if errSet != nil {
		return errSet
	}
	if !written {
		return fmt.Errorf("home kv device profile write skipped")
	}
	return nil
}

func claudeDeviceProfileKVValueFromProfile(profile ClaudeDeviceProfile) claudeDeviceProfileKVValue {
	return claudeDeviceProfileKVValue{
		UserAgent:      profile.UserAgent,
		PackageVersion: profile.PackageVersion,
		RuntimeVersion: profile.RuntimeVersion,
		OS:             profile.OS,
		Arch:           profile.Arch,
	}
}

func (value claudeDeviceProfileKVValue) ToProfile() ClaudeDeviceProfile {
	profile := ClaudeDeviceProfile{
		UserAgent:      strings.TrimSpace(value.UserAgent),
		PackageVersion: strings.TrimSpace(value.PackageVersion),
		RuntimeVersion: strings.TrimSpace(value.RuntimeVersion),
		OS:             strings.TrimSpace(value.OS),
		Arch:           strings.TrimSpace(value.Arch),
	}
	if version, ok := parseClaudeCLIVersion(profile.UserAgent); ok {
		profile.version = version
		profile.hasVersion = true
	}
	return profile
}

// ApplyClaudeDeviceProfileHeaders applies a stable software identity. An optional
// UA from a confirmed native caller supplies only this request's extension fields.
func ApplyClaudeDeviceProfileHeaders(r *http.Request, profile ClaudeDeviceProfile, requestUserAgent ...string) {
	if r == nil {
		return
	}
	userAgent := profile.UserAgent
	if len(requestUserAgent) > 0 {
		stable, validStable := parseClaudeCodeUserAgent(profile.UserAgent)
		current, validCurrent := parseClaudeCodeUserAgent(requestUserAgent[0])
		if validStable && validCurrent {
			userAgent = stable.profileUserAgent
			if len(current.requestFields) > 0 {
				userAgent = strings.TrimSuffix(userAgent, ")") + "," + strings.Join(current.requestFields, ",") + ")"
			}
		}
	}
	for _, headerName := range []string{
		"User-Agent",
		"X-Stainless-Package-Version",
		"X-Stainless-Runtime-Version",
		"X-Stainless-Os",
		"X-Stainless-Arch",
	} {
		r.Header.Del(headerName)
	}
	r.Header.Set("User-Agent", userAgent)
	r.Header.Set("X-Stainless-Package-Version", profile.PackageVersion)
	r.Header.Set("X-Stainless-Runtime-Version", profile.RuntimeVersion)
	r.Header.Set("X-Stainless-Os", profile.OS)
	r.Header.Set("X-Stainless-Arch", profile.Arch)
}

// DefaultClaudeVersion returns the version string (e.g. "2.1.354") from the
// current baseline device profile. It extracts the version from the User-Agent.
func DefaultClaudeVersion(cfg *config.Config) string {
	profile := defaultClaudeDeviceProfile(cfg)
	if version, ok := parseClaudeCLIVersion(profile.UserAgent); ok {
		return strconv.Itoa(version.major) + "." + strconv.Itoa(version.minor) + "." + strconv.Itoa(version.patch)
	}
	return "2.1.354"
}

// ApplyClaudeCodeDeviceProfileHeaders matches the fixed inference TLS profile.
// Request-scoped UA fields and the native entrypoint remain attached to this call.
func ApplyClaudeCodeDeviceProfileHeaders(r *http.Request) {
	if r == nil {
		return
	}
	requestUserAgent := r.Header.Get("User-Agent")
	profile := defaultClaudeDeviceProfile(nil)
	if parsed, ok := parseClaudeCodeUserAgent(requestUserAgent); ok && nativeClaudeEntrypoints[parsed.entrypoint] {
		profile.UserAgent = claudeCLIVersionPattern.ReplaceAllString(requestUserAgent, "claude-cli/"+DefaultClaudeVersion(nil))
	}
	ApplyClaudeDeviceProfileHeaders(r, profile)
	r.Header.Set("X-Stainless-Runtime", "node")
	r.Header.Set("X-Stainless-Lang", "js")
}

func ApplyClaudeDefaultDeviceProfileHeaders(r *http.Request, cfg *config.Config) {
	ApplyClaudeDeviceProfileHeaders(r, defaultClaudeDeviceProfile(cfg))
}

func ApplyClaudeLegacyDeviceHeaders(r *http.Request, ginHeaders http.Header, cfg *config.Config, confirmedClaudeCode bool) {
	if r == nil {
		return
	}
	profile := defaultClaudeDeviceProfile(cfg)

	if confirmedClaudeCode {
		if native, ok := ClaudeNativeDeviceProfile(ginHeaders, cfg, false); ok {
			ApplyClaudeDeviceProfileHeaders(r, native)
			return
		}
		// Keep the configured software tuple complete while retaining the legacy
		// unstabilized platform policy for a recognized native caller.
		if clientUA := strings.TrimSpace(ginHeaders.Get("User-Agent")); plausibleClaudeCodeUserAgent(clientUA, cfg) {
			profile.OS = firstNonEmptyHeader(ginHeaders, "X-Stainless-Os", mapStainlessOS())
			profile.Arch = firstNonEmptyHeader(ginHeaders, "X-Stainless-Arch", mapStainlessArch())
			if ClaudeVersionFromUserAgent(clientUA) == ClaudeVersionFromUserAgent(profile.UserAgent) {
				profile.UserAgent = clientUA
			}
		}
	}

	// Unconfirmed clients must not leak a copied or third-party software profile
	// into the upstream Claude Code SDK fingerprint.
	r.Header.Set("X-Stainless-Runtime-Version", profile.RuntimeVersion)
	r.Header.Set("X-Stainless-Package-Version", profile.PackageVersion)
	r.Header.Set("X-Stainless-Os", profile.OS)
	r.Header.Set("X-Stainless-Arch", profile.Arch)
	r.Header.Set("User-Agent", profile.UserAgent)
}
