package register

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/browserprofile"
)

func TestHardwareIdentityAlignsLocaleWithCountry(t *testing.T) {
	for _, tc := range []struct{ country, locale, zone string }{
		{"US", "en-US", "America/Los_Angeles"},
		{"SG", "en-SG", "Asia/Singapore"},
		{"GB", "en-GB", "Europe/London"},
		{"JP", "ja-JP", "Asia/Tokyo"},
		{"DE", "de-DE", "Europe/Berlin"},
	} {
		hw := hardwareIdentityForSeedCountry("seed-1", tc.country)
		if hw.LocaleTag != tc.locale || hw.TimezoneIANA != tc.zone {
			t.Fatalf("%s: locale=%s zone=%s", tc.country, hw.LocaleTag, hw.TimezoneIANA)
		}
	}
}

func TestTimezoneLongNameUsesDST(t *testing.T) {
	hw := hardwareIdentityForSeedCountry("seed-1", "GB")
	winter := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	summer := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	if got := hw.timezoneLongName(winter); got != "Greenwich Mean Time" {
		t.Fatalf("winter = %q", got)
	}
	if got := hw.timezoneLongName(summer); got != "British Summer Time" {
		t.Fatalf("summer = %q", got)
	}
}

func TestRegistrationBrowserProfileRoundTrips(t *testing.T) {
	hw := hardwareIdentityForSeedCountry("seed-1", "SG")
	p := hw.browserProfile()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	parsed, ok := browserprofile.Parse(p)
	if !ok {
		t.Fatalf("profile rejected: %s", raw)
	}
	if parsed.UserAgent != hw.UserAgent || parsed.TimezoneIANA != hw.TimezoneIANA || parsed.HardwareConcurrency != hw.Core || parsed.ChromeMajor != "146" {
		t.Fatalf("profile mismatch: %+v", parsed)
	}
}
