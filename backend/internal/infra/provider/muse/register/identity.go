package register

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

const (
	cookieSession = "hatch_sess"
	cookieVML     = "hatch_vml"
	cookieGateway = "hatch_gw"
)

var sessionCookieNames = [...]string{cookieSession, cookieGateway, cookieVML}

type browserIdentity struct {
	Key                                                 string
	token                                               string
	platform, uaPlatform, platformVersion, architecture string
	version                                             string
	variant                                             bool
}

var browserIdentities = []browserIdentity{
	{Key: "windows-10", token: "Windows NT 10.0; Win64; x64", platform: "Win32", uaPlatform: "Windows", platformVersion: "10.0.0", architecture: "x86"},
	{Key: "windows-11", token: "Windows NT 10.0; Win64; x64", platform: "Win32", uaPlatform: "Windows", platformVersion: "19.0.0", architecture: "x86"},
	{Key: "macos-intel", token: "Macintosh; Intel Mac OS X 10_15_7", platform: "MacIntel", uaPlatform: "macOS", platformVersion: "15.7.1", architecture: "x86"},
	{Key: "macos-arm", token: "Macintosh; Intel Mac OS X 10_15_7", platform: "MacIntel", uaPlatform: "macOS", platformVersion: "26.0.1", architecture: "arm"},
	{Key: "linux", token: "X11; Linux x86_64", platform: "Linux x86_64", uaPlatform: "Linux", platformVersion: "6.8.0", architecture: "x86"},
}

const defaultChromeVersion = "155.0.8059.40"

// Keep a wider set of real Chrome versions and platform builds so each new
// account can carry a distinct HTTP/TLS identity while legacy keys still work.
var chromeIdentityVersions = []string{
	"146.0.0.0", "144.0.0.0", "133.0.0.0", "131.0.0.0",
}

var identityPlatformVersions = map[string][]string{
	"windows-10":  {"10.0.0", "10.0.1", "10.0.2"},
	"windows-11":  {"13.0.0", "14.0.0", "15.0.0", "19.0.0"},
	"macos-intel": {"14.7.1", "15.7.1", "15.6.2"},
	"macos-arm":   {"14.6.1", "15.7.1", "26.0.1"},
	"linux":       {"6.5.0", "6.8.0", "6.11.0"},
}

func legacyIdentityByKey(key string) (browserIdentity, bool) {
	for _, value := range browserIdentities {
		if value.Key == key {
			return value, true
		}
	}
	return browserIdentity{}, false
}

func identityByKey(key string) (browserIdentity, bool) {
	if value, ok := legacyIdentityByKey(key); ok {
		return value, true
	}
	parts := strings.Split(key, "|")
	if len(parts) != 5 || parts[1] == "" || parts[2] == "" || parts[3] == "" || parts[4] == "" {
		return browserIdentity{}, false
	}
	base, ok := legacyIdentityByKey(parts[0])
	if !ok {
		return browserIdentity{}, false
	}
	base.Key = key
	base.version = parts[1]
	base.platformVersion = parts[2]
	base.architecture = parts[3]
	base.variant = true
	return base, true
}

func isLegacyIdentityKey(key string) bool {
	_, ok := legacyIdentityByKey(key)
	return ok
}

func derivedBrowserIdentity(seed string) browserIdentity {
	sum := sha256.Sum256([]byte(seed))
	base := browserIdentities[int(sum[0])%len(browserIdentities)]
	version := chromeIdentityVersions[int(sum[1])%len(chromeIdentityVersions)]
	platformVersions := identityPlatformVersions[base.Key]
	platformVersion := base.platformVersion
	if len(platformVersions) > 0 {
		platformVersion = platformVersions[int(sum[2])%len(platformVersions)]
	}
	id := base
	id.Key = fmt.Sprintf("%s|%s|%s|%s|%s", base.Key, version, platformVersion, base.architecture, hex.EncodeToString(sum[3:11]))
	id.version, id.platformVersion, id.variant = version, platformVersion, true
	return id
}

func newBrowserIdentity() browserIdentity {
	var seed [16]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return derivedBrowserIdentity(fmt.Sprintf("random-fallback-%d", len(seed)))
	}
	return derivedBrowserIdentity("random:" + hex.EncodeToString(seed[:]))
}

func migrateLegacyBrowserIdentity(accountID uint64, key string) string {
	if accountID != 0 && isLegacyIdentityKey(key) {
		return derivedBrowserIdentity(fmt.Sprintf("muse-account:%d:%s", accountID, key)).Key
	}
	return key
}

// AccountBrowserIdentity returns a stable per-account identity for existing
// accounts, including old records with a shared legacy key or no key at all.
func AccountBrowserIdentity(accountID uint64, key string) string {
	if accountID == 0 {
		return key
	}
	if key == "" {
		return derivedBrowserIdentity(fmt.Sprintf("muse-account:%d", accountID)).Key
	}
	return migrateLegacyBrowserIdentity(accountID, key)
}

func (b browserIdentity) versionFor(fallback string) string {
	if b.version != "" && (fallback == "" || fallback == defaultChromeVersion) {
		return b.version
	}
	return fallback
}

func (b browserIdentity) userAgent(version string) string {
	major, _, _ := strings.Cut(version, ".")
	return "Mozilla/5.0 (" + b.token + ") AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + major + ".0.0.0 Safari/537.36"
}

func (b browserIdentity) clientHints(version string) map[string]string {
	major, _, _ := strings.Cut(version, ".")
	brands := make([]string, 0, 3)
	for _, brand := range chromeBrands(major, major) {
		brands = append(brands, strconv.Quote(brand["brand"])+";v="+strconv.Quote(brand["version"]))
	}
	hints := map[string]string{"Sec-Ch-Ua": strings.Join(brands, ", "), "Sec-Ch-Ua-Mobile": "?0", "Sec-Ch-Ua-Platform": strconv.Quote(b.uaPlatform)}
	if b.variant {
		hints["Sec-Ch-Ua-Platform-Version"] = strconv.Quote(b.platformVersion)
		hints["Sec-Ch-Ua-Arch"] = strconv.Quote(b.architecture)
		hints["Sec-Ch-Ua-Bitness"] = `"64"`
		hints["Sec-Ch-Ua-Wow64"] = "?0"
	}
	return hints
}

func chromeBrands(major, version string) []map[string]string {
	seed, err := strconv.Atoi(major)
	if err != nil || seed < 0 {
		seed = 0
	}
	chars := []string{" ", "(", ":", "-", ".", "/", ")", ";", "=", "?", "_"}
	greaseVersion := []string{"8", "99", "24"}[seed%3]
	if version != major {
		greaseVersion += ".0.0.0"
	}
	grease := map[string]string{"brand": fmt.Sprintf("Not%sA%sBrand", chars[seed%len(chars)], chars[(seed+1)%len(chars)]), "version": greaseVersion}
	chromium := map[string]string{"brand": "Chromium", "version": version}
	chrome := map[string]string{"brand": "Google Chrome", "version": version}
	orders := [6][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	order := orders[seed%6]
	list := make([]map[string]string, 3)
	list[order[0]], list[order[1]], list[order[2]] = grease, chromium, chrome
	return list
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit]) + "…"
}
