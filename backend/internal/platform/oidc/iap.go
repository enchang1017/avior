package oidc

import (
	"fmt"
	"strings"
	"time"
)

// IAPIssuer is the only issuer Google Cloud Identity-Aware Proxy signs
// assertions as.
const IAPIssuer = "https://cloud.google.com/iap"

// GoogleAccountsIssuer is the canonical issuer of a Google account. An IAP
// assertion for a Google account carries the same stable account id that
// Google's OpenID Connect ID token carries as `sub`, so both bind to the same
// (issuer, subject) pair and an account bound through one is found through the
// other.
const GoogleAccountsIssuer = "https://accounts.google.com"

// iapGoogleSubjectPrefix marks an IAP subject that is a Google account rather
// than an external identity (Identity Platform).
const iapGoogleSubjectPrefix = "accounts.google.com:"

// IAPVerifyOptions states what a verified IAP assertion must satisfy.
type IAPVerifyOptions struct {
	// Audience is the backend service the assertion was minted for:
	// /projects/<PROJECT_NUMBER>/global/backendServices/<SERVICE_ID>. Without
	// it any IAP-protected service in any project could replay its assertions
	// here, so an empty value refuses every assertion.
	Audience string
	// AllowedDomains, when not empty, requires the `hd` claim to name one of
	// them and the email to belong to it.
	AllowedDomains []string
	Now            time.Time
}

type iapClaims struct {
	Issuer       string       `json:"iss"`
	Subject      string       `json:"sub"`
	Audience     audienceList `json:"aud"`
	ExpiresAt    int64        `json:"exp"`
	IssuedAt     int64        `json:"iat"`
	Email        string       `json:"email"`
	HostedDomain string       `json:"hd"`
}

// VerifyIAPAssertion validates the signature and claims of the value IAP sends
// in x-goog-iap-jwt-assertion.
//
// Only ES256 is accepted, because that is the only algorithm IAP signs with;
// accepting more would let a key published for another purpose verify here.
func VerifyIAPAssertion(rawToken string, keys JWKS, opts IAPVerifyOptions) (VerifiedIdentity, error) {
	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return VerifiedIdentity{}, fmt.Errorf("%w: malformed jwt", ErrInvalidToken)
	}
	header, err := decodeHeader(parts[0])
	if err != nil {
		return VerifiedIdentity{}, err
	}
	if header.Alg != algES256 {
		return VerifiedIdentity{}, fmt.Errorf("%w: iap assertions are ES256, got %q", ErrInvalidToken, header.Alg)
	}
	if header.Kid == "" {
		return VerifiedIdentity{}, fmt.Errorf("%w: missing key id", ErrInvalidToken)
	}
	key, err := findKey(keys, header.Kid)
	if err != nil {
		return VerifiedIdentity{}, err
	}
	if err := verifySignature(header.Alg, key, parts[0]+"."+parts[1], parts[2]); err != nil {
		return VerifiedIdentity{}, err
	}
	var claims iapClaims
	if err := decodeJSONSegment(parts[1], &claims); err != nil {
		return VerifiedIdentity{}, err
	}
	return validateIAPClaims(claims, opts)
}

func validateIAPClaims(claims iapClaims, opts IAPVerifyOptions) (VerifiedIdentity, error) {
	if err := validateIAPEnvelope(claims, opts); err != nil {
		return VerifiedIdentity{}, err
	}
	return iapIdentity(claims, opts.AllowedDomains)
}

// validateIAPEnvelope checks who minted the assertion, for whom, and when.
func validateIAPEnvelope(claims iapClaims, opts IAPVerifyOptions) error {
	if claims.Issuer != IAPIssuer {
		return fmt.Errorf("%w: unexpected issuer %q", ErrInvalidToken, claims.Issuer)
	}
	if opts.Audience == "" || len(claims.Audience) != 1 || claims.Audience[0] != opts.Audience {
		return fmt.Errorf("%w: audience mismatch", ErrInvalidToken)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	if claims.ExpiresAt == 0 || now.Add(-clockSkew).Unix() >= claims.ExpiresAt {
		return fmt.Errorf("%w: assertion expired", ErrInvalidToken)
	}
	if claims.IssuedAt == 0 || claims.IssuedAt > now.Add(clockSkew).Unix() {
		return fmt.Errorf("%w: assertion issued in the future", ErrInvalidToken)
	}
	return nil
}

// iapIdentity reads who the assertion is about.
func iapIdentity(claims iapClaims, allowedDomains []string) (VerifiedIdentity, error) {
	subject := strings.TrimSpace(claims.Subject)
	if subject == "" {
		return VerifiedIdentity{}, fmt.Errorf("%w: missing subject", ErrInvalidToken)
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	local, emailDomain, ok := strings.Cut(email, "@")
	if !ok || local == "" || emailDomain == "" || strings.Contains(emailDomain, "@") {
		return VerifiedIdentity{}, fmt.Errorf("%w: malformed email", ErrInvalidToken)
	}
	hostedDomain := strings.ToLower(strings.TrimSpace(claims.HostedDomain))
	if len(allowedDomains) > 0 {
		if hostedDomain == "" || !domainAllowed(hostedDomain, allowedDomains) || emailDomain != hostedDomain {
			return VerifiedIdentity{}, fmt.Errorf("%w: hosted domain %q is not allowed", ErrInvalidToken, hostedDomain)
		}
	}

	issuer := IAPIssuer
	if id, isGoogle := strings.CutPrefix(subject, iapGoogleSubjectPrefix); isGoogle {
		if id == "" {
			return VerifiedIdentity{}, fmt.Errorf("%w: missing google account id", ErrInvalidToken)
		}
		issuer, subject = GoogleAccountsIssuer, id
	}
	return VerifiedIdentity{
		Issuer:       issuer,
		Subject:      subject,
		Email:        email,
		HostedDomain: hostedDomain,
	}, nil
}
