# FEAT-078 — Sign-in from Identity-Aware Proxy

Status: `done`
Group: Platform
Predecessor origin: none — the predecessor authenticated only against Active Directory
Size: M

## The line this feature draws

**IAP says who you are. Avior says what you may do.** When Avior runs behind
Google Cloud Identity-Aware Proxy, the operator has already proven who they are
to Google before the request reaches Avior. A second sign-in adds nothing, so
`AVIOR_AUTH_MODE=iap` turns IAP's signed assertion into an Avior session
directly. As with FEAT-007, FEAT-077 and ADR 0006, nothing but identity is read
from it: no group, role or enabled flag. IAP's IAM policy decides who may reach
Avior at all; Avior's `app_user` and `app_user_role` decide what they may do.

## What an operator can do

Open Avior through IAP and land in the console, signed in, without seeing a
sign-in page. When the console starts it asks `GET /api/v1/auth/me` who it is
signed in as; that request carries `x-goog-iap-jwt-assertion`, and Avior
verifies it, finds or creates the operator's account, and sets the usual
`avior_session` cookie. From then on permissions, the audit trail, API tokens
and MCP access behave exactly as after any other sign-in.

Any other request without a cookie, such as a script calling through IAP or a
page's requests racing its first `/auth/me`, is answered as the operator its
assertion names without opening a session, so a sign-in is recorded once per
console start rather than once per call.

Declared local accounts (FEAT-056, for example `avior_admin`) still sign in
through `POST /api/v1/auth/login`, so an administrator can reach Avior when IAP
is misconfigured or switched off.

## What is verified

Every request, not only the first, is checked against the assertion IAP
attached to it:

- the signature is ES256, by a key in IAP's published key set
  (`https://www.gstatic.com/iap/verify/public_key-jwk`), cached for an hour and
  fetched again when an assertion names a key not yet seen — at most once a
  minute, with one fetch in flight at a time, so invented key ids cannot drive
  the gateway to Google;
- `iss` is `https://cloud.google.com/iap`;
- `aud` is exactly `AVIOR_IAP_AUDIENCE`, the backend service IAP protects. The
  gateway refuses to start without it, because an assertion is otherwise valid
  for any IAP-protected service in any project;
- `exp` is in the future and `iat` is not, within one minute of clock skew;
- when `AVIOR_IAP_ALLOWED_DOMAINS` is set, `hd` names one of those domains and
  the email belongs to it.

The `x-goog-authenticated-user-email` and `x-goog-authenticated-user-id`
headers are **never** read. They carry no signature, and anything that reaches
the backend without passing IAP can set them.

## What is refused

- A request with no assertion, or one that fails any check above, is answered
  `401`, and no account is made.
- A disabled account, a service-account name (`svc-*`, FEAT-063), a declared
  account (FEAT-056), and an account carrying a TOTP secret are refused through
  IAP and left unbound, exactly as on the Google Workspace path (FEAT-077).
- A Google Cloud service account (`…@….gserviceaccount.com`) is refused and
  never provisioned, even when IAP's policy admits it: it is nobody's person,
  and an account made for it would hold the default roles. A machine caller
  uses an API token (below).
- An email already bound to a different Google account (a reassigned address)
  is refused.
- A session cookie that is not a declared account's is honoured only beside an
  assertion for the identity it is bound to. A browser handed to somebody else,
  whom IAP admits as themselves, gets a session of their own; a request that
  did not come through IAP is refused even with a cookie.
- A request carrying an API token (`Authorization: Bearer …`) and no session
  cookie is the token's owner, never the person IAP admitted.
- When IAP's key set or Avior's own store cannot be reached, the request is
  answered `500` and the failure is logged; it is not mistaken for a refused
  operator, and a break-glass session is not silently dropped.

## Identity binding

The binding rules of FEAT-077 and ADR 0006 apply unchanged. An IAP subject for
a Google account, `accounts.google.com:<id>`, is bound as
(`https://accounts.google.com`, `<id>`), the same pair Google Workspace sign-in
binds. An account bound through one path is the same account through the other,
and a deployment that moves from `google` to `iap` keeps its accounts. Any other
subject (an Identity Platform external identity) is bound under the issuer
`https://cloud.google.com/iap`.

On first sign-in an account is made holding `AVIOR_IAP_DEFAULT_ROLE`, recorded
as one `provision` row per role granted; an existing unbound account with the same email is bound
once, recorded as `bind_oidc`. Before enabling `iap`, administrators should
review and disable stale accounts whose email could be claimed this way.

## What gets recorded

Every session opened is recorded in `sign_in` with how it was opened:
`password`, `google`, or `iap`. Under `iap` that is once per console start, not
per request: requests identified by their assertion alone open no session. A session is deleted on sign-out and swept on
expiry, so the record is kept apart from it. Signing out ends the session; the
next request IAP forwards opens a new one.

## Acceptance criteria

- **AC-1** — Under `AVIOR_AUTH_MODE=iap`, `GET /api/v1/auth/methods` reports
  `mode: "iap"`, `google: false`, `password: true`. A request with a valid
  assertion and no session is answered as the operator, sets an `HttpOnly`
  `SameSite=Strict` session cookie, provisions the account with the default
  roles bound to the Google account id, and records one `iap` sign-in. The
  cookie with a fresh assertion for the same person reuses the session: no
  second sign-in, no second provision. A cookieless request to any other
  endpoint is answered as the operator, sets no cookie and records no sign-in.
- **AC-2** — An empty `AVIOR_IAP_DEFAULT_ROLE` provisions the account with no
  roles.
- **AC-3** — A missing assertion, a wrong audience, an expired assertion, a
  wrong issuer, a bad signature and a malformed value are each answered `401`,
  set no cookie and make no account.
- **AC-4** — `x-goog-authenticated-user-email` and `-id` without an assertion
  are answered `401` and make no account.
- **AC-5** — With `AVIOR_IAP_ALLOWED_DOMAINS` set, an assertion from another
  hosted domain is refused and makes no account; one from an allowed domain
  signs in.
- **AC-6** — Disabled, `svc-`, Google Cloud service (`*.gserviceaccount.com`),
  declared and TOTP-enrolled accounts are refused through IAP; the service
  account is not provisioned and the TOTP account stays unbound. A declared account signs in
  through `POST /api/v1/auth/login`, and its session holds with no assertion,
  with one that no longer verifies, and with one for somebody else.
  Non-declared accounts cannot use password sign-in.
- **AC-7** — A session cookie presented with an assertion for a different
  person yields that person and a new session; a non-declared session presented
  without an assertion is answered `401`.
- **AC-8** — An existing unbound account is bound once (one `bind_oidc` row,
  existing roles kept); an account bound through Google Workspace sign-in is
  found by IAP under its Google account id even when the email differs; an
  email bound to another Google account is refused.
- **AC-9** — An assertion signed by a rotated key causes exactly one fetch of
  the key set, and succeeds. (How often a forced refresh may fetch, and that
  concurrent callers share one fetch, is the boundary test
  `TestHTTPIAPKeysBoundsFetches`.)
- **AC-10** — The gateway refuses to start under `iap` without
  `AVIOR_IAP_AUDIENCE` or with one that is not a backend-service or App Engine
  audience (`/projects/<number>/global/backendServices/<id>`), and refuses to
  wire with `administrator` or an unknown role in `AVIOR_IAP_DEFAULT_ROLE`.
- **AC-11** — An unreachable key set answers `500`, is logged at error level
  without the identity, discloses nothing about the identity, and makes no
  account.
- **AC-12** — An API token sent through IAP acts as its owner, whoever IAP
  admitted, and no session cookie is set.

## Configuration

| Variable | Meaning |
| --- | --- |
| `AVIOR_AUTH_MODE=iap` | Sign operators in from IAP's assertion; declared local accounts keep password sign-in |
| `AVIOR_IAP_AUDIENCE` | Required. `/projects/<PROJECT_NUMBER>/global/backendServices/<BACKEND_SERVICE_ID>` (or the regional or App Engine form) |
| `AVIOR_IAP_ALLOWED_DOMAINS` | Optional comma-separated hosted domains (`hd`). Empty leaves the domain to IAP's IAM policy |
| `AVIOR_IAP_DEFAULT_ROLE` | Roles granted on first sign-in (`developer` by default; empty grants nothing; `administrator` refused) |

How to find the audience and run behind IAP:
`docs/runbooks/run-behind-identity-aware-proxy.md`.

The config refusals of AC-10 are also covered by
`TestIAPAuthConfiguration` in `backend/internal/platform/config/config_test.go`,
and the claim checks of AC-3 and AC-5 by `TestVerifyIAPAssertion` in
`backend/internal/platform/oidc/iap_test.go`.

## Integration cases

`backend/test/acceptance/iap_auth_feature_test.go`

| AC | Test |
| --- | --- |
| AC-1 | `valid assertion signs the operator in without a second sign-in and records iap` |
| AC-2 | `empty default role provisions the account with no permissions` |
| AC-3 | `wrong audience, expired, bad signature, wrong issuer and no header are refused` |
| AC-4 | `unsigned iap identity headers without an assertion are refused` |
| AC-5 | `allowed domains refuse other hosted domains` |
| AC-6 | `disabled, svc-, google service, declared and totp accounts are refused while declared still signs in locally` |
| AC-7 | `a session is honoured only alongside an assertion for the same person` |
| AC-8 | `subject binding links an unbound account once, follows google sign-in, and refuses a reassigned email` |
| AC-9 | `key rotation refreshes the key set once and succeeds` |
| AC-10 | `wiring refuses no audience, administrator and unknown default roles` |
| AC-11 | `an unreachable key set is an internal failure, not a refusal` |
| AC-12 | `an api token through iap acts as its owner, not as the person iap admitted` |
