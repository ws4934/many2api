package musereg

import (
	"context"
	"strings"

	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// A domain address is an explicit single-login request. The public
// registration input cannot opt into this route or bypass Gmail validation.
func (s *Service) startDomainLogin(ctx context.Context, adminID uint64, in LoginInput) (SessionView, error) {
	email := strings.ToLower(strings.TrimSpace(in.Email))
	_, domain, _ := strings.Cut(email, "@")
	if len(email) > 254 || !batchEmailRe.MatchString(email) || strings.Contains(email, "..") ||
		domain == "gmail.com" || domain == "googlemail.com" || domain == "icloud.com" {
		return SessionView{}, InputError("请输入换绑后的自建域名邮箱")
	}
	if in.AccountID != 0 || in.SavedAccount || in.Mailbox != "" || in.EgressNodeID != 0 {
		return SessionView{}, InputError("邮箱登录不能同时指定账号、转发邮箱或出口节点")
	}
	mode := strings.ToLower(strings.TrimSpace(in.EmailProvider))
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "manual" && mode != "omnimail" {
		return SessionView{}, InputError("不支持的登录验证码渠道")
	}
	return s.Start(ctx, adminID, StartInput{domainLogin: true, RequestID: in.RequestID, AsyncStart: in.AsyncStart, ReviewLogin: true, Email: email, EmailProvider: mode, ProxyProfileID: in.ProxyProfileID, RetryProxySID: in.RetryProxySID})
}

func (s *Service) loginProvider(ctx context.Context, cfg Config, mode, email string, registrar *museregister.Registrar, reg *museregister.RegistrationState) (emailprovider.Provider, error) {
	if mode == "manual" {
		return &emailprovider.ManualProvider{}, nil
	}
	if mode == "" {
		mode = "auto"
	}
	if mode != "auto" && mode != "omnimail" && mode != "icloud" {
		return nil, InputError("不支持的登录验证码渠道")
	}
	kind := "domain"
	if mode == "icloud" || (mode == "auto" && strings.HasSuffix(strings.ToLower(email), "@icloud.com")) {
		kind = "icloud"
	}
	mail := s.providerConfig(cfg, "omnimail", "")
	if mail.OmniMailConfigured() {
		mail.DialContext = registrar.MailboxDialer(reg)
		prov := emailprovider.NewOmniMailProvider(mail, kind)
		if ok, err := prov.SupportsEmail(ctx, email); err == nil && ok {
			return prov, nil
		}
		_ = prov.Close()
	}
	if mode == "auto" {
		return &emailprovider.ManualProvider{}, nil
	}
	return nil, InputError("该邮箱不在已配置的 OmniMail 自建邮箱域名内，无法自动收码")
}
