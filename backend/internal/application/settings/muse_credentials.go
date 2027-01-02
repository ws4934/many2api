package settings

import (
	"context"
	"errors"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/infra/config"
)

// MuseCredentialEdit is write-only. A blank secret preserves a saved value only
// for the same service identity; removing it requires an explicit clear.
type MuseCredentialEdit struct {
	Identity    string
	Endpoint    string
	Secret      string
	ClearSecret bool
}

// UpdateMuseCredential edits one service binding without round-tripping the
// rest of the settings through the client. It shares the global revision.
func (s *Service) UpdateMuseCredential(ctx context.Context, revision uint64, service string, edit MuseCredentialEdit) (Snapshot, error) {
	return s.update(ctx, revision, func(next config.Config) (config.Config, error) {
		reg := &next.Provider.Muse.Registration
		var err error
		switch service {
		case "omnimail":
			err = setOmniMail(reg, *reg, edit)
		case "gmail":
			err = setGmailClient(reg, *reg, edit)
		default:
			return config.Config{}, errors.New("未知的服务凭据")
		}
		if err != nil {
			return config.Config{}, err
		}
		return next, next.Validate()
	})
}

func setOmniMail(reg *config.MuseRegistrationConfig, previous config.MuseRegistrationConfig, edit MuseCredentialEdit) error {
	reg.OmniMailBaseURL = strings.TrimSpace(edit.Endpoint)
	reg.OmniMailEmail = strings.TrimSpace(edit.Identity)
	changed := strings.TrimRight(reg.OmniMailBaseURL, "/") != strings.TrimRight(strings.TrimSpace(previous.OmniMailBaseURL), "/") ||
		reg.OmniMailEmail != strings.TrimSpace(previous.OmniMailEmail)
	secret, err := edit.resolve(previous.OmniMailPassword, changed, "修改 OmniMail 地址或登录邮箱时，请重新输入 API Key 或密码，或清除已保存的凭据")
	reg.OmniMailPassword = secret
	return err
}

func setGmailClient(reg *config.MuseRegistrationConfig, previous config.MuseRegistrationConfig, edit MuseCredentialEdit) error {
	reg.GmailOAuthClientID = strings.TrimSpace(edit.Identity)
	reg.GmailOAuthRedirectURI = strings.TrimSpace(edit.Endpoint)
	secret, err := edit.resolve(previous.GmailOAuthClientSecret, reg.GmailOAuthClientID != strings.TrimSpace(previous.GmailOAuthClientID),
		"修改 Gmail OAuth Client ID 时，请重新输入或清除已保存的 Client Secret")
	reg.GmailOAuthClientSecret = secret
	return err
}

func (edit MuseCredentialEdit) resolve(saved string, bindingChanged bool, message string) (string, error) {
	switch {
	case edit.ClearSecret && edit.Secret != "":
		return "", errors.New("不能同时清除并设置凭据")
	case edit.ClearSecret || edit.Secret != "":
		return edit.Secret, nil
	case bindingChanged && saved != "":
		return "", errors.New(message)
	default:
		return saved, nil
	}
}
