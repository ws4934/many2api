package register

import (
	"hash/fnv"
	"strings"

	"github.com/google/uuid"
)

// hardwareIdentity is the machine-level identity a browser exposes through
// navigator and screen. Every surface that describes the same machine is
// rendered from one instance of it, so the PoW probe array, the sentinel
// fingerprint programs and client_contextual_info can never disagree about the
// screen size, core count or GPU.
//
// It is derived from the account's device id instead of being drawn per
// request: a browser does not swap its monitor between two API calls, and two
// independent draws for one account would produce a pair of fingerprints that
// contradict each other.
type hardwareIdentity struct {
	Resolution           [2]int
	Core                 int
	DeviceMemory         int
	PixelRatio           float64
	Platform             string
	Vendor               string
	WebGLVendor          string
	WebGLRenderer        string
	MaxTextureSize       int
	StorageQuota         int64
	StorageUsage         int64
	SessionObserverOwner string
	// Seed is the value the identity was derived from. Facets that are not
	// drawn from a pool (the storage estimate) still need it, so that every
	// surface describing this machine stays reproducible.
	Seed string
}

// hardwareResolutionPool holds real desktop resolutions. Inventing a monitor
// size, or pairing a 4K screen with an integrated GPU, is exactly the kind of
// incoherence a fingerprint check looks for.
// hardwareProfilePool mirrors the current reference macOS Chrome desktop
// profiles. Resolution and core count are drawn together so a fingerprint never
// pairs a monitor size with a core count that the reference profile never emits.
var hardwareProfilePool = []struct {
	Resolution [2]int
	Core       int
}{
	{[2]int{1680, 1050}, 6},
	{[2]int{1440, 900}, 8},
	{[2]int{1512, 982}, 8},
	{[2]int{1680, 1050}, 8},
	{[2]int{1728, 1117}, 10},
	{[2]int{1800, 1169}, 10},
	{[2]int{2056, 1329}, 12},
}

// hardwareMemoryPool matches the current macOS Chrome desktop profiles.
var hardwareMemoryPool = []int{8}

var hardwarePixelRatioPool = []float64{2}

// hardwareGPU keeps the renderer string, the vendor string and the max texture
// size together, because a program that reads all three must see one card.
type hardwareGPU struct {
	vendor   string
	renderer string
	maxTex   int
}

var hardwareGPUPool = []hardwareGPU{
	{"Google Inc. (Apple)", "ANGLE (Apple, ANGLE Metal Renderer: Apple M2, Unspecified Version)", 16384},
	{"Google Inc. (Apple)", "ANGLE (Apple, ANGLE Metal Renderer: Apple M2 Pro, Unspecified Version)", 16384},
	{"Google Inc. (Apple)", "ANGLE (Apple, ANGLE Metal Renderer: Apple M2 Max, Unspecified Version)", 16384},
}

// screenAvailHeightInset mirrors the current macOS browser profile work area.
const screenAvailHeightInset = 25

// storageQuotaPool holds the StorageManager.estimate() quota a desktop Chrome
// profile reports. Chrome derives it from the volume's free space, so the value
// is stable for one machine and lands in the tens of gigabytes on a typical
// desktop; a value outside that band would itself be a tell.
var storageQuotaPool = []int64{
	24451860666,
	10737418240,
	21849382912,
	32212254720,
	16106127360,
	26843545600,
}

// hardwareIdentityForSeed maps a stable seed (the account's device id) onto one
// machine identity. An empty seed yields a fixed identity rather than a random
// one, so a client built without a fingerprint still reports something coherent.
func hardwareIdentityForSeed(seed string) hardwareIdentity {
	seed = strings.TrimSpace(seed)
	profile := hardwareProfilePool[seedIndex(seed, "profile", len(hardwareProfilePool))]
	core := profile.Core
	gpu := hardwareGPUPool[0]
	if core >= 12 {
		gpu = hardwareGPUPool[2]
	} else if core >= 10 {
		gpu = hardwareGPUPool[1]
	}
	quota := storageQuotaPool[seedIndex(seed, "storage-quota", len(storageQuotaPool))]
	owner := uuid.NewSHA1(uuid.NameSpaceOID, []byte(seed+":oai-so-owner")).String()
	return hardwareIdentity{
		Resolution:     profile.Resolution,
		Core:           core,
		DeviceMemory:   hardwareMemoryPool[seedIndex(seed, "memory", len(hardwareMemoryPool))],
		PixelRatio:     hardwarePixelRatioPool[seedIndex(seed, "pixel-ratio", len(hardwarePixelRatioPool))],
		Platform:       "MacIntel",
		Vendor:         "Google Inc.",
		WebGLVendor:    gpu.vendor,
		WebGLRenderer:  gpu.renderer,
		MaxTextureSize: gpu.maxTex,
		StorageQuota:   quota,
		// Usage is the few hundred kilobytes a chat page's caches occupy. It is
		// drawn from the same seed so the pair stays consistent across calls.
		StorageUsage:         seedIndex64(seed, "storage-usage", 2_000_000),
		SessionObserverOwner: owner,
		Seed:                 seed,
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

// seedIndex maps a (seed, facet) pair onto [0, n) with a stable hash. Each facet
// of one identity is drawn independently, but a given seed always lands on the
// same combination.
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

// viewport is the window's inner size (window.innerWidth / innerHeight),
// matching the current reference macOS profile: outer = available work area,
// viewport height = outer height - 87.
func (h hardwareIdentity) viewport() (int, int) {
	_, availHeight := h.avail()
	return h.Resolution[0], availHeight - 87
}

// avail is screen.availWidth / availHeight.
func (h hardwareIdentity) avail() (int, int) {
	return h.Resolution[0], h.Resolution[1] - screenAvailHeightInset
}
