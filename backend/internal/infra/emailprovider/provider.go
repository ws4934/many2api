// Package emailprovider abstracts email channels used by account registration.
package emailprovider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/repository"
)

type Prepared struct {
	Email   string
	Mailbox string
	Meta    map[string]any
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

var ErrUnsupported = errors.New("email provider unsupported")

type Config struct {
	// Provider is manual, omnimail (domain mailbox) or icloud (privacy aliases).
	Provider         string
	OmniMailBaseURL  string
	OmniMailEmail    string
	OmniMailPassword string
	OmniMailDomain   string
	ICloudForward    string
	ICloudAccountID  string
	Pool             repository.EmailPoolRepository
}

func New(cfg Config) (Provider, error) {
	name := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if name == "" {
		name = "manual"
	}
	switch name {
	case "manual", "gmail", "custom":
		return &ManualProvider{}, nil
	case "omnimail", "icloud", "private":
		if strings.TrimSpace(cfg.OmniMailBaseURL) == "" || strings.TrimSpace(cfg.OmniMailEmail) == "" || cfg.OmniMailPassword == "" {
			return nil, fmt.Errorf("OmniMail provider requires omnimail api base, email and password")
		}
		mode := "domain"
		if name == "icloud" || name == "private" {
			mode = "icloud"
		}
		return NewOmniMailProvider(cfg, mode), nil
	case "tempmail":
		return nil, fmt.Errorf("%w: tempmail channel is not enabled in this build", ErrUnsupported)
	default:
		return nil, fmt.Errorf("unknown email provider %q", name)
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
