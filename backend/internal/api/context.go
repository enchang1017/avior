package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/enchang1017/avior/backend/internal/feature/auth"
	"github.com/enchang1017/avior/backend/internal/platform/identity"
)

type contextKey int

const (
	callerKey contextKey = iota
	tokenKey
)

// CallerFrom returns the authenticated caller, if the request carried a valid
// session. Handlers must check the second return value: treating a missing
// caller as an anonymous one would run statements with no identity and no
// permission set.
func CallerFrom(ctx context.Context) (identity.Caller, bool) {
	caller, ok := ctx.Value(callerKey).(identity.Caller)
	return caller, ok
}

// TokenFrom returns the raw session token the request carried.
func TokenFrom(ctx context.Context) (string, bool) {
	token, ok := ctx.Value(tokenKey).(string)
	return token, ok
}

// SessionResolver turns a session token into the caller it belongs to.
type SessionResolver interface {
	Resolve(ctx context.Context, token string) (identity.Caller, error)
}

// PublicPaths are the endpoints reachable without a session. Everything else
// requires one. The list is closed rather than open: a new endpoint is private
// until someone deliberately adds it here.
var PublicPaths = map[string]bool{
	"/api/v1/health":               true,
	"/api/v1/auth/methods":         true,
	"/api/v1/auth/login":           true,
	"/api/v1/auth/google/start":    true,
	"/api/v1/auth/google/callback": true,
}

// currentUserPath is where the console starts: GET /auth/me.
const currentUserPath = "/api/v1/auth/me"

// IAPJWTHeader is the header Identity-Aware Proxy signs the operator's
// identity into. FEAT-078.
const IAPJWTHeader = "X-Goog-Iap-Jwt-Assertion"

// IAPResolver is a SessionResolver that can also stand behind Identity-Aware
// Proxy. When IAPConfigured reports true, Authenticate hands every request to
// ResolveIAP instead of resolving the cookie alone.
type IAPResolver interface {
	IAPConfigured() bool
	ResolveIAP(ctx context.Context, token, assertion string, openSession bool) (identity.Caller, *identity.Session, error)
}

// AuthenticateOption adjusts Authenticate.
type AuthenticateOption func(*authenticateOptions)

type authenticateOptions struct {
	secure bool
	log    *slog.Logger
}

// WithSecureCookies says whether a session cookie Authenticate issues is
// marked Secure. It is on unless turned off, for the same reason
// Defaults.SecureCookies is.
func WithSecureCookies(secure bool) AuthenticateOption {
	return func(o *authenticateOptions) { o.secure = secure }
}

// WithAuthLogger is where Authenticate records a sign-in that failed for a
// reason other than the credential.
func WithAuthLogger(log *slog.Logger) AuthenticateOption {
	return func(o *authenticateOptions) { o.log = log }
}

// Authenticate resolves the session cookie and attaches the caller to the
// request context. It does not reject unauthenticated requests: handlers decide,
// so that an endpoint can serve both cases if it ever needs to.
//
// Behind Identity-Aware Proxy it also signs the operator in from IAP's
// assertion and sets the session cookie on the response, so the person IAP
// let through never meets a second sign-in.
func Authenticate(resolver SessionResolver, options ...AuthenticateOption) func(http.Handler) http.Handler {
	opts := authenticateOptions{secure: true}
	for _, option := range options {
		option(&opts)
	}
	if opts.log == nil {
		opts.log = slog.New(slog.DiscardHandler)
	}
	var iap IAPResolver
	if candidate, ok := resolver.(IAPResolver); ok {
		iap = candidate
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if PublicPaths[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}
			if iap != nil && iap.IAPConfigured() {
				authenticateIAP(iap, opts, next, w, r)
				return
			}
			cookie, err := r.Cookie(SessionCookieName)
			if err != nil || cookie.Value == "" {
				next.ServeHTTP(w, r)
				return
			}
			caller, err := resolver.Resolve(r.Context(), cookie.Value)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r.WithContext(withCaller(r.Context(), caller, cookie.Value)))
		})
	}
}

func authenticateIAP(
	iap IAPResolver, opts authenticateOptions, next http.Handler, w http.ResponseWriter, r *http.Request,
) {
	token := ""
	if cookie, err := r.Cookie(SessionCookieName); err == nil {
		token = cookie.Value
	}
	// A machine caller presenting an API token is the token's owner, not
	// whoever IAP admitted, so the token middleware decides.
	if token == "" && bearerToken(r) != "" {
		next.ServeHTTP(w, r)
		return
	}
	// The console asks who it is signed in as when it starts, and that is the
	// moment a person signs in. Every other request is identified by its
	// assertion alone.
	openSession := r.Method == http.MethodGet && r.URL.Path == currentUserPath
	caller, session, err := iap.ResolveIAP(r.Context(), token, r.Header.Get(IAPJWTHeader), openSession)
	if err != nil {
		if !errors.Is(err, auth.ErrInvalidCredentials) {
			// Neither the assertion nor its claims are logged: the error says
			// which step failed, and that is enough to act on.
			opts.log.ErrorContext(r.Context(), "identity-aware proxy sign-in failed", "error", err.Error())
			http.Error(w, `{"code":"internal","message":"Something went wrong here. It has been logged."}`,
				http.StatusInternalServerError)
			return
		}
		next.ServeHTTP(w, r)
		return
	}
	if session != nil {
		token = session.Token
		http.SetCookie(w, &http.Cookie{
			Name:     SessionCookieName,
			Value:    session.Token,
			Path:     "/",
			Expires:  session.ExpiresAt,
			HttpOnly: true,
			Secure:   opts.secure,
			SameSite: http.SameSiteStrictMode,
		})
	}
	next.ServeHTTP(w, r.WithContext(withCaller(r.Context(), caller, token)))
}

func withCaller(ctx context.Context, caller identity.Caller, token string) context.Context {
	ctx = context.WithValue(ctx, callerKey, caller)
	return context.WithValue(ctx, tokenKey, token)
}
