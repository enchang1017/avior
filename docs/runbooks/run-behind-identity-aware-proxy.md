# Run Avior behind Identity-Aware Proxy

With `AVIOR_AUTH_MODE=iap`, Google Cloud Identity-Aware Proxy (IAP) decides who
may reach Avior, and Avior signs those people in from IAP's signed assertion
with no second sign-in. Roles stay in Avior. What is verified and refused is
written down in
[FEAT-078](../features/done/FEAT-078-identity-aware-proxy-sign-in.md).

This assumes Avior is already deployed behind a Google Cloud external
Application Load Balancer, for example a GKE Gateway, with IAP turned on for its
backend service (on GKE, a `GCPBackendPolicy` with `iap.enabled: true`).

## 1. Find the audience

IAP signs every assertion for one backend service, and Avior accepts only
assertions for the one it is configured with. The audience is

```
/projects/PROJECT_NUMBER/global/backendServices/BACKEND_SERVICE_ID
```

Both values are **numbers**: the project number, not the project id, and the
backend service's numeric id, not its name. Avior refuses to start when either
is a name.

```
PROJECT_ID=my-project
PROJECT_NUMBER=$(gcloud projects describe "$PROJECT_ID" --format='value(projectNumber)')

# The backend service in front of Avior. On GKE Gateway its name is generated:
# list them and pick the one whose name carries Avior's namespace and service.
gcloud compute backend-services list --project "$PROJECT_ID" --global \
  --format='table(name,id)'

BACKEND_SERVICE=gkegw1-xxxx-avior-avior-8000-xxxxxxxx
BACKEND_SERVICE_ID=$(gcloud compute backend-services describe "$BACKEND_SERVICE" \
  --project "$PROJECT_ID" --global --format='value(id)')

echo "/projects/${PROJECT_NUMBER}/global/backendServices/${BACKEND_SERVICE_ID}"
```

For a regional load balancer use `--region REGION` in place of `--global`; the
audience is then `/projects/PROJECT_NUMBER/regions/REGION/backendServices/ID`.

The id changes when the backend service is recreated, for example when the
Gateway or its route is deleted and applied again. Every operator is then
refused with `401` until the audience is updated; declared accounts still sign
in (step 4).

## 2. Configure the gateway

```
AVIOR_AUTH_MODE=iap
AVIOR_IAP_AUDIENCE=/projects/123456789/global/backendServices/987654321
# Optional: also require these Workspace hosted domains (hd).
AVIOR_IAP_ALLOWED_DOMAINS=example.com
# Roles an operator holds the first time IAP lets them in. Empty grants none.
AVIOR_IAP_DEFAULT_ROLE=developer
```

Keep `AVIOR_ADMIN_PASSWORD_FILE` (or `AVIOR_LOCAL_ACCOUNTS_FILE`): the declared
administrator is how anyone signs in when IAP is not working.

Before turning `iap` on over an existing store, review the accounts whose
username is an email: the first IAP sign-in with that email binds an unbound
account to the Google account presenting it. Disable the stale ones first.

## 3. Pass the assertion through

IAP adds `x-goog-iap-jwt-assertion` to every request it forwards. Whatever sits
between the load balancer and the gateway must pass it on unchanged. The bundled
`deploy/compose/edge.conf` nginx does, because nginx forwards request headers by
default; a proxy that rewrites or strips headers needs it allowed explicitly.

Do **not** add anything that sets `x-goog-authenticated-user-email`: Avior never
reads it, and it proves nothing.

Only the load balancer should reach the gateway. A request that bypasses IAP
carries no valid assertion and is refused, but keep the backend off any other
network path anyway.

Check it from a browser that IAP lets through: opening Avior lands in the
console already signed in, and

```
GET /api/v1/auth/methods
```

answers `"mode": "iap"`. The gateway logs `iap assertion refused` at warn level
for every assertion it refuses, without the assertion or its claims.

## 4. When IAP is the problem

Sign in as a declared account at `/login`. Its session holds whether IAP sends
no assertion, one that no longer verifies, or one for somebody else. Then:

- **Every operator gets `401`, logs say `iap assertion refused`**: the audience
  no longer matches, usually because the backend service was recreated. Find the
  new id (step 1), update `AVIOR_IAP_AUDIENCE`, restart.
- **Every request gets `500`, logs say `identity-aware proxy sign-in failed`**:
  the gateway cannot fetch `https://www.gstatic.com/iap/verify/public_key-jwk`.
  Allow egress to it.
- **One person is refused**: their account is disabled, declared, a `svc-`
  name, carries a TOTP secret, or their email is bound to a different Google
  account. Look them up on the accounts page.

## Machine callers

A script or agent calling through IAP needs IAP's own credential to get past
the load balancer, and an Avior API token (FEAT-053) to say who it is in Avior.
A Google service account is never signed in from IAP's assertion alone: Avior
refuses to make an operator account for one.
Send the token in `Authorization: Bearer avior_…` and IAP's in
`Proxy-Authorization: Bearer <OIDC token>`, so that the two do not collide. A
request carrying an Avior token acts as the token's owner, never as the
identity IAP admitted.
