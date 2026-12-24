package register

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	registerAuthBase               = "https://auth.openai.com"
	registerPlatformBase           = "https://platform.openai.com"
	registerPlatformOAuthClientID  = "app_2SKx67EdpoN0G6j64rFvigXD"
	registerPlatformOAuthRedirect  = registerPlatformBase + "/auth/callback"
	registerPlatformAudience       = "https://api.openai.com/v1"
	registerPlatformAuth0Client    = "eyJuYW1lIjoiYXV0aDAtc3BhLWpzIiwidmVyc2lvbiI6IjEuMjEuMCJ9"
	registerUserAgent              = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"
	registerSecCHUA                = `"Chromium";v="146", "Not-A.Brand";v="24", "Google Chrome";v="146"`
	registerSecCHUAFullVersionList = `"Chromium";v="146.0.0.0", "Not-A.Brand";v="24.0.0.0", "Google Chrome";v="146.0.0.0"`
	registerSentinelBase           = "https://sentinel.openai.com"
	registerSentinelURL            = registerSentinelBase + "/backend-api/sentinel/req"
	registerSentinelVersion        = "20260810913b"
	registerSentinelFrame          = registerSentinelBase + "/backend-api/sentinel/frame.html?sv=" + registerSentinelVersion
)

type sentinelTokenResult struct {
	Header string
	SO     string
}

func sentinelRequestHeaders(deviceID string, hw hardwareIdentity) map[string]string {
	return map[string]string{
		"Accept":                      "*/*",
		"Content-Type":                "text/plain;charset=UTF-8",
		"Origin":                      registerSentinelBase,
		"Referer":                     registerSentinelFrame,
		"User-Agent":                  hw.UserAgent,
		"sec-ch-ua":                   hw.SecCHUA,
		"sec-ch-ua-mobile":            "?0",
		"sec-ch-ua-platform":          quotedHeader(hw.SecCHUAPlatform),
		"sec-ch-ua-arch":              quotedHeader(hw.SecCHUAArch),
		"sec-ch-ua-bitness":           `"64"`,
		"sec-ch-ua-full-version-list": hw.SecCHUAFullVersionList,
		"sec-ch-ua-model":             `""`,
		"sec-ch-ua-platform-version":  quotedHeader(hw.SecCHUAPlatformVersion),
		"Accept-Language":             hw.AcceptLanguage,
		"sec-fetch-dest":              "empty",
		"sec-fetch-mode":              "cors",
		"sec-fetch-site":              "same-origin",
		"priority":                    "u=1, i",
	}
}

func authCookieHeader(client *http.Client) string {
	if client == nil || client.Jar == nil {
		return ""
	}
	u, err := url.Parse(registerAuthBase + "/")
	if err != nil {
		return ""
	}
	parts := make([]string, 0)
	for _, cookie := range client.Jar.Cookies(u) {
		if cookie.Name != "" {
			parts = append(parts, cookie.Name+"="+cookie.Value)
		}
	}
	return strings.Join(parts, "; ")
}

func buildAuthSentinel(ctx context.Context, client *http.Client, deviceID, flow, sid string, hw hardwareIdentity, onStep func(string)) (sentinelTokenResult, error) {
	profile := sentinelProfileFor(hw, hw.UserAgent, registerSentinelVersion)
	profile.Cookie = authCookieHeader(client)
	p := buildLegacyRequirementsTokenWithSID(hw, hw.UserAgent, sid)
	return fetchAuthSentinel(ctx, client, deviceID, flow, p, sid, hw, profile)
}

// buildPasswordSentinelBundle reproduces the password page's three capability
// probes. They share one requirements token, matching the current web client;
// only the username_password_create result is consumed by user/register.
func buildPasswordSentinelBundle(ctx context.Context, client *http.Client, deviceID, iframeSID string, hw hardwareIdentity) (sentinelTokenResult, error) {
	profile := sentinelProfileFor(hw, hw.UserAgent, registerSentinelVersion)
	profile.Cookie = authCookieHeader(client)
	p := buildLegacyRequirementsTokenWithSID(hw, hw.UserAgent, iframeSID)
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
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, registerSentinelURL, bytes.NewReader(body))
		if err != nil {
			return sentinelTokenResult{}, err
		}
		for key, value := range sentinelRequestHeaders(deviceID, hw) {
			req.Header.Set(key, value)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("sentinel request: %w", err)
			if attempt < 2 && ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return sentinelTokenResult{}, ctx.Err()
				case <-time.After(time.Duration(1<<attempt) * time.Second):
				}
				continue
			}
			return sentinelTokenResult{}, lastErr
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		status := resp.StatusCode
		resp.Body.Close()
		if status == http.StatusForbidden || status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests || status >= 500 {
			lastErr = fmt.Errorf("sentinel request HTTP %d: %s", status, summarizeBody(string(raw)))
			if attempt < 2 {
				select {
				case <-ctx.Done():
					return sentinelTokenResult{}, ctx.Err()
				case <-time.After(time.Duration(1<<attempt) * time.Second):
				}
				continue
			}
			return sentinelTokenResult{}, lastErr
		}
		if status < 200 || status >= 300 {
			return sentinelTokenResult{}, fmt.Errorf("sentinel request HTTP %d: %s", status, summarizeBody(string(raw)))
		}
		var envelope map[string]any
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return sentinelTokenResult{}, fmt.Errorf("sentinel response invalid: %w", err)
		}
		if success, ok := envelope["success"].(bool); ok && !success {
			return sentinelTokenResult{}, fmt.Errorf("sentinel challenge returned business failure")
		}
		if v, ok := envelope["error"]; ok && hasErrorValue(v) {
			return sentinelTokenResult{}, fmt.Errorf("sentinel challenge returned business failure")
		}
		if v, ok := envelope["e"]; ok && hasErrorValue(v) {
			return sentinelTokenResult{}, fmt.Errorf("sentinel challenge returned business failure")
		}
		for _, key := range []string{"proofofwork", "turnstile", "so"} {
			if v, ok := envelope[key]; ok && v != nil {
				if _, ok := v.(map[string]any); !ok {
					return sentinelTokenResult{}, fmt.Errorf("sentinel challenge %s must be an object", key)
				}
			}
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
			proof, err = buildProofTokenWithSID(hw, challenge.Proof.Seed, challenge.Proof.Difficulty, hw.UserAgent, sid)
			if err != nil {
				return sentinelTokenResult{}, err
			}
		}
		turnstile := ""
		dxTurnstile := strings.TrimSpace(challenge.Turnstile.DX)
		if challenge.Turnstile.Required || dxTurnstile != "" {
			if dxTurnstile == "" {
				return sentinelTokenResult{}, fmt.Errorf("sentinel turnstile challenge missing payload")
			}
			turnstile, err = solveSentinelPayloadFor(dxTurnstile, p, profile)
			if err != nil {
				return sentinelTokenResult{}, fmt.Errorf("solve sentinel turnstile: %w", err)
			}
			if strings.TrimSpace(turnstile) == "" {
				return sentinelTokenResult{}, fmt.Errorf("sentinel turnstile token is empty")
			}
		}
		so := ""
		snapshotDX := strings.TrimSpace(challenge.SO.SnapshotDX)
		collectorDX := strings.TrimSpace(challenge.SO.CollectorDX)
		if challenge.SO.Required || snapshotDX != "" || collectorDX != "" {
			if snapshotDX == "" {
				return sentinelTokenResult{}, fmt.Errorf("sentinel session observer required without snapshot payload")
			}
			programs := make([]string, 0, 2)
			if collectorDX != "" {
				programs = append(programs, collectorDX)
			}
			programs = append(programs, snapshotDX)
			solved, solveErr := solveSentinelPayloadSequenceFor(programs, p, profile)
			if solveErr != nil {
				return sentinelTokenResult{}, fmt.Errorf("solve sentinel session observer: %w", solveErr)
			}
			if strings.TrimSpace(solved) == "" {
				return sentinelTokenResult{}, fmt.Errorf("sentinel session observer produced an empty token")
			}
			so, err = encodeSOToken(solved, challenge.Token, deviceID, flow)
			if err != nil {
				return sentinelTokenResult{}, err
			}
		}
		var turnstileValue any
		if strings.TrimSpace(turnstile) != "" {
			turnstileValue = turnstile
		}
		header, _ := json.Marshal(map[string]any{
			"p": proof, "t": turnstileValue, "c": challenge.Token, "id": deviceID, "flow": flow,
		})
		return sentinelTokenResult{Header: string(header), SO: so}, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("sentinel request failed")
	}
	return sentinelTokenResult{}, lastErr
}

func encodeSOToken(value, challenge, deviceID, flow string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("sentinel SO token is empty")
	}
	if strings.HasPrefix(value, "{") {
		var payload map[string]any
		if err := json.Unmarshal([]byte(value), &payload); err != nil {
			return "", fmt.Errorf("sentinel SO token JSON invalid: %w", err)
		}
		so, ok := payload["so"].(string)
		if !ok || strings.TrimSpace(so) == "" {
			return "", errors.New("sentinel SO token missing valid so field")
		}
		if v, ok := payload["e"]; ok && hasErrorValue(v) {
			return "", errors.New("sentinel SO token returned error")
		}
		if v, ok := payload["error"]; ok && hasErrorValue(v) {
			return "", errors.New("sentinel SO token returned error")
		}
		for key, expected := range map[string]string{"c": challenge, "id": deviceID, "flow": flow} {
			if existing, ok := payload[key]; ok {
				if text, _ := existing.(string); text != expected {
					return "", fmt.Errorf("sentinel SO token %s mismatch", key)
				}
			}
			payload[key] = expected
		}
		out, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
	out, err := json.Marshal(map[string]string{"so": value, "c": challenge, "id": deviceID, "flow": flow})
	if err != nil {
		return "", err
	}
	return string(out), nil
}
