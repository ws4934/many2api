package register

import (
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
	state := r.newState(sessionID, identityKey, lang, region, egressNodeID)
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
