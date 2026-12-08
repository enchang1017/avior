package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/enchang1017/avior/backend/internal/platform/identity"
	"github.com/enchang1017/avior/backend/internal/platform/oidc"
)

const googleServiceAccountDomain = ".gserviceaccount.com"

// resolveOIDCAccount finds, binds or provisions the Avior account for a
// verified OpenID Connect identity. Google Workspace sign-in (FEAT-077) and
// Identity-Aware Proxy sign-in (FEAT-078) share it, so the binding rules —
// subject first, one-time email linking, refusal of declared, disabled,
// service and TOTP-enrolled accounts — are stated once.
func resolveOIDCAccount(
	ctx context.Context, repo Repository, defaultRoles []string, ident oidc.VerifiedIdentity,
) (Account, error) {
	username := strings.ToLower(strings.TrimSpace(ident.Email))
	issuer := strings.TrimSpace(ident.Issuer)
	subject := strings.TrimSpace(ident.Subject)
	if username == "" || issuer == "" || subject == "" || identity.IsServiceAccountName(username) {
		return Account{}, ErrInvalidCredentials
	}
	// A Google Cloud service account is nobody's person (FEAT-063). IAP admits
	// one when its policy grants it access, and an operator account made for
	// it would hold the default roles with no human behind them.
	if strings.HasSuffix(username, googleServiceAccountDomain) {
		return Account{}, ErrInvalidCredentials
	}

	account, err := repo.FindAccountByOIDC(ctx, issuer, subject)
	if err == nil {
		return checkOIDCAccountEligible(account, issuer, subject)
	}
	if !errors.Is(err, ErrAccountNotFound) {
		return Account{}, fmt.Errorf("lookup oidc account: %w", err)
	}

	return bindOrProvisionOIDCAccount(ctx, repo, defaultRoles, username, issuer, subject)
}

func bindOrProvisionOIDCAccount(
	ctx context.Context, repo Repository, defaultRoles []string, username, issuer, subject string,
) (Account, error) {
	existing, err := repo.FindAccount(ctx, username)
	if err == nil {
		// Refuse declared, disabled, service, legacy TOTP-enrolled accounts, or
		// accounts already bound to a different subject (reassigned email).
		if existing.Declared || existing.Disabled || existing.Service || existing.TOTPSecret != "" {
			return Account{}, ErrInvalidCredentials
		}
		if existing.OIDCIssuer != "" || existing.OIDCSubject != "" {
			return Account{}, ErrInvalidCredentials
		}
		bound, bindErr := repo.BindOIDCIdentity(ctx, existing.ID, issuer, subject)
		if errors.Is(bindErr, ErrAccountNotFound) {
			return Account{}, ErrInvalidCredentials
		}
		if bindErr != nil {
			return Account{}, fmt.Errorf("bind oidc account: %w", bindErr)
		}
		return checkOIDCAccountEligible(bound, issuer, subject)
	}
	if !errors.Is(err, ErrAccountNotFound) {
		return Account{}, fmt.Errorf("lookup account by email: %w", err)
	}

	provisioned, err := repo.ProvisionOIDCAccount(ctx, username, issuer, subject, defaultRoles)
	if errors.Is(err, ErrAccountNotFound) {
		return Account{}, ErrInvalidCredentials
	}
	if err != nil {
		return Account{}, fmt.Errorf("provision oidc account: %w", err)
	}
	return checkOIDCAccountEligible(provisioned, issuer, subject)
}

// checkOIDCAccountEligible enforces ADR 0006, FEAT-056, FEAT-063, and
// FEAT-077 invariants on any account returned for an OpenID Connect sign-in:
// declared accounts authenticate locally, service accounts never sign in,
// accounts with legacy Avior TOTP secrets fail closed until migrated, and the
// persisted (issuer, subject) pair must match the verified identity.
func checkOIDCAccountEligible(account Account, issuer, subject string) (Account, error) {
	if account.Declared || account.Disabled || account.Service || account.TOTPSecret != "" {
		return Account{}, ErrInvalidCredentials
	}
	if account.OIDCIssuer != issuer || account.OIDCSubject != subject {
		return Account{}, ErrInvalidCredentials
	}
	return account, nil
}
