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
	if script, _ := config[5].(string); !strings.Contains(script, "sentinel.openai.com/sentinel/"+registerSentinelVersion+"/sdk.js") {
		t.Fatalf("unexpected script src: %v", config[5])
	}
	if config[6] != nil {
		t.Fatalf("build id should be null, got %v", config[6])
	}
	if config[14] != "sid-123" {
		t.Fatalf("sid = %v, want sid-123", config[14])
	}
}
