// Package emailprovider abstracts email channels used by account registration.
package emailprovider

import (
	"context"
	"errors"
	"net"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
)

type Prepared struct {
	Email   string
	Mailbox string
	Meta    map[string]any
	// Reserved reports an iCloud alias leased in the pool; the caller settles it.
	Reserved bool
}

type Provider interface {
	Name() string
	SupportsAutoOTP() bool
	// Prepare resolves the address to register and its mailbox/recipient for OTP polling.
	// email may be empty for channels that generate or pick an address.
	Prepare(ctx context.Context, email, mailbox, usedFor string) (Prepared, error)
	Baseline(ctx context.Context, email, mailbox string) (map[string]struct{}, error)
	WaitOTP(ctx context.Context, email, mailbox string, baseline map[string]struct{}, since time.Time, timeout, pollInterval time.Duration, senderContains, subjectContains string) (string, map[string]any, error)
	Close() error
}

// A transport error may contain the full mailbox URL, including tokens.
func privateRequestError(err error) error {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return cause
		}
	}
	return errors.New("邮箱服务请求失败")
}

var ErrUnsupported = errors.New("email provider unsupported")

type AliasPool interface {
	ClaimICloudAlias(ctx context.Context, usedFor string) (string, error)
	SyncICloudAliases(ctx context.Context, emails []string) (emailpool.AliasSync, error)
	MarkEmailPoolUsed(ctx context.Context, kind, provider, email, domain, usedFor string) error
}

type Config struct {
	// Selected task transport, independent of the server's default route.
	DialContext func(context.Context, string, string) (net.Conn, error)
	// Provider is the public selection key. Resolve it once into source and delivery.
	Provider         string
	OmniMailBaseURL  string
	OmniMailEmail    string
	OmniMailPassword string
	OmniMailDomain   string
	ICloudForward    string
	ICloudAccountID  string
	Pool             AliasPool
	// EmailCredential carries the selected Gmail mailbox's OAuth credentials or access token.
	EmailCredential string
	MuseOTP         bool
}

func (cfg Config) omniMailAPIKey() string {
	if key := strings.TrimSpace(cfg.OmniMailPassword); strings.HasPrefix(key, "om_sk_") {
		return key
	}
	return ""
}

func (cfg Config) OmniMailConfigured() bool {
	return strings.TrimSpace(cfg.OmniMailBaseURL) != "" &&
		(cfg.omniMailAPIKey() != "" || (strings.TrimSpace(cfg.OmniMailEmail) != "" && cfg.OmniMailPassword != ""))
}

// Route separates the address inventory from the service that reads its mail.
// "icloud" is an address source behind OmniMail, never a token pickup service.
type Route struct {
	Source   string `json:"source"`
	Delivery string `json:"delivery"`
}

func MailRoute(selection string) Route {
	switch strings.ToLower(strings.TrimSpace(selection)) {
	case "gmail":
		return Route{Source: emailpool.KindGmail, Delivery: "gmail"}
	case "icloud_relay", "icloud_token":
		return Route{Source: emailpool.KindICloudRelay, Delivery: "icloud_relay"}
	case "omnimail":
		return Route{Source: emailpool.KindDomain, Delivery: "omnimail"}
	case "icloud", "private":
		return Route{Source: emailpool.KindICloud, Delivery: "omnimail"}
	case "", "manual", "custom":
		return Route{Source: "custom", Delivery: "manual"}
	default:
		return Route{}
	}
}

func New(cfg Config) (Provider, error) {
	route := MailRoute(cfg.Provider)
	switch route.Delivery {
	case "gmail":
		return NewGmailProvider(cfg)
	case "icloud_relay":
		return NewICloudRelayProvider(cfg)
	case "manual":
		return &ManualProvider{}, nil
	case "omnimail":
		if !cfg.OmniMailConfigured() {
			return nil, errors.New("请配置 OmniMail 服务地址，并提供 API Key 或登录邮箱和密码")
		}
		return NewOmniMailProvider(cfg, route.Source), nil
	default:
		return nil, ErrUnsupported
	}
}

type ManualProvider struct{}

func (m *ManualProvider) Name() string          { return "manual" }
func (m *ManualProvider) SupportsAutoOTP() bool { return false }
func (m *ManualProvider) Close() error          { return nil }
func (m *ManualProvider) Prepare(ctx context.Context, email, mailbox, usedFor string) (Prepared, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return Prepared{}, errors.New("manual email provider requires email")
	}
	if mailbox == "" {
		mailbox = email
	}
	return Prepared{Email: email, Mailbox: strings.TrimSpace(mailbox)}, nil
}
func (m *ManualProvider) Baseline(ctx context.Context, email, mailbox string) (map[string]struct{}, error) {
	return map[string]struct{}{}, nil
}
func (m *ManualProvider) WaitOTP(ctx context.Context, email, mailbox string, baseline map[string]struct{}, since time.Time, timeout, pollInterval time.Duration, senderContains, subjectContains string) (string, map[string]any, error) {
	return "", nil, errors.New("manual email provider requires OTP input")
}

// Muse OTP polling must not submit unrelated six-digit numbers (e.g. orders).
var otpIntent = regexp.MustCompile(`(?i)\b(?:code|otp|passcode)\b|验证码|驗證碼|認証コード|確認コード`)

func museMail(sender, subject, preview string, forwarded bool) bool {
	from, err := mail.ParseAddress(sender)
	if err != nil {
		return false
	}
	_, domain, ok := strings.Cut(strings.ToLower(from.Address), "@")
	if !ok {
		return false
	}
	trusted := false
	for _, suffix := range []string{"muse.ai", "meta.com", "facebookmail.com", "metamail.com", "account.meta.com"} {
		if domain == suffix || strings.HasSuffix(domain, "."+suffix) {
			trusted = true
			break
		}
	}
	// Apple's relay may rewrite From; require a branded subject as well as
	// the original private alias match performed by OmniMail.
	if forwarded && (domain == "icloud.com" || strings.HasSuffix(domain, ".icloud.com")) {
		branded := strings.ToLower(subject + " " + from.Name)
		trusted = strings.Contains(branded, "meta") || strings.Contains(branded, "muse")
	}
	if !trusted {
		return false
	}
	if otpIntent.MatchString(subject + " " + preview) {
		return true
	}
	// Some Meta/Muse mails have an empty preview or a localized subject
	// without one of the keywords. A trusted sender plus an actual 6-digit
	// code is still safe to treat as an OTP candidate.
	return extractOTP(subject, preview) != ""
}

var ErrAuthorization = errors.New("邮箱授权失效")
