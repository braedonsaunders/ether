import { deepStrictEqual, equal, ok, throws } from "node:assert/strict";
import {
  createHash,
  createSign,
  generateKeyPairSync,
  randomBytes,
} from "node:crypto";
import { createVerify, createPublicKey } from "node:crypto";
import { test } from "node:test";
import { fromBase64, toBase64URL, utf8 } from "../src/base64";
import {
  complete,
  logout,
  lookup,
  start,
  type FetchRequest,
  type Host,
  type Settings,
} from "../src/oidc";

const issuer = "https://auth.example.com";
const callbackUrl =
  "https://ether.example.com/ether/api/auth/sign-in/ether.oidc/callback";
const { privateKey, publicKey } = generateKeyPairSync("rsa", {
  modulusLength: 2048,
});
const jwk = publicKey.export({ format: "jwk" }) as { n: string; e: string };

function sign(
  claims: Record<string, unknown>,
  key = privateKey,
  kid = "k1",
): string {
  const head = toBase64URL(utf8(JSON.stringify({ alg: "RS256", kid })));
  const body = toBase64URL(utf8(JSON.stringify(claims)));
  const signer = createSign("RSA-SHA256");
  signer.update(`${head}.${body}`);
  return `${head}.${body}.${toBase64URL(signer.sign(key))}`;
}

/** A provider that issues tokens for one person and records requests. */
class Provider {
  sub = "user-1";
  groups = ["ether"];
  nonce = "";
  verifier = "";
  refreshValid = true;
  requests: FetchRequest[] = [];
  now = 1_700_000_000_000;

  idToken(extra: Record<string, unknown> = {}) {
    const iat = Math.floor(this.now / 1000);
    return sign({
      iss: issuer,
      aud: "ether",
      sub: this.sub,
      iat,
      exp: iat + 300,
      nonce: this.nonce,
      name: "Carol",
      preferred_username: "carol",
      email: "carol@example.com",
      email_verified: true,
      groups: this.groups,
      sid: "session-1",
      ...extra,
    });
  }

  fetch(req: FetchRequest) {
    this.requests.push(req);
    if (req.url === `${issuer}/.well-known/openid-configuration`) {
      return json({
        issuer,
        authorization_endpoint: `${issuer}/authorize`,
        token_endpoint: `${issuer}/token`,
        jwks_uri: `${issuer}/jwks`,
        end_session_endpoint: `${issuer}/logout`,
        code_challenge_methods_supported: ["S256"],
      });
    }
    if (req.url === `${issuer}/jwks`)
      return json({ keys: [{ kty: "RSA", kid: "k1", n: jwk.n, e: jwk.e }] });
    if (req.url === `${issuer}/token`) {
      const body = Object.fromEntries(new URLSearchParams(req.body ?? ""));
      if (body.grant_type === "authorization_code") {
        const challenge = toBase64URL(
          createHash("sha256")
            .update(body.code_verifier ?? "")
            .digest(),
        );
        if (body.code !== "good" || challenge !== this.verifier)
          return json({ error: "invalid_grant" }, 400);
        return json({
          id_token: this.idToken(),
          access_token: "at",
          refresh_token: "rt-1",
        });
      }
      if (body.grant_type === "refresh_token") {
        if (!this.refreshValid) return json({ error: "invalid_grant" }, 400);
        return json({
          id_token: this.idToken({ nonce: undefined }),
          access_token: "at",
          refresh_token: "rt-2",
        });
      }
    }
    return json({}, 404);
  }
}

function json(body: unknown, status = 200) {
  return { status, body: JSON.stringify(body) };
}

function setup(settings: Partial<Settings> = {}) {
  const provider = new Provider();
  const store = new Map<string, string>();
  const host: Host = {
    settings: () => ({
      issuer,
      clientId: "ether",
      clientSecret: "secret",
      scopes: "groups",
      groupsClaim: "groups",
      providerLogout: true,
      ...settings,
    }),
    fetch: (req) => provider.fetch(req),
    kv: {
      get: (k) => store.get(k) ?? null,
      put: (k, v) => void store.set(k, v),
      delete: (k) => void store.delete(k),
    },
    random: (n) => new Uint8Array(randomBytes(n)),
    sha256: (data) =>
      new Uint8Array(createHash("sha256").update(data).digest()),
    rsa256Verify: (n, e, data, signature) => {
      const key = createPublicKey({
        key: { kty: "RSA", n: toBase64URL(n), e: toBase64URL(e) },
        format: "jwk",
      });
      return createVerify("RSA-SHA256").update(data).verify(key, signature);
    },
    now: () => provider.now,
  };
  return { provider, host, store };
}

/** Runs start and the provider's side of the redirect, then complete. */
function signIn(
  env: ReturnType<typeof setup>,
  query: Record<string, string> = { code: "good" },
) {
  const started = start(env.host, { callbackUrl, state: "s1" });
  const url = new URL(started.redirectUrl);
  env.provider.nonce = url.searchParams.get("nonce") ?? "";
  env.provider.verifier = url.searchParams.get("code_challenge") ?? "";
  return {
    url,
    result: complete(env.host, {
      callbackUrl,
      query,
      data: started.data,
      signedOutUrl: "https://ether.example.com/ether/me?local=1",
    }),
  };
}

test("start sends the browser to the provider with state, nonce and PKCE S256", () => {
  const env = setup();
  const started = start(env.host, { callbackUrl, state: "s1" });
  const url = new URL(started.redirectUrl);
  equal(url.origin + url.pathname, `${issuer}/authorize`);
  equal(url.searchParams.get("state"), "s1");
  equal(url.searchParams.get("redirect_uri"), callbackUrl);
  equal(url.searchParams.get("code_challenge_method"), "S256");
  equal(url.searchParams.get("scope"), "openid profile email groups");
  ok((url.searchParams.get("nonce") ?? "").length >= 16);
  ok(
    !started.redirectUrl.includes("secret"),
    "the client secret stays out of the browser",
  );
});

test("complete verifies the ID token and returns the account", () => {
  const env = setup();
  const { result } = signIn(env);
  equal(result.active, true);
  equal((result as { externalId: string }).externalId, `${issuer}|user-1`);
  equal((result as { username: string }).username, "carol");
  deepStrictEqual((result as { groups: unknown }).groups, [
    { id: "ether", name: "ether" },
  ]);
  ok(
    (result as { signOutUrl: string }).signOutUrl.startsWith(
      `${issuer}/logout?client_id=ether`,
    ),
  );
  const token = env.provider.requests.find((r) => r.url === `${issuer}/token`);
  equal(
    token?.headers?.Authorization,
    `Basic ${Buffer.from("ether:secret").toString("base64")}`,
  );
});

test("complete refuses a wrong nonce, audience, issuer, signature or expired token", () => {
  for (const [name, extra] of Object.entries({
    nonce: { nonce: "other" },
    audience: { aud: "someone-else" },
    issuer: { iss: "https://evil.example.com" },
    expired: { exp: 1 },
  })) {
    const env = setup();
    const idToken = env.provider.idToken.bind(env.provider);
    env.provider.idToken = (more = {}) => idToken({ ...more, ...extra });
    const outcome = (() => {
      try {
        return signIn(env).result.active;
      } catch {
        return false;
      }
    })();
    equal(outcome, false, name);
  }
  const env = setup();
  const { privateKey: other } = generateKeyPairSync("rsa", {
    modulusLength: 2048,
  });
  env.provider.idToken = () =>
    sign(
      {
        iss: issuer,
        aud: "ether",
        sub: "x",
        iat: 1_700_000_000,
        nonce: env.provider.nonce,
      },
      other,
    );
  throws(() => signIn(env));
});

test("a cancelled sign-in and a provider error are not accounts", () => {
  equal(
    (
      signIn(setup(), { error: "access_denied" }).result as {
        cancelled?: boolean;
      }
    ).cancelled,
    true,
  );
  equal(signIn(setup(), { error: "server_error" }).result.active, false);
  equal(signIn(setup(), { code: "bad" }).result.active, false);
});

test("lookup rechecks with the refresh token and reports a revoked account", () => {
  const env = setup();
  signIn(env);
  const id = `${issuer}|user-1`;
  equal(lookup(env.host, { externalId: id }).active, true);
  const calls = env.provider.requests.length;
  equal(lookup(env.host, { externalId: id }).active, true);
  equal(
    env.provider.requests.length,
    calls,
    "a recent confirmation answers without the provider",
  );
  env.provider.now += 10 * 60 * 1000;
  env.provider.groups = ["other"];
  deepStrictEqual(lookup(env.host, { externalId: id }).groups, [
    { id: "other", name: "other" },
  ]);
  ok(
    env.store.get(`account:${id}`)?.includes("rt-2"),
    "a rotated refresh token is kept",
  );
  env.provider.now += 10 * 60 * 1000;
  env.provider.refreshValid = false;
  equal(lookup(env.host, { externalId: id }).active, false);
  equal(
    lookup(env.host, { externalId: "https://evil.example.com|user-1" }).active,
    false,
  );
});

test("logout accepts a signed back-channel logout token by subject or session", () => {
  const env = setup();
  signIn(env);
  const iat = Math.floor(env.provider.now / 1000);
  const events = { "http://schemas.openid.net/event/backchannel-logout": {} };
  const post = (token: string) =>
    logout(env.host, {
      contentType: "application/x-www-form-urlencoded",
      body: `logout_token=${token}`,
    });
  deepStrictEqual(
    post(sign({ iss: issuer, aud: "ether", iat, sub: "user-1", events }))
      .externalIds,
    [`${issuer}|user-1`],
  );
  deepStrictEqual(
    post(sign({ iss: issuer, aud: "ether", iat, sid: "session-1", events }))
      .externalIds,
    [`${issuer}|user-1`],
  );
  throws(
    () => post(sign({ iss: issuer, aud: "ether", iat, sub: "user-1" })),
    /not a logout token/,
  );
  throws(
    () =>
      post(
        sign({
          iss: issuer,
          aud: "ether",
          iat,
          sub: "user-1",
          events,
          nonce: "n",
        }),
      ),
    /no nonce/,
  );
  throws(() =>
    post(sign({ iss: issuer, aud: "other", iat, sub: "user-1", events })),
  );
  const { privateKey: other } = generateKeyPairSync("rsa", {
    modulusLength: 2048,
  });
  throws(() =>
    post(
      sign({ iss: issuer, aud: "ether", iat, sub: "user-1", events }, other),
    ),
  );
});

test("base64 helpers round-trip", () => {
  const bytes = new Uint8Array(randomBytes(37));
  deepStrictEqual(fromBase64(toBase64URL(bytes)), bytes);
});
