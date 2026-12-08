//go:build acceptance

package acceptance

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/enchang1017/avior/backend/internal/api"
	"github.com/enchang1017/avior/backend/internal/feature/auth"
	writefeature "github.com/enchang1017/avior/backend/internal/feature/write"
	"github.com/enchang1017/avior/backend/internal/gen"
	"github.com/enchang1017/avior/backend/internal/platform/oidc"
	"github.com/enchang1017/avior/backend/internal/sqlguard"
)

const iapTestAudience = "/projects/123456789/global/backendServices/987654321"

// FEAT-078, sign-in from the Google Cloud Identity-Aware Proxy assertion.
//
// Only IAP's published key set is stood up locally, because Google is the
// third-party boundary (ADR-0002 R4). Everything inside Avior runs for real:
// ES256 verification, account binding and provisioning, the sign-in record,
// the session cookie and the HTTP contract.
func TestIAPAuthFeature(t *testing.T) {
	limits := sqlguard.Limits{MaxSubtreeCost: 1000, MaxEstimatedRows: 1_000_000}

	t.Run("valid assertion signs the operator in without a second sign-in and records iap", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer", "update_approver"})
		email, googleID := iapOperator(t)

		status, payload := h.get(&http.Client{}, "/auth/methods")
		if status != http.StatusOK {
			t.Fatalf("methods: %d %s", status, payload)
		}
		var methods gen.AuthMethods
		h.decode(payload, &methods)
		if methods.Mode != gen.Iap || methods.Google || !methods.Password {
			t.Fatalf("unexpected methods: %+v", methods)
		}

		client := iapClient(t)
		assertion := idp.assertion(t, idp.claims(strings.ToUpper(email), googleID))
		resp := iapRequest(t, h, client, "/auth/me", assertion)
		if resp.status != http.StatusOK {
			t.Fatalf("/auth/me with an iap assertion: %d %s", resp.status, resp.body)
		}
		var caller gen.CurrentUser
		h.decode(resp.body, &caller)
		if caller.Username != email {
			t.Errorf("username = %q, want %q", caller.Username, email)
		}
		if !strings.Contains(string(resp.body), "developer") || !strings.Contains(string(resp.body), "update_approver") {
			t.Errorf("missing provisioned roles: %s", resp.body)
		}
		if resp.session == nil || !resp.session.HttpOnly || resp.session.SameSite != http.SameSiteStrictMode {
			t.Fatalf("expected an HttpOnly SameSite=Strict session cookie, got %+v", resp.session)
		}

		id := operatorID(t, email)
		issuer, subject := oidcBinding(t, id)
		if issuer != oidc.GoogleAccountsIssuer || subject != googleID {
			t.Errorf("binding = (%q, %q), want (%q, %q)", issuer, subject, oidc.GoogleAccountsIssuer, googleID)
		}
		if methods := signInMethods(t, id); len(methods) != 1 || methods[0] != auth.SignInIAP {
			t.Fatalf("sign-ins = %v, want one iap", methods)
		}

		// The cookie and a fresh assertion for the same person reuse the
		// session: no second sign-in, no second provision.
		again := iapRequest(t, h, client, "/auth/me", idp.assertion(t, idp.claims(email, googleID)))
		if again.status != http.StatusOK || again.session != nil {
			t.Fatalf("second request: %d, new cookie %+v", again.status, again.session)
		}
		if methods := signInMethods(t, id); len(methods) != 1 {
			t.Errorf("sign-ins after reuse = %v, want one", methods)
		}
		if changes := oidcAccountChanges(t, id); len(changes) != 2 {
			t.Errorf("%d account changes, want one provision row per default role: %v", len(changes), changes)
		}

		// A request without a cookie anywhere but the console's start, as a
		// script or a page's parallel first requests send, is answered as the
		// operator without opening a session or recording a sign-in.
		cookieless := iapRequest(t, h, &http.Client{}, "/audit/mine", idp.assertion(t, idp.claims(email, googleID)))
		if cookieless.status != http.StatusOK || cookieless.session != nil {
			t.Fatalf("cookieless request: %d, cookie %+v; want 200 and no cookie", cookieless.status, cookieless.session)
		}
		if methods := signInMethods(t, id); len(methods) != 1 {
			t.Errorf("sign-ins after a cookieless request = %v, want one", methods)
		}
	})

	t.Run("empty default role provisions the account with no permissions", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, nil)
		email, googleID := iapOperator(t)
		client := iapClient(t)
		assertion := idp.assertion(t, idp.claims(email, googleID))

		resp := iapRequest(t, h, client, "/auth/me", assertion)
		if resp.status != http.StatusOK {
			t.Fatalf("/auth/me: %d %s", resp.status, resp.body)
		}
		if strings.Contains(string(resp.body), "developer") {
			t.Errorf("unexpected default role: %s", resp.body)
		}
		if reached := iapRequest(t, h, client, "/audit/mine", assertion); reached.status != http.StatusForbidden {
			t.Errorf("operator with no roles reached /audit/mine with %d", reached.status)
		}
	})

	t.Run("wrong audience, expired, bad signature, wrong issuer and no header are refused", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})
		email, googleID := iapOperator(t)
		valid := idp.claims(email, googleID)

		stranger, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate key: %v", err)
		}
		cases := map[string]string{
			"no assertion":   "",
			"wrong audience": idp.assertion(t, withClaim(valid, "aud", "/projects/1/global/backendServices/2")),
			"expired":        idp.assertion(t, withClaim(valid, "exp", time.Now().Add(-5*time.Minute).Unix())),
			"wrong issuer":   idp.assertion(t, withClaim(valid, "iss", "https://accounts.google.com")),
			"bad signature":  signIAP(t, stranger, idp.kid, valid),
			"not a jwt":      "garbage",
		}
		for name, assertion := range cases {
			t.Run(name, func(t *testing.T) {
				resp := iapRequest(t, h, iapClient(t), "/auth/me", assertion)
				if resp.status != http.StatusUnauthorized || resp.session != nil {
					t.Errorf("status = %d, cookie %+v; want 401 and no cookie", resp.status, resp.session)
				}
			})
		}
		if accountExists(t, email) {
			t.Errorf("a refused assertion provisioned %s", email)
		}
	})

	t.Run("unsigned iap identity headers without an assertion are refused", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})
		email, googleID := iapOperator(t)

		resp := iapRequest(t, h, iapClient(t), "/auth/me", "",
			"X-Goog-Authenticated-User-Email", "accounts.google.com:"+email,
			"X-Goog-Authenticated-User-Id", "accounts.google.com:"+googleID)
		if resp.status != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.status)
		}
		if accountExists(t, email) {
			t.Errorf("unsigned headers provisioned %s", email)
		}
	})

	t.Run("allowed domains refuse other hosted domains", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, []string{"example.com"}, []string{"developer"})
		outsider := "iap-outsider-" + uuid.New().String()[:8] + "@outside.org"

		resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(outsider, uniqueSubject("out-1"))))
		if resp.status != http.StatusUnauthorized {
			t.Errorf("outside domain status = %d, want 401", resp.status)
		}
		if accountExists(t, outsider) {
			t.Errorf("outside domain provisioned %s", outsider)
		}
		email, googleID := iapOperator(t)
		if ok := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(email, googleID))); ok.status != http.StatusOK {
			t.Errorf("allowed domain status = %d, want 200: %s", ok.status, ok.body)
		}
	})

	t.Run("disabled, svc-, google service, declared and totp accounts are refused while declared still signs in locally", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})

		disabled, disabledID := iapOperator(t)
		if first := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(disabled, disabledID))); first.status != http.StatusOK {
			t.Fatalf("first sign-in: %d", first.status)
		}
		disable(t, disabled)
		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(disabled, disabledID))); resp.status != http.StatusUnauthorized {
			t.Errorf("disabled account status = %d, want 401", resp.status)
		}

		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims("svc-bot@example.com", uniqueSubject("svc-1")))); resp.status != http.StatusUnauthorized {
			t.Errorf("svc- account status = %d, want 401", resp.status)
		}
		robot := "uptime-" + uuid.New().String()[:8] + "@my-project.iam.gserviceaccount.com"
		robotClaims := withClaim(idp.claims(robot, uniqueSubject("robot")), "sub", "accounts.google.com:"+uniqueSubject("robot"))
		delete(robotClaims, "hd")
		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, robotClaims)); resp.status != http.StatusUnauthorized {
			t.Errorf("google service account status = %d, want 401", resp.status)
		}
		if accountExists(t, robot) {
			t.Errorf("a google service account was provisioned as an operator")
		}

		totp := "iap-totp-" + uuid.New().String()[:8] + "@example.com"
		totpID := insertUnboundPerson(t, totp, "JBSWY3DPEHPK3PXP", "developer")
		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(totp, uniqueSubject("totp-1")))); resp.status != http.StatusUnauthorized {
			t.Errorf("totp account status = %d, want 401", resp.status)
		}
		if issuer, _ := oidcBinding(t, totpID); issuer != "" {
			t.Errorf("totp account was bound to %q", issuer)
		}

		declared := "declared-" + uuid.New().String()[:8] + "@example.com"
		declare(t, Declared{declared, "break-glass-secret", []string{"administrator"}})
		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(declared, uniqueSubject("dec-1")))); resp.status != http.StatusUnauthorized {
			t.Errorf("declared account via iap status = %d, want 401", resp.status)
		}

		breakGlass := iapClient(t)
		if status, payload := h.post(breakGlass, "/auth/login", map[string]string{
			"username": declared, "password": "break-glass-secret",
		}); status != http.StatusOK {
			t.Fatalf("declared local login: %d %s", status, payload)
		}
		// The break-glass session holds whether IAP sends nothing, sends an
		// assertion that no longer verifies, or vouches for somebody else.
		for name, assertion := range map[string]string{
			"no assertion":      "",
			"invalid assertion": idp.assertion(t, withClaim(idp.claims(declared, uniqueSubject("dec-1")), "aud", "/projects/1/global/backendServices/2")),
			"another person":    idp.assertion(t, idp.claims(disabled, disabledID)),
		} {
			resp := iapRequest(t, h, breakGlass, "/auth/me", assertion)
			var caller gen.CurrentUser
			if resp.status == http.StatusOK {
				h.decode(resp.body, &caller)
			}
			if resp.status != http.StatusOK || caller.Username != declared {
				t.Errorf("break-glass session with %s: %d as %q", name, resp.status, caller.Username)
			}
		}

		if status, _ := h.post(&http.Client{}, "/auth/login", map[string]string{
			"username": fixtureUsername, "password": fixturePassword,
		}); status != http.StatusUnauthorized {
			t.Errorf("non-declared password login in iap mode = %d, want 401", status)
		}
	})

	t.Run("a session is honoured only alongside an assertion for the same person", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})
		alice, aliceID := iapOperator(t)
		bob, bobID := iapOperator(t)
		client := iapClient(t)

		if first := iapRequest(t, h, client, "/auth/me", idp.assertion(t, idp.claims(alice, aliceID))); first.status != http.StatusOK {
			t.Fatalf("alice signs in: %d", first.status)
		}

		// IAP admits Bob in the same browser: he is Bob, not Alice.
		swapped := iapRequest(t, h, client, "/auth/me", idp.assertion(t, idp.claims(bob, bobID)))
		var caller gen.CurrentUser
		if swapped.status == http.StatusOK {
			h.decode(swapped.body, &caller)
		}
		if swapped.status != http.StatusOK || caller.Username != bob || swapped.session == nil {
			t.Fatalf("bob behind alice's cookie: %d as %q, cookie %+v", swapped.status, caller.Username, swapped.session)
		}

		// A request that did not come through IAP is refused even with a
		// session cookie.
		if bypass := iapRequest(t, h, client, "/auth/me", ""); bypass.status != http.StatusUnauthorized {
			t.Errorf("session without an assertion = %d, want 401", bypass.status)
		}
	})

	t.Run("subject binding links an unbound account once, follows google sign-in, and refuses a reassigned email", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})

		existing := "iap-existing-" + uuid.New().String()[:8] + "@example.com"
		existingID := insertUnboundPerson(t, existing, "", "release_approver")
		existingSubject := uniqueSubject("existing")
		assertion := idp.assertion(t, idp.claims(existing, existingSubject))
		for range 2 {
			if resp := iapRequest(t, h, iapClient(t), "/auth/me", assertion); resp.status != http.StatusOK ||
				!strings.Contains(string(resp.body), "release_approver") {
				t.Fatalf("existing account: %d %s", resp.status, resp.body)
			}
		}
		binds := 0
		for _, change := range oidcAccountChanges(t, existingID) {
			if change.action == "bind_oidc" {
				binds++
				if change.oidcIssuer != oidc.GoogleAccountsIssuer || change.oidcSubject != existingSubject {
					t.Errorf("bind recorded (%q, %q)", change.oidcIssuer, change.oidcSubject)
				}
			}
		}
		if binds != 1 {
			t.Errorf("%d bind_oidc rows, want 1", binds)
		}

		// An account bound through Google Workspace sign-in is the same
		// account under IAP: both carry Google's stable account id.
		googleBound, googleID := iapOperator(t)
		googleIDP := newFakeGoogleIDP(t)
		gh := googleHarness(t, limits, googleIDP, []string{"example.com"}, []string{"developer"})
		_, _ = completeGoogleSignIn(t, gh, googleIDP, "/", fakeGoogleAccount{
			subject: googleID, email: googleBound, emailVerified: true, hostedDomain: "example.com",
		})
		before := operatorID(t, googleBound)
		renamed := "renamed-" + googleBound
		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(renamed, googleID))); resp.status != http.StatusOK ||
			!strings.Contains(string(resp.body), googleBound) {
			t.Fatalf("google-bound account under iap: %d %s", resp.status, resp.body)
		}
		if after := operatorID(t, googleBound); after != before {
			t.Errorf("iap made a second account for a google-bound subject")
		}

		// The email now belongs to a different Google account.
		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(googleBound, uniqueSubject("someone-else")))); resp.status != http.StatusUnauthorized {
			t.Errorf("reassigned email status = %d, want 401", resp.status)
		}
	})

	t.Run("key rotation refreshes the key set once and succeeds", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})
		email, googleID := iapOperator(t)
		if first := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(email, googleID))); first.status != http.StatusOK {
			t.Fatalf("before rotation: %d", first.status)
		}
		fetchesBefore := idp.fetchCount()

		idp.rotate(t, "iap-rotated")
		if resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(email, googleID))); resp.status != http.StatusOK {
			t.Fatalf("after rotation: %d %s", resp.status, resp.body)
		}
		if got := idp.fetchCount() - fetchesBefore; got != 1 {
			t.Errorf("key set fetched %d times after rotation, want 1", got)
		}
	})

	t.Run("wiring refuses no audience, administrator and unknown default roles", func(t *testing.T) {
		keys := auth.NewHTTPIAPKeys("http://127.0.0.1:0", time.Second)
		cases := map[string]auth.IAPConfig{
			"no audience":           {Audience: " ", DefaultRoles: []string{"developer"}},
			"administrator default": {Audience: iapTestAudience, DefaultRoles: []string{"administrator"}},
			"unknown default":       {Audience: iapTestAudience, DefaultRoles: []string{"wizard"}},
		}
		for name, cfg := range cases {
			if _, err := auth.NewIAPAuthenticator(keys, shared.store, cfg); err == nil {
				t.Errorf("%s: wiring succeeded, want refusal", name)
			}
		}
	})

	t.Run("an unreachable key set is an internal failure, not a refusal", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})
		email, googleID := iapOperator(t)
		idp.failKeys(true)

		resp := iapRequest(t, h, iapClient(t), "/auth/me", idp.assertion(t, idp.claims(email, googleID)))
		if resp.status != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", resp.status)
		}
		if strings.Contains(string(resp.body), email) {
			t.Errorf("response disclosed the identity: %s", resp.body)
		}
		if accountExists(t, email) {
			t.Errorf("an unverified assertion provisioned %s", email)
		}
		if h.authLog.errorCount() == 0 {
			t.Errorf("the failure was not logged")
		}
		if logged := h.authLog.joinedErrors(); strings.Contains(logged, email) || strings.Contains(logged, googleID) {
			t.Errorf("the log disclosed the identity: %s", logged)
		}
	})

	t.Run("an api token through iap acts as its owner, not as the person iap admitted", func(t *testing.T) {
		idp := newFakeIAP(t)
		h := iapHarness(t, limits, idp, nil, []string{"developer"})
		owner, ownerID := iapOperator(t)
		other, otherID := iapOperator(t)

		ownerClient := iapClient(t)
		ownerAssertion := idp.assertion(t, idp.claims(owner, ownerID))
		minted := iapRequestBody(t, h, ownerClient, http.MethodPost, "/tokens", ownerAssertion,
			map[string]any{"name": "iap agent"})
		if minted.status != http.StatusCreated {
			t.Fatalf("mint: %d %s", minted.status, minted.body)
		}
		var token gen.CreatedToken
		h.decode(minted.body, &token)

		resp := iapRequest(t, h, &http.Client{}, "/auth/me", idp.assertion(t, idp.claims(other, otherID)),
			"Authorization", "Bearer "+token.Token)
		var caller gen.CurrentUser
		if resp.status == http.StatusOK {
			h.decode(resp.body, &caller)
		}
		if resp.status != http.StatusOK || caller.Username != owner || resp.session != nil {
			t.Errorf("token through iap: %d as %q, cookie %+v; want 200 as %q and no cookie",
				resp.status, caller.Username, resp.session, owner)
		}
	})
}

// fakeIAP serves the key set IAP signs with and signs assertions as IAP would.
type fakeIAP struct {
	t      *testing.T
	server *httptest.Server

	mu      sync.Mutex
	key     *ecdsa.PrivateKey
	kid     string
	fetches int
	failing bool
}

func newFakeIAP(t *testing.T) *fakeIAP {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate iap key: %v", err)
	}
	f := &fakeIAP{t: t, key: key, kid: "iap-initial"}
	f.server = httptest.NewServer(http.HandlerFunc(f.handleKeys))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeIAP) handleKeys(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetches++
	if f.failing {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	pad := func(v *big.Int) string {
		buf := make([]byte, 32)
		v.FillBytes(buf)
		return base64.RawURLEncoding.EncodeToString(buf)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(oidc.JWKS{Keys: []oidc.JWK{{
		KeyID: f.kid, KeyType: "EC", Algorithm: "ES256", Use: "sig", Curve: "P-256",
		X: pad(f.key.X), Y: pad(f.key.Y),
	}}})
}

func (f *fakeIAP) rotate(t *testing.T, kid string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate rotated key: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.key, f.kid = key, kid
}

func (f *fakeIAP) failKeys(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failing = fail
}

func (f *fakeIAP) fetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches
}

// claims are what IAP puts in an assertion for a Google account.
func (f *fakeIAP) claims(email, googleID string) map[string]any {
	now := time.Now()
	claims := map[string]any{
		"iss":   oidc.IAPIssuer,
		"aud":   iapTestAudience,
		"sub":   "accounts.google.com:" + googleID,
		"email": email,
		"iat":   now.Add(-10 * time.Second).Unix(),
		"exp":   now.Add(10 * time.Minute).Unix(),
	}
	if _, domain, ok := strings.Cut(strings.ToLower(email), "@"); ok {
		claims["hd"] = domain
	}
	return claims
}

func (f *fakeIAP) assertion(t *testing.T, claims map[string]any) string {
	t.Helper()
	f.mu.Lock()
	key, kid := f.key, f.kid
	f.mu.Unlock()
	return signIAP(t, key, kid, claims)
}

func signIAP(t *testing.T, key *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	encode := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal jwt segment: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	input := encode(map[string]string{"alg": "ES256", "typ": "JWT", "kid": kid}) + "." + encode(claims)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign iap assertion: %v", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// uniqueSubject keeps a Google account id from colliding with one a previous
// run left bound: the store keeps every binding.
func uniqueSubject(label string) string {
	return label + "-" + uuid.New().String()[:8]
}

func withClaim(in map[string]any, key string, value any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	out[key] = value
	return out
}

func iapHarness(
	t *testing.T, limits sqlguard.Limits, idp *fakeIAP, allowedDomains, defaultRoles []string,
) *harness {
	t.Helper()
	verifier, err := auth.NewDeclaredOnlyVerifierFor(auth.ModeIAP, shared.store)
	if err != nil {
		t.Fatalf("wire declared verifier: %v", err)
	}
	h := newHarnessWith(t, limits, verifier, writefeature.ApprovalRequired)
	authenticator, err := auth.NewIAPAuthenticator(
		auth.NewHTTPIAPKeys(idp.server.URL, 5*time.Second), shared.store, auth.IAPConfig{
			Audience:       iapTestAudience,
			AllowedDomains: allowedDomains,
			DefaultRoles:   defaultRoles,
		})
	if err != nil {
		t.Fatalf("wire iap authenticator: %v", err)
	}
	h.sessions.UseIAP(authenticator)
	return h
}

// iapOperator returns an email nobody holds and a Google account id for it,
// and takes the account away afterwards where the record allows it.
func iapOperator(t *testing.T) (string, string) {
	t.Helper()
	suffix := uuid.New().String()[:8]
	email := "iap-user-" + suffix + "@example.com"
	t.Cleanup(func() { cleanupUnrecordedUser(t, email) })
	return email, "1000" + suffix
}

func iapClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	return &http.Client{Timeout: 30 * time.Second, Jar: jar}
}

type iapResponse struct {
	status  int
	body    []byte
	session *http.Cookie
}

func iapRequest(t *testing.T, h *harness, client *http.Client, path, assertion string, headers ...string) iapResponse {
	t.Helper()
	return iapRequestBody(t, h, client, http.MethodGet, path, assertion, nil, headers...)
}

// iapRequestBody sends what IAP forwards: the request, plus the assertion
// header when IAP attached one.
func iapRequestBody(
	t *testing.T, h *harness, client *http.Client, method, path, assertion string, body any, headers ...string,
) iapResponse {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, h.server.URL+"/api/v1"+path, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if assertion != "" {
		req.Header.Set(api.IAPJWTHeader, assertion)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	out := iapResponse{status: resp.StatusCode, body: raw}
	for _, c := range resp.Cookies() {
		if c.Name == api.SessionCookieName {
			out.session = c
		}
	}
	return out
}

func oidcBinding(t *testing.T, id uuid.UUID) (string, string) {
	t.Helper()
	var issuer, subject string
	if err := shared.pool.QueryRow(context.Background(),
		`SELECT oidc_issuer, oidc_subject FROM app_user WHERE id = $1`, id).Scan(&issuer, &subject); err != nil {
		t.Fatalf("read binding of %s: %v", id, err)
	}
	return issuer, subject
}

func signInMethods(t *testing.T, id uuid.UUID) []string {
	t.Helper()
	rows, err := shared.pool.Query(context.Background(),
		`SELECT method FROM sign_in WHERE user_id = $1 ORDER BY signed_at, id`, id)
	if err != nil {
		t.Fatalf("read sign-ins of %s: %v", id, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var method string
		if err := rows.Scan(&method); err != nil {
			t.Fatalf("scan sign-in: %v", err)
		}
		out = append(out, method)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sign-ins: %v", err)
	}
	return out
}

func accountExists(t *testing.T, username string) bool {
	t.Helper()
	var exists bool
	if err := shared.pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM app_user WHERE lower(username) = lower($1))`, username).Scan(&exists); err != nil {
		t.Fatalf("look up %s: %v", username, err)
	}
	return exists
}
