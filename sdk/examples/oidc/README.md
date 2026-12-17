# OpenID Connect sign-in

Requires Ether 0.4.2 or later. People sign in to Ether's browser pages (the
console, the viewer portal, Vela and Jellyfin Web) with an OpenID Connect
provider such as Pocket ID, Authelia, Authentik or Keycloak. Native apps and
TVs keep Quick Connect and passwords.

Ether runs the browser side: the "Sign in with …" button, the single-use flow,
the session, `?local=1` and automatic sign-in. This package only talks to the
provider. It uses the authorization code flow with PKCE (S256) and a nonce,
and checks each ID token's RS256 signature against the provider's keys, its
issuer, audience and expiry.

## Set up

1. At the provider, create a client for the authorization code flow with
   PKCE. Register
   `https://<each address you open Ether at>/ether/api/auth/sign-in/ether.oidc/callback`
   as a redirect URI. Ether offers this sign-in only over HTTPS.
2. In this plugin's settings, enter the issuer URL exactly as the provider's
   discovery document reports it, the client ID and, for a confidential
   client, the secret. Approve the provider's host name when Ether asks for
   it, then use **Test** to check the discovery document.
3. Under **Viewers › Access**, add this provider. Map provider groups to
   viewer access, and turn on **Create viewers on first sign-in** for new
   people. Set **Button name** (for example "Pocket ID") and, if you like,
   **Sign in automatically in browsers**.

The groups come from the `groups` claim unless you name another one. Add the
scope that releases it (often `groups`) under **Extra scopes**.

## Access checks and sign-out

- Ether rechecks access while a session is in use. When the provider issued a
  refresh token, the plugin refreshes it at most every five minutes, and a
  refused token removes access. Some providers only issue one with
  `offline_access`. Without a refresh token the plugin answers from the last
  sign-in, and the account keeps its access until the next sign-in or a
  back-channel logout.
- The refresh token and last sign-in are kept in the plugin's storage. The
  token only reaches the scopes requested for sign-in.
- **Sign out at the provider too** sends people to the provider's
  end-session page after they sign out of Ether. Register
  `https://<address>/ether/?local=1` and `https://<address>/ether/me?local=1`
  as post-logout redirect URIs.
- For back-channel logout, register
  `https://<address>/ether/api/auth/sign-in/ether.oidc/logout`. The plugin
  checks the logout token's signature, issuer, audience and event, and Ether
  ends the sessions of that account.

Only RS256 tokens are supported, which is the default for Pocket ID,
Authelia, Authentik and Keycloak.

## Tests

`tests/oidc.test.ts` runs the protocol against a fake provider with a real
RSA key. `TestOIDCPluginRunsHosted` in `sdk/examples/examples_test.go` packs
the plugin and completes a sign-in in the hosted runtime.
