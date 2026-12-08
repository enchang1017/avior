package oidc

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"testing"
	"time"
)

const testIAPAudience = "/projects/123456789/global/backendServices/987654321"

func TestVerifyIAPAssertion(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ec key: %v", err)
	}
	otherKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate second ec key: %v", err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	keys := JWKS{Keys: []JWK{ecJWK("iap-1", &ecKey.PublicKey), rsaJWK("rsa-1", &rsaKey.PublicKey)}}

	base := map[string]any{
		"iss":   IAPIssuer,
		"aud":   testIAPAudience,
		"sub":   "accounts.google.com:1122334455",
		"email": "Alice@Example.com",
		"hd":    "example.com",
		"iat":   now.Add(-30 * time.Second).Unix(),
		"exp":   now.Add(9 * time.Minute).Unix(),
	}
	opts := IAPVerifyOptions{Audience: testIAPAudience, Now: now}

	t.Run("google account maps to the google issuer and its stable id", func(t *testing.T) {
		got, err := VerifyIAPAssertion(signES256(t, ecKey, "iap-1", base), keys, opts)
		if err != nil {
			t.Fatalf("VerifyIAPAssertion: %v", err)
		}
		want := VerifiedIdentity{
			Issuer: GoogleAccountsIssuer, Subject: "1122334455",
			Email: "alice@example.com", HostedDomain: "example.com",
		}
		if got != want {
			t.Fatalf("identity = %+v, want %+v", got, want)
		}
	})

	t.Run("external identity keeps the iap issuer and its raw subject", func(t *testing.T) {
		claims := cloneMap(base)
		claims["sub"] = "securetoken.google.com/project/tenant:abc"
		delete(claims, "hd")
		got, err := VerifyIAPAssertion(signES256(t, ecKey, "iap-1", claims), keys, opts)
		if err != nil {
			t.Fatalf("VerifyIAPAssertion: %v", err)
		}
		if got.Issuer != IAPIssuer || got.Subject != "securetoken.google.com/project/tenant:abc" {
			t.Fatalf("identity = %+v", got)
		}
	})

	t.Run("allowed domain accepts a matching hosted domain", func(t *testing.T) {
		restricted := opts
		restricted.AllowedDomains = []string{"other.org", "Example.com"}
		if _, err := VerifyIAPAssertion(signES256(t, ecKey, "iap-1", base), keys, restricted); err != nil {
			t.Fatalf("VerifyIAPAssertion: %v", err)
		}
	})

	t.Run("unknown key id is reported so the caller can refresh keys", func(t *testing.T) {
		_, err := VerifyIAPAssertion(signES256(t, ecKey, "rotated", base), keys, opts)
		if !errors.Is(err, ErrUnknownKeyID) {
			t.Fatalf("error = %v, want ErrUnknownKeyID", err)
		}
	})

	refused := map[string]struct {
		token string
		opts  IAPVerifyOptions
	}{
		"malformed":            {token: "not-a-jwt", opts: opts},
		"wrong audience":       {token: signES256(t, ecKey, "iap-1", with(base, "aud", "/projects/1/global/backendServices/2")), opts: opts},
		"audience list":        {token: signES256(t, ecKey, "iap-1", with(base, "aud", []string{testIAPAudience, "other"})), opts: opts},
		"no audience expected": {token: signES256(t, ecKey, "iap-1", base), opts: IAPVerifyOptions{Now: now}},
		"wrong issuer":         {token: signES256(t, ecKey, "iap-1", with(base, "iss", "https://accounts.google.com")), opts: opts},
		"expired":              {token: signES256(t, ecKey, "iap-1", with(base, "exp", now.Add(-2*time.Minute).Unix())), opts: opts},
		"no expiry":            {token: signES256(t, ecKey, "iap-1", without(base, "exp")), opts: opts},
		"issued in the future": {token: signES256(t, ecKey, "iap-1", with(base, "iat", now.Add(5*time.Minute).Unix())), opts: opts},
		"no issued at":         {token: signES256(t, ecKey, "iap-1", without(base, "iat")), opts: opts},
		"no subject":           {token: signES256(t, ecKey, "iap-1", with(base, "sub", " ")), opts: opts},
		"empty google id":      {token: signES256(t, ecKey, "iap-1", with(base, "sub", "accounts.google.com:")), opts: opts},
		"malformed email":      {token: signES256(t, ecKey, "iap-1", with(base, "email", "alice")), opts: opts},
		"signed by another key": {
			token: signES256(t, otherKey, "iap-1", base), opts: opts,
		},
		"rs256 is not iap": {token: signRS256(t, rsaKey, "rsa-1", base), opts: opts},
		"missing key id":   {token: signES256(t, ecKey, "", base), opts: opts},
		"disallowed hosted domain": {
			token: signES256(t, ecKey, "iap-1", base),
			opts:  IAPVerifyOptions{Audience: testIAPAudience, AllowedDomains: []string{"other.org"}, Now: now},
		},
		"no hosted domain when domains are restricted": {
			token: signES256(t, ecKey, "iap-1", without(base, "hd")),
			opts:  IAPVerifyOptions{Audience: testIAPAudience, AllowedDomains: []string{"example.com"}, Now: now},
		},
		"email outside the hosted domain": {
			token: signES256(t, ecKey, "iap-1", with(base, "email", "alice@other.org")),
			opts:  IAPVerifyOptions{Audience: testIAPAudience, AllowedDomains: []string{"example.com"}, Now: now},
		},
	}
	for name, tc := range refused {
		t.Run("refuses "+name, func(t *testing.T) {
			if _, err := VerifyIAPAssertion(tc.token, keys, tc.opts); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("error = %v, want ErrInvalidToken", err)
			}
		})
	}
}

func with(in map[string]any, key string, value any) map[string]any {
	out := cloneMap(in)
	out[key] = value
	return out
}

func without(in map[string]any, key string) map[string]any {
	out := cloneMap(in)
	delete(out, key)
	return out
}
