package register

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func (r *Registrar) NewRebindState(credential accountdomain.Credential, cipher *security.Cipher, frlToken, metaCookiesJSON, identityKey, lang, region string, egressNodeID uint64, sessionID string) (*RegistrationState, error) {
	if cipher == nil {
		return nil, fmt.Errorf("缺少凭据解密器")
	}
	var metaJar []cookie
	if strings.TrimSpace(metaCookiesJSON) != "" {
		if err := json.Unmarshal([]byte(metaCookiesJSON), &metaJar); err != nil {
			return nil, fmt.Errorf("解析 Meta 登录会话: %w", err)
		}
	}
	if strings.TrimSpace(frlToken) == "" && len(metaCookies(metaJar)) == 0 {
		return nil, fmt.Errorf("账号缺少 Meta 登录会话或 frl_access_token，无法换绑")
	}
	encrypted := credential.EncryptedAccessToken
	if strings.TrimSpace(encrypted) == "" {
		encrypted = credential.EncryptedRefreshToken
	}
	plain, err := cipher.Decrypt(encrypted)
	if err != nil {
		return nil, fmt.Errorf("解密 Muse cookie jar: %w", err)
	}
	var jar []cookie
	if err := json.Unmarshal([]byte(plain), &jar); err != nil {
		return nil, fmt.Errorf("解析 Muse cookie jar: %w", err)
	}
	if sessionID == "" {
		sessionID = fmt.Sprintf("rebind-%d", credential.ID)
	}
	state := r.newState(sessionID, AccountBrowserIdentity(credential.ID, identityKey), lang, region, egressNodeID)
	if egressNodeID == 0 && credential.EgressNodeID != 0 {
		state.EgressNodeID = credential.EgressNodeID
	}
	state.Cookies = append(jar, metaJar...)
	state.FrlAccessToken = strings.TrimSpace(frlToken)
	state.Existing = true
	state.Email = credential.Email
	state.RebindAccountID = credential.ID
	return state, nil
}

// RefreshMuseSession re-bootstraps the first-party Muse login session from
// the saved frl_access_token after an Accounts Center mutation. Some Muse
// deployments invalidate the old hatch_sess when the account email changes.
func (r *Registrar) RefreshMuseSession(ctx context.Context, reg *RegistrationState, log func(string)) error {
	if reg == nil || strings.TrimSpace(reg.FrlAccessToken) == "" {
		return errors.New("缺少 frl_access_token，无法刷新 Muse 会话")
	}
	saved := reg.Cookies
	// Match the reference client: bootstrap from a clean jar so an expired
	// hatch_sess cannot shadow the newly minted first-party session.
	reg.Cookies = nil
	if err := r.bootstrapSession(ctx, reg, log); err != nil {
		reg.Cookies = saved
		return err
	}
	if strings.TrimSpace(cookieValue(museCookies(reg.Cookies), cookieSession)) == "" {
		// Some bootstrap responses only refresh non-session cookies. Keep
		// the old jar rather than dropping a still-valid hatch_sess.
		for _, c := range saved {
			reg.Cookies = upsertRegistrationCookie(reg.Cookies, c)
		}
	}
	return nil
}

// MuseSession returns only the Muse-domain jar. Never mix Accounts Center
// cookies into the account's primary credential.
func (reg *RegistrationState) MuseSession() (string, time.Time, error) {
	cookies := museCookies(reg.Cookies)
	if strings.TrimSpace(cookieValue(cookies, cookieSession)) == "" {
		return "", time.Time{}, errors.New("换绑后的登录会话无效")
	}
	raw, err := json.Marshal(cookies)
	return string(raw), jarExpiry(cookies), err
}
