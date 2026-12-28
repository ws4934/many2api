package register

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
)

const oneTapCookie = "__Host-hatch_one_tap"

// CanOneTap reports whether the jar holds the remembered-device credential
// that muse.ai accepts in place of an email code.
func (reg *RegistrationState) CanOneTap() bool {
	return cookieValue(museCookies(reg.Cookies), oneTapCookie) != ""
}

// OneTapLogin replaces the login cookie through muse.ai's saved-account login.
// It never sends a code. On failure the original jar is left in place.
func (r *Registrar) OneTapLogin(ctx context.Context, reg *RegistrationState) (err error) {
	if !reg.CanOneTap() {
		return regErr(http.StatusConflict, "muse_one_tap_missing", "账号没有免密登录凭据", false)
	}
	saved := reg.Cookies
	defer func() {
		if err != nil {
			reg.Cookies = saved
		}
	}()
	reg.Cookies = oneTapJar(saved)
	if _, err := r.restartAuth(ctx, reg, func(string) {}); err != nil {
		return err
	}
	if len(reg.savedAccounts) == 0 {
		out, err := r.nativePost(ctx, reg, "saved-accounts", map[string]any{})
		if err != nil {
			return err
		}
		reg.savedAccounts = asList(out["saved_accounts"])
	}
	id := oneTapMatch(reg.savedAccounts, reg.Email)
	if id == "" {
		return regErr(http.StatusConflict, "muse_one_tap_unavailable", "没有可唯一匹配的免密登录账号", false)
	}
	out, err := r.nativePost(ctx, reg, "one-tap-login", map[string]any{"saved_account_id": id, "security_key_related_origins": false})
	if err != nil {
		return err
	}
	if out["one_tap"] == "unavailable" || out["registration_state"] == "two_factor_required" || out["reactivation_required"] == true {
		return regErr(http.StatusConflict, "muse_one_tap_unavailable", "Muse 要求重新验证，无法免密登录", false)
	}
	if cookieValue(museCookies(reg.Cookies), cookieSession) == "" {
		return regErr(http.StatusBadGateway, "muse_one_tap_no_session", "免密登录未返回新的登录会话", false)
	}
	return nil
}

// The flow must start logged out, but from the same remembered device.
func oneTapJar(jar []cookie) []cookie {
	return slices.DeleteFunc(museCookies(jar), func(c cookie) bool { return c.Name == cookieSession || c.Name == cookieVML })
}

func (r *Registrar) nativePost(ctx context.Context, reg *RegistrationState, endpoint string, body map[string]any) (map[string]any, error) {
	payload, _ := json.Marshal(body)
	resp, data, err := r.do(ctx, reg, http.MethodPost, r.siteURL+"/api/auth/native/"+endpoint, "json", payload, r.authHeaders(reg))
	if err != nil {
		return nil, err
	}
	out, err := r.nativeReply(resp, data)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && !pageRedirect(resp.StatusCode) {
		return nil, startHTTPError(resp, data, "muse_one_tap_failed")
	}
	return out, nil
}

// oneTapMatch never guesses between several accounts remembered by a device.
func oneTapMatch(items []any, email string) string {
	var ids []string
	for _, item := range items {
		data := asMap(item)
		id := strings.TrimSpace(strField(data, "saved_account_id"))
		if id == "" || data["one_tap_available"] == false {
			continue
		}
		if address := strings.TrimSpace(strField(data, "email")); email != "" && strings.EqualFold(address, email) {
			return id
		}
		ids = append(ids, id)
	}
	if len(ids) == 1 {
		return ids[0]
	}
	return ""
}

// Retryable reports a failure that says nothing about the login itself.
func Retryable(err error) bool {
	var failure *RegistrationError
	if !errors.As(err, &failure) {
		return true
	}
	var wire *ConnectionFailure
	return errors.As(err, &wire) || failure.Upstream != nil && (failure.Upstream.HTTPStatus() == http.StatusTooManyRequests || failure.Upstream.HTTPStatus() >= 500)
}
