package register

import (
	"hash/fnv"
	"strings"
	"time"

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
	{"en-GB", "en-GB", "en-GB,en-US;q=0.9,en;q=0.8", "Europe/London", "British Summer Time"},
	{"de-DE", "de-DE", "de-DE,de;q=0.9,en-US;q=0.8,en;q=0.7", "Europe/Berlin", "Central European Summer Time"},
	{"zh-CN", "zh-CN", "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7", "Asia/Shanghai", "China Standard Time"},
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
	seed = strings.TrimSpace(seed)
	osP := osProfiles[seedIndex(seed, "os", len(osProfiles))]
	loc := localeProfiles[seedIndex(seed, "locale", len(localeProfiles))]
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
