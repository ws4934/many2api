package account

import (
	"context"
	"errors"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
)

// GetCredentialState returns the encrypted credential plus its decrypted
// provider state (used by registration/rebind flows).
func (s *Service) GetCredentialState(ctx context.Context, id uint64) (accountdomain.Credential, map[string]string, error) {
	value, err := s.accounts.Get(ctx, id)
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
