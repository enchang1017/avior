package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/enchang1017/avior/backend/internal/platform/identity"
	"github.com/enchang1017/avior/backend/internal/platform/oidc"
)

// ErrIAPNotConfigured reports IAP sign-in asked of a deployment whose
// AVIOR_AUTH_MODE is not iap.
var ErrIAPNotConfigured = errors.New("auth: identity-aware proxy authentication is not configured")

// IAPPublicKeysURL is where Google publishes the keys IAP signs assertions
// with, as a JSON Web Key Set.
const IAPPublicKeysURL = "https://www.gstatic.com/iap/verify/public_key-jwk"

// IAPKeySource is the third-party boundary for IAP's signing keys (ADR-0002
// R4). force bypasses any cache, for an assertion naming a key not yet seen.
type IAPKeySource interface {
	Keys(ctx context.Context, force bool) (oidc.JWKS, error)
}

// iapForcedRefreshInterval bounds how often an unknown key id may send the
// gateway back to Google. Without it, every request naming an invented kid is
// an outbound fetch, which anybody who reaches the gateway can drive.
const iapForcedRefreshInterval = time.Minute

// HTTPIAPKeys fetches and caches IAP's published keys.
//
// One fetch is in flight at a time; a caller that waited on it uses what it
// fetched. A forced refresh, for a key id not yet seen, happens at most once
// per iapForcedRefreshInterval.
type HTTPIAPKeys struct {
	url    string
	client *http.Client
	now    func() time.Time

	fetching sync.Mutex

	mu         sync.RWMutex
	keys       oidc.JWKS
	until      time.Time
	lastForced time.Time
}

// NewHTTPIAPKeys returns a key source reading url, IAPPublicKeysURL when empty.
func NewHTTPIAPKeys(url string, timeout time.Duration) *HTTPIAPKeys {
	if strings.TrimSpace(url) == "" {
		url = IAPPublicKeysURL
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &HTTPIAPKeys{url: url, client: &http.Client{Timeout: timeout}, now: time.Now}
}

// Keys implements [IAPKeySource].
func (k *HTTPIAPKeys) Keys(ctx context.Context, force bool) (oidc.JWKS, error) {
	if keys, ok := k.cached(force); ok {
		return keys, nil
	}
	k.fetching.Lock()
	defer k.fetching.Unlock()
	// Whoever held the lock may have fetched what this caller needs.
	if keys, ok := k.cached(force); ok {
		return keys, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return oidc.JWKS{}, fmt.Errorf("build iap key request: %w", err)
	}
	var keys oidc.JWKS
	if err := fetchJSON(k.client, req, &keys); err != nil {
		return oidc.JWKS{}, fmt.Errorf("fetch iap keys: %w", err)
	}
	if len(keys.Keys) == 0 {
		return oidc.JWKS{}, errors.New("iap key set contains no keys")
	}
	now := k.now()
	k.mu.Lock()
	k.keys = keys
	k.until = now.Add(googleCacheTTL)
	if force {
		k.lastForced = now
	}
	k.mu.Unlock()
	return keys, nil
}

// cached answers from the cache when it may: an unforced read needs keys
// still fresh, a forced one is refused a fetch while the last forced refresh
// is recent and gets what is held instead.
func (k *HTTPIAPKeys) cached(force bool) (oidc.JWKS, bool) {
	now := k.now()
	k.mu.RLock()
	defer k.mu.RUnlock()
	if len(k.keys.Keys) == 0 {
		return oidc.JWKS{}, false
	}
	if force {
		return k.keys, !k.lastForced.IsZero() && now.Sub(k.lastForced) < iapForcedRefreshInterval
	}
	return k.keys, now.Before(k.until)
}

// IAPConfig holds what [NewIAPAuthenticator] needs.
type IAPConfig struct {
	// Audience is the backend service IAP mints assertions for. Required.
	Audience       string
	AllowedDomains []string
	DefaultRoles   []string
	Logger         *slog.Logger
}

// IAPAuthenticator turns an Identity-Aware Proxy assertion into an Avior
// account. FEAT-078. It keeps ADR 0006's split: IAP says who the operator is,
// Avior's own tables say what they may do. No Google group is read.
type IAPAuthenticator struct {
	keys           IAPKeySource
	repo           Repository
	audience       string
	allowedDomains []string
	defaultRoles   []string
	logger         *slog.Logger
}

// NewIAPAuthenticator validates cfg. An empty audience is refused: without it
// an assertion minted for any IAP-protected service could sign in here.
func NewIAPAuthenticator(keys IAPKeySource, repo Repository, cfg IAPConfig) (*IAPAuthenticator, error) {
	if keys == nil {
		return nil, errors.New("auth: iap key source is required")
	}
	if repo == nil {
		return nil, errors.New("auth: repository is required")
	}
	if strings.TrimSpace(cfg.Audience) == "" {
		return nil, errors.New("auth: AVIOR_IAP_AUDIENCE is required")
	}
	for _, role := range cfg.DefaultRoles {
		if !identity.Assignable(identity.Role(role)) {
			return nil, fmt.Errorf(
				"auth: AVIOR_IAP_DEFAULT_ROLE names %q, which is not a role this build grants", role)
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &IAPAuthenticator{
		keys:           keys,
		repo:           repo,
		audience:       strings.TrimSpace(cfg.Audience),
		allowedDomains: cfg.AllowedDomains,
		defaultRoles:   cfg.DefaultRoles,
		logger:         logger,
	}, nil
}

// verify checks the assertion's signature and claims, refreshing the keys
// once when it names a key not yet cached. A refused assertion is
// ErrInvalidCredentials; a key source that cannot be reached is an internal
// fault and is returned wrapped.
func (a *IAPAuthenticator) verify(ctx context.Context, assertion string, now time.Time) (oidc.VerifiedIdentity, error) {
	opts := oidc.IAPVerifyOptions{Audience: a.audience, AllowedDomains: a.allowedDomains, Now: now}
	keys, err := a.keys.Keys(ctx, false)
	if err != nil {
		return oidc.VerifiedIdentity{}, err
	}
	ident, err := oidc.VerifyIAPAssertion(assertion, keys, opts)
	if errors.Is(err, oidc.ErrUnknownKeyID) {
		keys, err = a.keys.Keys(ctx, true)
		if err != nil {
			return oidc.VerifiedIdentity{}, err
		}
		ident, err = oidc.VerifyIAPAssertion(assertion, keys, opts)
	}
	if errors.Is(err, oidc.ErrInvalidToken) || errors.Is(err, oidc.ErrUnknownKeyID) {
		a.logger.WarnContext(ctx, "iap assertion refused")
		return oidc.VerifiedIdentity{}, ErrInvalidCredentials
	}
	if err != nil {
		return oidc.VerifiedIdentity{}, fmt.Errorf("verify iap assertion: %w", err)
	}
	return ident, nil
}

// UseIAP attaches Identity-Aware Proxy sign-in to the auth service.
func (s *Service) UseIAP(authenticator *IAPAuthenticator) {
	s.iap = authenticator
}

// IAPConfigured reports whether Identity-Aware Proxy sign-in is wired.
func (s *Service) IAPConfigured() bool {
	return s.iap != nil
}

// ResolveIAP decides who is calling on a request that arrived through
// Identity-Aware Proxy, given the session cookie it carried (possibly empty)
// and the assertion IAP attached (possibly empty).
//
// A session is honoured when it belongs to a declared account — the
// break-glass path, which must keep working when IAP itself is what broke —
// or when it is bound to the very identity the assertion vouches for.
// Otherwise a valid assertion identifies the caller for this request, and,
// when openSession is set, opens a session returned so the caller can set its
// cookie. Anything else is ErrInvalidCredentials. The unsigned
// x-goog-authenticated-user-email header is never consulted.
//
// openSession is the transport's to decide: opening a session on every
// request without a cookie would record a sign-in for each call a script
// makes and for each of a page's parallel first requests.
func (s *Service) ResolveIAP(
	ctx context.Context, token, assertion string, openSession bool,
) (identity.Caller, *identity.Session, error) {
	if s.iap == nil {
		return identity.Caller{}, nil, ErrIAPNotConfigured
	}
	stored, err := s.findSession(ctx, token)
	if err != nil {
		return identity.Caller{}, nil, err
	}
	if stored != nil && stored.Declared {
		caller, err := s.callerOf(ctx, stored.UserID, stored.Username)
		return caller, nil, err
	}
	if strings.TrimSpace(assertion) == "" {
		return identity.Caller{}, nil, ErrInvalidCredentials
	}

	ident, err := s.iap.verify(ctx, assertion, s.now())
	if err != nil {
		return identity.Caller{}, nil, err
	}
	if stored != nil && stored.OIDCIssuer == ident.Issuer && stored.OIDCSubject == ident.Subject {
		caller, err := s.callerOf(ctx, stored.UserID, stored.Username)
		return caller, nil, err
	}

	account, err := resolveOIDCAccount(ctx, s.iap.repo, s.iap.defaultRoles, ident)
	if err != nil {
		return identity.Caller{}, nil, err
	}
	if !openSession {
		caller, err := s.callerOf(ctx, account.ID, account.Username)
		return caller, nil, err
	}
	session, err := s.open(ctx, account, SignInIAP)
	if err != nil {
		return identity.Caller{}, nil, err
	}
	return session.Caller, session, nil
}

// findSession returns the live session token names, or nil when there is
// none. A store that cannot answer is an error, not an absent session: read
// as absent it would refuse a break-glass administrator with nothing logged.
func (s *Service) findSession(ctx context.Context, token string) (*StoredSession, error) {
	if token == "" {
		return nil, nil
	}
	found, err := s.repo.FindSession(ctx, hashToken(token))
	if errors.Is(err, ErrSessionNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find session: %w", err)
	}
	return &found, nil
}
