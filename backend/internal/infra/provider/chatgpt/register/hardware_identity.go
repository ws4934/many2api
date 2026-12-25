package register

import (
	"hash/fnv"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/browserprofile"
	"github.com/google/uuid"
)

// hardwareIdentity is the machine-level identity a browser exposes through
// navigator and screen. Every surface that describes the same machine is
// rendered from one instance of it, so the PoW probe array, the sentinel
// fingerprint programs and client_contextual_info can never disagree about the
// screen size, core count, GPU, UA, locale or timezone.
//
// It is derived from a per-registration random seed. A single registration
// reuses the same identity across every request; different registrations get
// different machine/browser/locale profiles.
type hardwareIdentity struct {
	Resolution     [2]int
	Core           int
	DeviceMemory   int
	PixelRatio     float64
	Platform       string
	Vendor         string
	WebGLVendor    string
	WebGLRenderer  string
	MaxTextureSize int
	StorageQuota   int64
	StorageUsage   int64
	// SessionObserverOwner fills window.__oai_so_owner. It is random per
	// registration (derived from the random seed) but stable within a session.
	SessionObserverOwner string
	// Browser/header identity. All header builders and Sentinel/PoW render from
	// these fields so UA, client hints, navigator and fingerprint never diverge.
	UserAgent              string
	SecCHUA                string
	SecCHUAFullVersionList string
	SecCHUAPlatform        string
	SecCHUAPlatformVersion string
	SecCHUAArch            string
	AcceptLanguage         string
	LocaleTag              string
	LocaleList             string
	TimezoneIANA           string
	TimezoneName           string
	OSFamily               string
	// Seed is the value the identity was derived from.
	Seed string
}

type hardwareProfile struct {
	Resolution [2]int
	Core       int
}

type hardwareGPU struct {
	vendor   string
	renderer string
	maxTex   int
}

type osProfile struct {
	Family                 string
	UserAgent              string
	SecCHUA                string
	SecCHUAFullVersionList string
	SecCHUAPlatform        string
	SecCHUAPlatformVersion string
	SecCHUAArch            string
	Platform               string
	Vendor                 string
	AvailInset             int
	Profiles               []hardwareProfile
	MemoryPool             []int
	PixelRatioPool         []float64
	GPUPool                []hardwareGPU
}

type localeProfile struct {
	Language       string
	Languages      string
	AcceptLanguage string
	TimezoneIANA   string
	TimezoneName   string
}

const (
	chrome146SecCHUA                = `"Chromium";v="146", "Not-A.Brand";v="24", "Google Chrome";v="146"`
	chrome146SecCHUAFullVersionList = `"Chromium";v="146.0.0.0", "Not-A.Brand";v="24.0.0.0", "Google Chrome";v="146.0.0.0"`
)

var osProfiles = []osProfile{
	{
		Family:                 "macos",
		UserAgent:              "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36",
		SecCHUA:                chrome146SecCHUA,
		SecCHUAFullVersionList: chrome146SecCHUAFullVersionList,
		SecCHUAPlatform:        "macOS",
		SecCHUAPlatformVersion: "15.7.0",
		SecCHUAArch:            "arm",
		Platform:               "MacIntel",
		Vendor:                 "Google Inc.",
		AvailInset:             25,
		Profiles: []hardwareProfile{
			{[2]int{1680, 1050}, 6},
			{[2]int{1440, 900}, 8},
			{[2]int{1512, 982}, 8},
			{[2]int{1680, 1050}, 8},
			{[2]int{1728, 1117}, 10},
			{[2]int{1800, 1169}, 10},
			{[2]int{2056, 1329}, 12},
		},
		MemoryPool:     []int{8},
		PixelRatioPool: []float64{2},
		GPUPool: []hardwareGPU{
			{"Google Inc. (Apple)", "ANGLE (Apple, ANGLE Metal Renderer: Apple M2, Unspecified Version)", 16384},
			{"Google Inc. (Apple)", "ANGLE (Apple, ANGLE Metal Renderer: Apple M2 Pro, Unspecified Version)", 16384},
			{"Google Inc. (Apple)", "ANGLE (Apple, ANGLE Metal Renderer: Apple M2 Max, Unspecified Version)", 16384},
		},
	},
	{
		Family:                 "windows",
		UserAgent:              "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36",
		SecCHUA:                chrome146SecCHUA,
		SecCHUAFullVersionList: chrome146SecCHUAFullVersionList,
		SecCHUAPlatform:        "Windows",
		SecCHUAPlatformVersion: "10.0.0",
		SecCHUAArch:            "x86_64",
		Platform:               "Win32",
		Vendor:                 "Google Inc.",
		AvailInset:             40,
		Profiles: []hardwareProfile{
			{[2]int{1920, 1080}, 8},
			{[2]int{2560, 1440}, 16},
			{[2]int{3840, 2160}, 24},
			{[2]int{1440, 900}, 8},
			{[2]int{1600, 900}, 8},
			{[2]int{1366, 768}, 4},
		},
		MemoryPool:     []int{4, 8},
		PixelRatioPool: []float64{1, 1.25, 1.5, 2},
		GPUPool: []hardwareGPU{
			{"Google Inc. (NVIDIA)", "ANGLE (NVIDIA, NVIDIA GeForce RTX 3060 Direct3D11 vs_5_0 ps_5_0, D3D11)", 16384},
			{"Google Inc. (NVIDIA)", "ANGLE (NVIDIA, NVIDIA GeForce GTX 1660 SUPER Direct3D11 vs_5_0 ps_5_0, D3D11)", 16384},
			{"Google Inc. (NVIDIA)", "ANGLE (NVIDIA, NVIDIA GeForce RTX 4070 Direct3D11 vs_5_0 ps_5_0, D3D11)", 16384},
			{"Google Inc. (Intel)", "ANGLE (Intel, Intel(R) UHD Graphics 630 Direct3D11 vs_5_0 ps_5_0, D3D11)", 16384},
			{"Google Inc. (AMD)", "ANGLE (AMD, AMD Radeon RX 580 Direct3D11 vs_5_0 ps_5_0, D3D11)", 16384},
		},
	},
	{
		Family:                 "linux",
		UserAgent:              "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36",
		SecCHUA:                chrome146SecCHUA,
		SecCHUAFullVersionList: chrome146SecCHUAFullVersionList,
		SecCHUAPlatform:        "Linux",
		SecCHUAPlatformVersion: "",
		SecCHUAArch:            "x86_64",
		Platform:               "Linux x86_64",
		Vendor:                 "Google Inc.",
		AvailInset:             27,
		Profiles: []hardwareProfile{
			{[2]int{1920, 1080}, 8},
			{[2]int{2560, 1440}, 16},
			{[2]int{1366, 768}, 4},
			{[2]int{1600, 900}, 8},
		},
		MemoryPool:     []int{4, 8},
		PixelRatioPool: []float64{1, 1.25, 1.5, 2},
		GPUPool: []hardwareGPU{
			{"Google Inc. (Intel)", "ANGLE (Intel, Mesa Intel(R) UHD Graphics 620 (KBL GT2), OpenGL 4.6)", 16384},
			{"Google Inc. (NVIDIA)", "ANGLE (NVIDIA, NVIDIA GeForce GTX 1060 6GB/PCIe/SSE2, OpenGL 4.5.0)", 16384},
			{"Google Inc. (AMD)", "ANGLE (AMD, AMD Radeon RX 580 (POLARIS10), OpenGL 4.6)", 16384},
		},
	},
}

var localeProfiles = []localeProfile{
	{"en-US", "en-US", "en-US,en;q=0.9", "America/Los_Angeles", "Pacific Standard Time"},
	{"ja-JP", "ja-JP", "ja-JP,ja;q=0.9,en-US;q=0.8,en;q=0.7", "Asia/Tokyo", "Japan Standard Time"},
	{"en-SG", "en-SG", "en-SG,en-US;q=0.9,en;q=0.8", "Asia/Singapore", "Singapore Standard Time"},
	{"en-GB", "en-GB", "en-GB,en-US;q=0.9,en;q=0.8", "Europe/London", "Greenwich Mean Time"},
	{"de-DE", "de-DE", "de-DE,de;q=0.9,en-US;q=0.8,en;q=0.7", "Europe/Berlin", "Central European Standard Time"},
	{"zh-CN", "zh-CN", "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7", "Asia/Shanghai", "China Standard Time"},
	{"en-AU", "en-AU", "en-AU,en-US;q=0.9,en;q=0.8", "Australia/Sydney", "Australian Eastern Standard Time"},
	{"en-CA", "en-CA", "en-CA,en-US;q=0.9,en;q=0.8", "America/Toronto", "Eastern Standard Time"},
	{"fr-FR", "fr-FR", "fr-FR,fr;q=0.9,en-US;q=0.8,en;q=0.7", "Europe/Paris", "Central European Standard Time"},
	{"nl-NL", "nl-NL", "nl-NL,nl;q=0.9,en-US;q=0.8,en;q=0.7", "Europe/Amsterdam", "Central European Standard Time"},
	{"es-ES", "es-ES", "es-ES,es;q=0.9,en-US;q=0.8,en;q=0.7", "Europe/Madrid", "Central European Standard Time"},
	{"it-IT", "it-IT", "it-IT,it;q=0.9,en-US;q=0.8,en;q=0.7", "Europe/Rome", "Central European Standard Time"},
}

// storageQuotaPool holds the StorageManager.estimate() quota a desktop Chrome
// profile reports.
var storageQuotaPool = []int64{
	24451860666,
	10737418240,
	21849382912,
	32212254720,
	16106127360,
	26843545600,
}

// hardwareIdentityForSeed maps a stable seed onto one coherent machine/browser
// identity. An empty seed yields a fixed identity for tests/defaults.
func hardwareIdentityForSeed(seed string) hardwareIdentity {
	return hardwareIdentityForSeedCountry(seed, "")
}

// hardwareIdentityForSeedCountry picks a locale/timezone consistent with the
// proxy exit country so a US exit never presents zh-CN/Asia-Shanghai, etc.
func hardwareIdentityForSeedCountry(seed, country string) hardwareIdentity {
	seed = strings.TrimSpace(seed)
	osP := osProfiles[seedIndex(seed, "os", len(osProfiles))]
	loc := localeProfileForCountry(seed, country)
	profile := osP.Profiles[seedIndex(seed, "profile:"+osP.Family, len(osP.Profiles))]
	core := profile.Core
	gpu := osP.GPUPool[0]
	if osP.Family == "macos" {
		if core >= 12 {
			gpu = osP.GPUPool[2]
		} else if core >= 10 {
			gpu = osP.GPUPool[1]
		}
	} else {
		gpu = osP.GPUPool[seedIndex(seed, "gpu:"+osP.Family, len(osP.GPUPool))]
	}
	quota := storageQuotaPool[seedIndex(seed, "storage-quota", len(storageQuotaPool))]
	owner := uuid.NewSHA1(uuid.NameSpaceOID, []byte(seed+":oai-so-owner")).String()
	return hardwareIdentity{
		Resolution:             profile.Resolution,
		Core:                   core,
		DeviceMemory:           osP.MemoryPool[seedIndex(seed, "memory:"+osP.Family, len(osP.MemoryPool))],
		PixelRatio:             osP.PixelRatioPool[seedIndex(seed, "pixel-ratio:"+osP.Family, len(osP.PixelRatioPool))],
		Platform:               osP.Platform,
		Vendor:                 osP.Vendor,
		WebGLVendor:            gpu.vendor,
		WebGLRenderer:          gpu.renderer,
		MaxTextureSize:         gpu.maxTex,
		StorageQuota:           quota,
		StorageUsage:           seedIndex64(seed, "storage-usage", 2_000_000),
		SessionObserverOwner:   owner,
		UserAgent:              osP.UserAgent,
		SecCHUA:                osP.SecCHUA,
		SecCHUAFullVersionList: osP.SecCHUAFullVersionList,
		SecCHUAPlatform:        osP.SecCHUAPlatform,
		SecCHUAPlatformVersion: osP.SecCHUAPlatformVersion,
		SecCHUAArch:            osP.SecCHUAArch,
		AcceptLanguage:         loc.AcceptLanguage,
		LocaleTag:              loc.Language,
		LocaleList:             loc.Languages,
		TimezoneIANA:           loc.TimezoneIANA,
		TimezoneName:           loc.TimezoneName,
		OSFamily:               osP.Family,
		Seed:                   seed,
	}
}

func localeProfileForCountry(seed, country string) localeProfile {
	switch strings.ToUpper(strings.TrimSpace(country)) {
	case "US", "PR", "GU", "VI":
		return localeProfiles[0]
	case "JP":
		return localeProfiles[1]
	case "SG", "MY":
		return localeProfiles[2]
	case "GB", "IE":
		return localeProfiles[3]
	case "DE", "AT", "CH":
		return localeProfiles[4]
	case "CN", "HK", "TW", "MO":
		return localeProfiles[5]
	case "AU", "NZ":
		return localeProfiles[6]
	case "CA":
		return localeProfiles[7]
	case "FR", "BE", "LU":
		return localeProfiles[8]
	case "NL":
		return localeProfiles[9]
	case "ES", "PT":
		return localeProfiles[10]
	case "IT":
		return localeProfiles[11]
	}
	// Unknown exit country: keep a coherent English locale instead of randomly
	// presenting an unrelated language/timezone.
	if strings.TrimSpace(country) != "" {
		return localeProfiles[0]
	}
	return localeProfiles[seedIndex(seed, "locale", len(localeProfiles))]
}

var timezoneLongNames = map[string][2]string{
	"America/Los_Angeles": {"Pacific Standard Time", "Pacific Daylight Time"},
	"Asia/Tokyo":          {"Japan Standard Time", "Japan Standard Time"},
	"Asia/Singapore":      {"Singapore Standard Time", "Singapore Standard Time"},
	"Europe/London":       {"Greenwich Mean Time", "British Summer Time"},
	"Europe/Berlin":       {"Central European Standard Time", "Central European Summer Time"},
	"Asia/Shanghai":       {"China Standard Time", "China Standard Time"},
	"Australia/Sydney":    {"Australian Eastern Standard Time", "Australian Eastern Daylight Time"},
	"America/Toronto":     {"Eastern Standard Time", "Eastern Daylight Time"},
	"Europe/Paris":        {"Central European Standard Time", "Central European Summer Time"},
	"Europe/Amsterdam":    {"Central European Standard Time", "Central European Summer Time"},
	"Europe/Madrid":       {"Central European Standard Time", "Central European Summer Time"},
	"Europe/Rome":         {"Central European Standard Time", "Central European Summer Time"},
}

// timezoneLongName mirrors the long zone name Chrome puts in Date.toString(),
// switching to the daylight name only while the location is actually in DST.
func (h hardwareIdentity) timezoneLongName(now time.Time) string {
	names, ok := timezoneLongNames[h.TimezoneIANA]
	if !ok {
		if h.TimezoneName != "" {
			return h.TimezoneName
		}
		_, _ = now.In(h.timezoneLocation()).Zone()
		return now.In(h.timezoneLocation()).Format("MST")
	}
	if len(names) > 1 && names[1] != "" && now.In(h.timezoneLocation()).IsDST() {
		return names[1]
	}
	return names[0]
}

// browserProfile converts the registration machine identity into the stored
// browser profile so subsequent account requests keep the same UA, client
// hints, locale, timezone, screen and hardware values.
func (h hardwareIdentity) browserProfile() browserprofile.Profile {
	osName := "macOS"
	switch h.OSFamily {
	case "windows":
		osName = "Windows"
	case "linux":
		osName = "Linux"
	}
	availWidth, availHeight := h.avail()
	viewportWidth, viewportHeight := h.viewport()
	languages := make([]string, 0, 2)
	for _, part := range strings.Split(h.LocaleList, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			languages = append(languages, trimmed)
		}
	}
	return browserprofile.Profile{
		Name:                   "registration-" + h.OSFamily + "-chrome146",
		TLSProfile:             "chrome_146",
		BrowserFamily:          "chrome",
		BrowserOS:              osName,
		NavigatorPlatform:      h.Platform,
		NavigatorVendor:        h.Vendor,
		UserAgentDataPlatform:  h.SecCHUAPlatform,
		ChromeMajor:            "146",
		ChromeFullVersion:      "146.0.0.0",
		UserAgent:              h.UserAgent,
		SecCHUA:                h.SecCHUA,
		SecCHUAFullVersionList: h.SecCHUAFullVersionList,
		SecCHUAPlatform:        quotedHeader(h.SecCHUAPlatform),
		SecCHUAPlatformVersion: quotedHeader(h.SecCHUAPlatformVersion),
		SecCHUAMobile:          "?0",
		SecCHUAArch:            quotedHeader(h.SecCHUAArch),
		SecCHUABitness:         `"64"`,
		SecCHUAModel:           `""`,
		AcceptLanguage:         h.AcceptLanguage,
		NavigatorLanguage:      h.LocaleTag,
		NavigatorLanguages:     languages,
		TimezoneIANA:           h.TimezoneIANA,
		TimezoneName:           h.timezoneLongName(time.Now()),
		TimezoneOffsetMinutes:  h.timezoneOffsetMinutes(time.Now()),
		ScreenWidth:            h.Resolution[0],
		ScreenHeight:           h.Resolution[1],
		AvailWidth:             availWidth,
		AvailHeight:            availHeight,
		OuterWidth:             h.Resolution[0],
		OuterHeight:            h.Resolution[1],
		InnerWidth:             viewportWidth,
		InnerHeight:            viewportHeight,
		HardwareConcurrency:    h.Core,
		DeviceMemory:           h.DeviceMemory,
		JSHeapSizeLimit:        4294967296,
		DevicePixelRatio:       h.PixelRatio,
	}
}

// seedIndex64 is seedIndex for a range that does not fit an int32 index.
func seedIndex64(seed, facet string, n int64) int64 {
	if n <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(seed))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(facet))
	return int64(h.Sum64() % uint64(n))
}

// seedIndex maps a (seed, facet) pair onto [0, n) with a stable hash.
func seedIndex(seed, facet string, n int) int {
	if n <= 0 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(seed))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(facet))
	return int(h.Sum64() % uint64(n))
}

func (h hardwareIdentity) timezoneLocation() *time.Location {
	if h.TimezoneIANA != "" {
		if loc, err := time.LoadLocation(h.TimezoneIANA); err == nil {
			return loc
		}
	}
	return regPacificLocation()
}

func (h hardwareIdentity) timezoneOffsetMinutes(now time.Time) int {
	_, offset := now.In(h.timezoneLocation()).Zone()
	return offset / 60
}

// viewport is the window's inner size (window.innerWidth / innerHeight).
func (h hardwareIdentity) viewport() (int, int) {
	if h.OSFamily == "macos" || h.OSFamily == "" {
		_, availHeight := h.avail()
		return h.Resolution[0], availHeight - 87
	}
	return h.Resolution[0] * 46 / 100, h.Resolution[1] * 52 / 100
}

// avail is screen.availWidth / availHeight for the chosen OS profile.
func (h hardwareIdentity) avail() (int, int) {
	inset := 25
	switch h.OSFamily {
	case "windows":
		inset = 40
	case "linux":
		inset = 27
	}
	return h.Resolution[0], h.Resolution[1] - inset
}
