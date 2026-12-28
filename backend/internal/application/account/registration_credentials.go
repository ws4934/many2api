package account

import (
	"context"
	"errors"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
)

// GetCredentialState returns the encrypted credential plus its decrypted
// provider state (used by registration/rebind flows).
func (s *Service) GetCredentialState(ctx context.Context, id uint64) (accountdomain.Credential, map[string]string, error) {
	get := s.accounts.Get
	if reader, ok := s.accounts.(interface {
		GetRegistrationCredential(context.Context, uint64) (accountdomain.Credential, error)
	}); ok {
		get = reader.GetRegistrationCredential
	}
	value, err := get(ctx, id)
	if err != nil {
		return accountdomain.Credential{}, nil, mapRepositoryError(err)
	}
	state, err := s.decryptCredentialState(value.EncryptedState)
	if err != nil {
		return accountdomain.Credential{}, nil, err
	}
	return value, state, nil
}

// UpdateRegisteredEmailAndState updates the account's email and encrypted
// provider state in place, preserving all quota/history rows of the account.
func (s *Service) UpdateRegisteredEmailAndState(ctx context.Context, expected accountdomain.Credential, email string, state map[string]string) error {
	encrypted, err := s.encryptCredentialState(state)
	if err != nil {
		return err
	}
	updater, ok := s.accounts.(interface {
		UpdateEmailAndCredentialState(ctx context.Context, expected accountdomain.Credential, email, encryptedState string) error
	})
	if !ok {
		return errors.New("当前账号存储不支持更新注册邮箱")
	}
	if err := updater.UpdateEmailAndCredentialState(ctx, expected, email, encrypted); err != nil {
		return err
	}
	s.WakeCredentialRefresh()
	return nil
}

// UpdateLoggedInCredential replaces the stored cookie/session tokens and
// provider state for an existing account after a successful re-login.
func (s *Service) UpdateLoggedInCredential(ctx context.Context, expected accountdomain.Credential, accessToken, refreshToken string, expiresAt time.Time, state map[string]string, review *accountdomain.MuseLoginReview) error {
	accessEncrypted, err := s.cipher.Encrypt(accessToken)
	if err != nil {
		return err
	}
	refreshEncrypted, err := s.cipher.Encrypt(refreshToken)
	if err != nil {
		return err
	}
	stateEncrypted, err := s.encryptCredentialState(state)
	if err != nil {
		return err
	}
	updater, ok := s.accounts.(interface {
		CommitMuseLogin(ctx context.Context, expected accountdomain.Credential, email, encryptedAccess, encryptedRefresh string, expiresAt time.Time, encryptedState string, review *accountdomain.MuseLoginReview) error
	})
	if !ok {
		return errors.New("当前账号存储不支持更新登录凭据")
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), credentialStateWriteTimeout)
	defer cancel()
	if err := updater.CommitMuseLogin(saveCtx, expected, state["bound_email"], accessEncrypted, refreshEncrypted, expiresAt, stateEncrypted, review); err != nil {
		return err
	}
	s.WakeCredentialRefresh()
	return nil
}

// CommitRebind moves mailbox ownership in the same transaction as the account.
func (s *Service) CommitRebind(ctx context.Context, expected accountdomain.Credential, oldEmail, newEmail string, state map[string]string, owner string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), credentialStateWriteTimeout)
	defer cancel()
	encrypted, err := s.encryptCredentialState(state)
	if err != nil {
		return err
	}
	updater, ok := s.accounts.(interface {
		CommitRebind(context.Context, accountdomain.Credential, string, string, string, string) error
	})
	if !ok {
		return errors.New("当前存储不支持邮箱换绑")
	}
	if err := updater.CommitRebind(ctx, expected, oldEmail, newEmail, encrypted, owner); err != nil {
		return err
	}
	s.WakeCredentialRefresh()
	return nil
}

// CommitMuseBinding seals both rotated credential copies before the database
// transaction. Nothing is published if encryption or the compare-and-swap fails.
func (s *Service) CommitMuseBinding(ctx context.Context, expected accountdomain.Credential, commit accountdomain.MuseBindingCommit, state map[string]string, jar string) error {
	updater, ok := s.accounts.(interface {
		CommitMuseBinding(context.Context, accountdomain.Credential, accountdomain.MuseBindingCommit) error
	})
	if !ok || jar == "" {
		return errors.New("无法保存换绑会话")
	}
	var err error
	if commit.EncryptedState, err = s.encryptCredentialState(state); err != nil {
		return err
	}
	if commit.EncryptedPrimary, err = s.cipher.Encrypt(jar); err != nil {
		return err
	}
	if commit.EncryptedRefresh, err = s.cipher.Encrypt(jar); err != nil {
		return err
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), credentialStateWriteTimeout)
	defer cancel()
	if err := updater.CommitMuseBinding(saveCtx, expected, commit); err != nil {
		return err
	}
	s.WakeCredentialRefresh()
	return nil
}
