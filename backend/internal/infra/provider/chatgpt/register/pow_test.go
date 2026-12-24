package register

import (
	"strings"
	"testing"
)

func TestFingerprintConfigMatchesAuthSentinelProtocol(t *testing.T) {
	hw := hardwareIdentityForSeed("device-123")
	config := buildPOWConfigWithSID(hw, registerUserAgent, "sid-123")
	if len(config) != 25 {
		t.Fatalf("config length = %d, want 25", len(config))
	}
	if config[5] != nil || config[6] != nil {
		t.Fatalf("script/build slots should be null, got %v/%v", config[5], config[6])
	}
	if config[2] != 4294967296 || config[10] != "undefined" {
		t.Fatalf("unexpected SDK probe slots: heap=%v nav=%v", config[2], config[10])
	}
	if config[6] != nil {
		t.Fatalf("build id should be null, got %v", config[6])
	}
	if config[14] != "sid-123" {
		t.Fatalf("sid = %v, want sid-123", config[14])
	}
	if token := buildLegacyRequirementsTokenWithSID(hw, registerUserAgent, "sid-123"); !strings.HasSuffix(token, "~S") {
		t.Fatalf("requirements token missing ~S suffix: %q", token)
	}
}
