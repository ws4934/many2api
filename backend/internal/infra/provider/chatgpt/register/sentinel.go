package register

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	registerAuthBase               = "https://auth.openai.com"
	registerPlatformBase           = "https://platform.openai.com"
	registerPlatformOAuthClientID  = "app_2SKx67EdpoN0G6j64rFvigXD"
	registerPlatformOAuthRedirect  = registerPlatformBase + "/auth/callback"
	registerPlatformAudience       = "https://api.openai.com/v1"
	registerPlatformAuth0Client    = "eyJuYW1lIjoiYXV0aDAtc3BhLWpzIiwidmVyc2lvbiI6IjEuMjEuMCJ9"
	registerUserAgent              = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"
	registerSecCHUA                = `"Google Chrome";v="145", "Not?A_Brand";v="8", "Chromium";v="145"`
	registerSecCHUAFullVersionList = `"Chromium";v="145.0.0.0", "Not:A-Brand";v="99.0.0.0", "Google Chrome";v="145.0.0.0"`
	registerSentinelBase           = "https://sentinel.openai.com"
	registerSentinelURL            = registerSentinelBase + "/backend-api/sentinel/req"
	registerSentinelVersion        = "20260810913b"
	registerSentinelFrame          = registerSentinelBase + "/backend-api/sentinel/frame.html?sv=" + registerSentinelVersion
)

type sentinelTokenResult struct {
	Header string
	SO     string
}

func sentinelRequestHeaders(deviceID string) map[string]string {
	return map[string]string{
		"Accept":             "*/*",
		"Content-Type":       "text/plain;charset=UTF-8",
		"Origin":             registerSentinelBase,
		"Referer":            registerSentinelFrame,
		"User-Agent":         registerUserAgent,
		"sec-ch-ua":          registerSecCHUA,
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": `"Windows"`,
		"Accept-Language":    "en-US,en;q=0.9",
		"sec-fetch-dest":     "empty",
		"sec-fetch-mode":     "cors",
		"sec-fetch-site":     "same-origin",
		"priority":           "u=1, i",
	}
}

func buildAuthSentinel(ctx context.Context, client *http.Client, deviceID, flow, sid string, onStep func(string)) (sentinelTokenResult, error) {
	hw := hardwareIdentityForSeed(deviceID)
	profile := sentinelProfileFor(hw, registerUserAgent, registerSentinelVersion)
	p := buildLegacyRequirementsTokenWithSID(hw, registerUserAgent, sid)
	return fetchAuthSentinel(ctx, client, deviceID, flow, p, sid, hw, profile)
}

// buildPasswordSentinelBundle reproduces the password page's three capability
// probes. They share one requirements token, matching the current web client;
// only the username_password_create result is consumed by user/register.
func buildPasswordSentinelBundle(ctx context.Context, client *http.Client, deviceID, iframeSID string) (sentinelTokenResult, error) {
	hw := hardwareIdentityForSeed(deviceID)
	profile := sentinelProfileFor(hw, registerUserAgent, registerSentinelVersion)
	p := buildLegacyRequirementsTokenWithSID(hw, registerUserAgent, iframeSID)
	var result sentinelTokenResult
	for _, flow := range []string{"email_otp_validate", "username_password_create", "authorize_continue"} {
		next, err := fetchAuthSentinel(ctx, client, deviceID, flow, p, iframeSID, hw, profile)
		if err != nil {
			return sentinelTokenResult{}, err
		}
		if flow == "username_password_create" {
			result = next
		}
	}
	return result, nil
}

func fetchAuthSentinel(ctx context.Context, client *http.Client, deviceID, flow, p, sid string, hw hardwareIdentity, profile sentinelProfile) (sentinelTokenResult, error) {
	body, _ := json.Marshal(map[string]string{"p": p, "id": deviceID, "flow": flow})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, registerSentinelURL, bytes.NewReader(body))
	if err != nil {
		return sentinelTokenResult{}, err
	}
	for key, value := range sentinelRequestHeaders(deviceID) {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return sentinelTokenResult{}, fmt.Errorf("sentinel request: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return sentinelTokenResult{}, fmt.Errorf("sentinel request HTTP %d", resp.StatusCode)
	}
	var challenge struct {
		Token string `json:"token"`
		Proof struct {
			Required   bool   `json:"required"`
			Seed       string `json:"seed"`
			Difficulty string `json:"difficulty"`
		} `json:"proofofwork"`
		Turnstile struct {
			Required bool   `json:"required"`
			DX       string `json:"dx"`
		} `json:"turnstile"`
		SO struct {
			Required    bool   `json:"required"`
			CollectorDX string `json:"collector_dx"`
			SnapshotDX  string `json:"snapshot_dx"`
		} `json:"so"`
	}
	if err := json.Unmarshal(raw, &challenge); err != nil {
		return sentinelTokenResult{}, fmt.Errorf("sentinel response invalid: %w", err)
	}
	if strings.TrimSpace(challenge.Token) == "" {
		return sentinelTokenResult{}, fmt.Errorf("sentinel challenge missing token")
	}
	proof := p
	if challenge.Proof.Required {
		proof, err = buildProofTokenWithSID(hw, challenge.Proof.Seed, challenge.Proof.Difficulty, registerUserAgent, sid)
		if err != nil {
			return sentinelTokenResult{}, err
		}
	}
	turnstile := ""
	if challenge.Turnstile.Required {
		if strings.TrimSpace(challenge.Turnstile.DX) == "" {
			return sentinelTokenResult{}, fmt.Errorf("sentinel turnstile challenge missing payload")
		}
		turnstile, err = solveSentinelPayloadFor(challenge.Turnstile.DX, p, profile)
		if err != nil {
			return sentinelTokenResult{}, fmt.Errorf("solve sentinel turnstile: %w", err)
		}
	}
	so := ""
	if challenge.SO.Required {
		// The session-observer program is optional in older SDKs. Solve it when
		// present; an unsolved required SO must not silently become an empty
		// header, so surface the error to the caller.
		dx := strings.TrimSpace(challenge.SO.SnapshotDX)
		if dx == "" {
			dx = strings.TrimSpace(challenge.SO.CollectorDX)
		}
		if dx == "" {
			return sentinelTokenResult{}, fmt.Errorf("sentinel session observer required without payload")
		}
		solved, solveErr := solveSentinelPayloadFor(dx, p, profile)
		if solveErr != nil {
			return sentinelTokenResult{}, fmt.Errorf("solve sentinel session observer: %w", solveErr)
		}
		so = encodeSOToken(solved, challenge.Token, deviceID, flow)
	}
	header, _ := json.Marshal(map[string]string{
		"p": proof, "t": turnstile, "c": challenge.Token, "id": deviceID, "flow": flow,
	})
	return sentinelTokenResult{Header: string(header), SO: so}, nil
}

func encodeSOToken(value, challenge, deviceID, flow string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "{") {
		var payload map[string]any
		if json.Unmarshal([]byte(value), &payload) == nil {
			if _, ok := payload["so"].(string); ok {
				payload["c"], payload["id"], payload["flow"] = challenge, deviceID, flow
				if out, err := json.Marshal(payload); err == nil {
					return string(out)
				}
			}
		}
	}
	out, _ := json.Marshal(map[string]string{"so": value, "c": challenge, "id": deviceID, "flow": flow})
	return string(out)
}
