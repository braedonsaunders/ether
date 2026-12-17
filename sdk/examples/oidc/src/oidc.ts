// OpenID Connect sign-in for Ether's browser redirect sign-in routes.
//
// Ether keeps the flow, the browser binding and the session. This file only
// talks to the provider: discovery, the authorization code flow with PKCE
// (S256) and a nonce, ID token checks (RS256 signature against the
// provider's keys, issuer, audience, expiry), refresh-token rechecks and
// back-channel logout tokens.

import { fromBase64, fromUTF8, toBase64, toBase64URL, utf8 } from "./base64";

export interface Settings {
  issuer: string;
  clientId: string;
  clientSecret: string;
  scopes: string;
  groupsClaim: string;
  providerLogout: boolean;
}

export interface FetchRequest {
  method?: string;
  url: string;
  headers?: Record<string, string>;
  body?: string;
}

export interface FetchResponse {
  status: number;
  body: string;
}

/** What the plugin needs from Ether's hosted runtime. */
export interface Host {
  settings(): Settings;
  fetch(req: FetchRequest): FetchResponse;
  kv: {
    get(key: string): string | null;
    put(key: string, value: string): void;
    delete(key: string): void;
  };
  random(length: number): Uint8Array;
  sha256(data: Uint8Array): Uint8Array;
  rsa256Verify(
    modulus: Uint8Array,
    exponent: Uint8Array,
    data: Uint8Array,
    signature: Uint8Array,
  ): boolean;
  now(): number;
}

export interface Group {
  id: string;
  name: string;
}

export interface Identity {
  active: boolean;
  externalId?: string;
  displayName?: string;
  email?: string;
  groups?: Group[];
}

type Claims = Record<string, unknown>;

interface Discovery {
  issuer: string;
  authorization_endpoint: string;
  token_endpoint: string;
  jwks_uri: string;
  userinfo_endpoint?: string;
  end_session_endpoint?: string;
  code_challenge_methods_supported?: string[];
  token_endpoint_auth_methods_supported?: string[];
}

interface Account {
  identity: Identity;
  refreshToken?: string;
  checked: number;
}

const CACHE_MS = 60 * 60 * 1000;
/** How long a recheck answers from the last confirmation without asking the provider. */
const RECHECK_MS = 5 * 60 * 1000;
const CLOCK_SKEW_S = 60;
const CANCELLED = [
  "access_denied",
  "login_required",
  "consent_required",
  "interaction_required",
  "account_selection_required",
];
const BACKCHANNEL_EVENT = "http://schemas.openid.net/event/backchannel-logout";

export function readSettings(
  raw: Record<string, unknown>,
  secret: string,
): Settings {
  const text = (key: string) =>
    typeof raw[key] === "string" ? (raw[key] as string).trim() : "";
  return {
    issuer: text("issuer").replace(/\/+$/, ""),
    clientId: text("clientId"),
    clientSecret: secret,
    scopes: text("scopes"),
    groupsClaim: text("groupsClaim") || "groups",
    providerLogout: raw.providerLogout === true,
  };
}

/** Problems with the settings, by field, without contacting the provider. */
export function settingsErrors(s: Settings): Record<string, string> {
  const errors: Record<string, string> = {};
  if (!httpsURL(s.issuer)) errors.issuer = "$t:issuerInvalid";
  if (!s.clientId) errors.clientId = "$t:clientIdRequired";
  if (/[^A-Za-z0-9_:./ -]/.test(s.scopes)) errors.scopes = "$t:scopesInvalid";
  return errors;
}

function httpsURL(raw: string): boolean {
  return /^https:\/\/[^/?#@\s]+(\/[^?#\s]*)?$/.test(raw);
}

function form(values: Record<string, string>): string {
  return Object.entries(values)
    .map(([k, v]) => `${encodeURIComponent(k)}=${encodeURIComponent(v)}`)
    .join("&");
}

function parseForm(body: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const part of body.split("&")) {
    if (!part) continue;
    const [k, v = ""] = part.split("=");
    out[decodeURIComponent(k!.replace(/\+/g, " "))] = decodeURIComponent(
      v.replace(/\+/g, " "),
    );
  }
  return out;
}

function getJSON(
  host: Host,
  url: string,
  headers?: Record<string, string>,
): Claims {
  const res = host.fetch({
    method: "GET",
    url,
    headers: { Accept: "application/json", ...headers },
  });
  if (res.status !== 200) throw new Error(`provider answered ${res.status}`);
  return JSON.parse(res.body) as Claims;
}

function cached<T>(host: Host, key: string, load: () => T, force = false): T {
  if (!force) {
    const raw = host.kv.get(key);
    if (raw) {
      const entry = JSON.parse(raw) as { at: number; value: T };
      if (host.now() - entry.at < CACHE_MS) return entry.value;
    }
  }
  const value = load();
  host.kv.put(key, JSON.stringify({ at: host.now(), value }));
  return value;
}

export function discover(host: Host, s: Settings, force = false): Discovery {
  return cached(
    host,
    `discovery:${s.issuer}`,
    () => {
      const doc = getJSON(
        host,
        `${s.issuer}/.well-known/openid-configuration`,
      ) as unknown as Discovery;
      if (doc.issuer !== s.issuer)
        throw new Error("the discovery document names another issuer");
      for (const url of [
        doc.authorization_endpoint,
        doc.token_endpoint,
        doc.jwks_uri,
      ]) {
        if (typeof url !== "string" || !httpsURL(url))
          throw new Error("the provider endpoints must be HTTPS");
      }
      if (!doc.code_challenge_methods_supported?.includes("S256")) {
        throw new Error("the provider does not support PKCE with S256");
      }
      return doc;
    },
    force,
  );
}

interface JWK {
  kty: string;
  kid?: string;
  use?: string;
  alg?: string;
  n?: string;
  e?: string;
}

function signingKey(host: Host, doc: Discovery, kid: string | undefined): JWK {
  const pick = (keys: JWK[]) =>
    keys.find(
      (k) =>
        k.kty === "RSA" &&
        (k.use ?? "sig") === "sig" &&
        (k.alg ?? "RS256") === "RS256" &&
        (!kid || k.kid === kid),
    );
  const load = () => (getJSON(host, doc.jwks_uri).keys as JWK[]) ?? [];
  const key =
    pick(cached(host, `jwks:${doc.jwks_uri}`, load)) ??
    pick(cached(host, `jwks:${doc.jwks_uri}`, load, true));
  if (!key?.n || !key.e) throw new Error("no RS256 signing key for this token");
  return key;
}

/**
 * Checks a JWT's RS256 signature, issuer, audience and expiry, and returns
 * its claims. A logout token may name only a session, so it may lack a
 * subject.
 */
export function verifyJWT(
  host: Host,
  s: Settings,
  doc: Discovery,
  raw: string,
  requireSubject = true,
): Claims {
  const parts = raw.split(".");
  if (parts.length !== 3) throw new Error("malformed token");
  const header = JSON.parse(fromUTF8(fromBase64(parts[0]!))) as {
    alg?: string;
    kid?: string;
  };
  if (header.alg !== "RS256")
    throw new Error("only RS256 tokens are supported");
  const key = signingKey(host, doc, header.kid);
  const signed = host.rsa256Verify(
    fromBase64(key.n!),
    fromBase64(key.e!),
    utf8(`${parts[0]}.${parts[1]}`),
    fromBase64(parts[2]!),
  );
  if (!signed) throw new Error("bad token signature");
  const claims = JSON.parse(fromUTF8(fromBase64(parts[1]!))) as Claims;
  const aud = Array.isArray(claims.aud) ? claims.aud : [claims.aud];
  const now = host.now() / 1000;
  if (claims.iss !== s.issuer) throw new Error("token from another issuer");
  if (
    !aud.includes(s.clientId) ||
    (aud.length > 1 && claims.azp !== undefined && claims.azp !== s.clientId)
  ) {
    throw new Error("token for another client");
  }
  if (typeof claims.exp === "number" && claims.exp + CLOCK_SKEW_S < now)
    throw new Error("expired token");
  if (typeof claims.iat !== "number" || claims.iat - CLOCK_SKEW_S > now)
    throw new Error("token issued in the future");
  if (requireSubject && (typeof claims.sub !== "string" || !claims.sub.trim()))
    throw new Error("token without a subject");
  return claims;
}

function clip(value: unknown, max: number): string {
  return typeof value === "string" ? value.trim().slice(0, max) : "";
}

function groupsOf(claims: Claims, claim: string): Group[] {
  const raw = claims[claim];
  const list = Array.isArray(raw) ? raw : typeof raw === "string" ? [raw] : [];
  return list
    .map((g) => clip(g, 256))
    .filter((g) => g)
    .slice(0, 256)
    .map((g) => ({ id: g, name: g }));
}

function identityOf(s: Settings, claims: Claims): Identity {
  const sub = claims.sub as string;
  const email =
    claims.email_verified === true || claims.email_verified === "true"
      ? clip(claims.email, 320)
      : "";
  return {
    active: true,
    externalId: `${s.issuer}|${sub}`,
    displayName:
      clip(claims.name, 128) ||
      clip(claims.preferred_username, 128) ||
      email ||
      sub,
    email,
    groups: groupsOf(claims, s.groupsClaim),
  };
}

function scopes(s: Settings): string {
  const out = ["openid", "profile", "email"];
  for (const scope of s.scopes.split(/\s+/))
    if (scope && !out.includes(scope)) out.push(scope);
  return out.join(" ");
}

interface FlowData {
  verifier: string;
  nonce: string;
  issuer: string;
  clientId: string;
}

export function start(host: Host, req: { callbackUrl: string; state: string }) {
  const s = host.settings();
  const doc = discover(host, s);
  const verifier = toBase64URL(host.random(32));
  const nonce = toBase64URL(host.random(16));
  const query = form({
    response_type: "code",
    client_id: s.clientId,
    redirect_uri: req.callbackUrl,
    scope: scopes(s),
    state: req.state,
    nonce,
    code_challenge: toBase64URL(host.sha256(utf8(verifier))),
    code_challenge_method: "S256",
  });
  const sep = doc.authorization_endpoint.includes("?") ? "&" : "?";
  const data: FlowData = {
    verifier,
    nonce,
    issuer: s.issuer,
    clientId: s.clientId,
  };
  return {
    redirectUrl: doc.authorization_endpoint + sep + query,
    data: JSON.stringify(data),
  };
}

interface TokenResponse {
  id_token?: string;
  access_token?: string;
  refresh_token?: string;
  error?: string;
}

function tokenRequest(
  host: Host,
  s: Settings,
  doc: Discovery,
  values: Record<string, string>,
): { status: number; body: TokenResponse } {
  const headers: Record<string, string> = {
    "Content-Type": "application/x-www-form-urlencoded",
    Accept: "application/json",
  };
  const methods = doc.token_endpoint_auth_methods_supported ?? [
    "client_secret_basic",
  ];
  if (s.clientSecret && methods.includes("client_secret_basic")) {
    const pair = `${encodeURIComponent(s.clientId)}:${encodeURIComponent(s.clientSecret)}`;
    headers.Authorization = `Basic ${toBase64(utf8(pair))}`;
  } else {
    values.client_id = s.clientId;
    if (s.clientSecret) values.client_secret = s.clientSecret;
  }
  const res = host.fetch({
    method: "POST",
    url: doc.token_endpoint,
    headers,
    body: form(values),
  });
  let body: TokenResponse = {};
  try {
    body = JSON.parse(res.body) as TokenResponse;
  } catch {
    body = {};
  }
  return { status: res.status, body };
}

function withUserinfo(
  host: Host,
  s: Settings,
  doc: Discovery,
  claims: Claims,
  accessToken?: string,
): Claims {
  // Some providers keep profile claims out of the ID token. Userinfo counts
  // only for the same subject.
  if (
    !accessToken ||
    !doc.userinfo_endpoint ||
    !httpsURL(doc.userinfo_endpoint)
  )
    return claims;
  if (
    claims[s.groupsClaim] !== undefined &&
    claims.email !== undefined &&
    claims.preferred_username !== undefined
  )
    return claims;
  try {
    const info = getJSON(host, doc.userinfo_endpoint, {
      Authorization: `Bearer ${accessToken}`,
    });
    if (info.sub !== claims.sub) return claims;
    return {
      ...info,
      ...claims,
      [s.groupsClaim]: claims[s.groupsClaim] ?? info[s.groupsClaim],
    };
  } catch {
    return claims;
  }
}

function saveAccount(host: Host, account: Account) {
  host.kv.put(
    `account:${account.identity.externalId}`,
    JSON.stringify(account),
  );
}

export function complete(
  host: Host,
  req: {
    callbackUrl: string;
    query: Record<string, string>;
    data?: string;
    signedOutUrl: string;
  },
) {
  const s = host.settings();
  const flow = JSON.parse(req.data ?? "{}") as FlowData;
  if (flow.issuer !== s.issuer || flow.clientId !== s.clientId)
    throw new Error("the settings changed during sign-in");
  const providerError = req.query.error ?? "";
  if (CANCELLED.includes(providerError))
    return { active: false, cancelled: true };
  if (providerError || !req.query.code) return { active: false };
  if (req.query.iss !== undefined && req.query.iss !== s.issuer)
    return { active: false };
  const doc = discover(host, s);
  const token = tokenRequest(host, s, doc, {
    grant_type: "authorization_code",
    code: req.query.code,
    redirect_uri: req.callbackUrl,
    code_verifier: flow.verifier,
  });
  if (token.status !== 200 || !token.body.id_token) return { active: false };
  let claims = verifyJWT(host, s, doc, token.body.id_token);
  if (claims.nonce !== flow.nonce) return { active: false };
  claims = withUserinfo(host, s, doc, claims, token.body.access_token);
  const identity = identityOf(s, claims);
  saveAccount(host, {
    identity,
    refreshToken: token.body.refresh_token,
    checked: host.now(),
  });
  const sid = clip(claims.sid, 256);
  if (sid) host.kv.put(`sid:${s.issuer}|${sid}`, identity.externalId!);
  let signOutUrl = "";
  if (
    s.providerLogout &&
    doc.end_session_endpoint &&
    httpsURL(doc.end_session_endpoint)
  ) {
    const values: Record<string, string> = {
      client_id: s.clientId,
      post_logout_redirect_uri: req.signedOutUrl,
    };
    if (token.body.id_token.length <= 4096)
      values.id_token_hint = token.body.id_token;
    signOutUrl =
      doc.end_session_endpoint +
      (doc.end_session_endpoint.includes("?") ? "&" : "?") +
      form(values);
  }
  return {
    ...identity,
    username: clip(claims.preferred_username, 128),
    signOutUrl,
  };
}

/**
 * Rechecks an account Ether signed in before. With a refresh token the
 * provider confirms the account again (a refused token means the account
 * lost access); without one the last confirmed claims answer.
 */
export function lookup(host: Host, req: { externalId: string }): Identity {
  const s = host.settings();
  const raw = host.kv.get(`account:${req.externalId}`);
  if (!raw || !req.externalId.startsWith(`${s.issuer}|`))
    return { active: false };
  const account = JSON.parse(raw) as Account;
  if (!account.refreshToken || host.now() - account.checked < RECHECK_MS)
    return account.identity;
  const doc = discover(host, s);
  const token = tokenRequest(host, s, doc, {
    grant_type: "refresh_token",
    refresh_token: account.refreshToken,
  });
  if (token.status === 400 && token.body.error === "invalid_grant") {
    host.kv.delete(`account:${req.externalId}`);
    return { active: false };
  }
  if (token.status !== 200)
    throw new Error(`the provider answered ${token.status}`);
  if (token.body.id_token) {
    const claims = withUserinfo(
      host,
      s,
      doc,
      verifyJWT(host, s, doc, token.body.id_token),
      token.body.access_token,
    );
    const identity = identityOf(s, claims);
    if (identity.externalId !== req.externalId)
      throw new Error("refresh returned another account");
    account.identity = identity;
  }
  account.refreshToken = token.body.refresh_token ?? account.refreshToken;
  account.checked = host.now();
  saveAccount(host, account);
  return account.identity;
}

/** Validates an OpenID Connect back-channel logout token and names the accounts to sign out. */
export function logout(host: Host, req: { contentType: string; body: string }) {
  const s = host.settings();
  if (
    !req.contentType
      .toLowerCase()
      .startsWith("application/x-www-form-urlencoded")
  )
    throw new Error("not a logout request");
  const raw = parseForm(req.body).logout_token ?? "";
  const doc = discover(host, s);
  const claims = verifyJWT(host, s, doc, raw, false);
  const events = claims.events as Record<string, unknown> | undefined;
  if (!events || typeof events !== "object" || !(BACKCHANNEL_EVENT in events))
    throw new Error("not a logout token");
  if ("nonce" in claims) throw new Error("a logout token carries no nonce");
  const ids: string[] = [];
  if (typeof claims.sub === "string" && claims.sub)
    ids.push(`${s.issuer}|${claims.sub}`);
  const sid = clip(claims.sid, 256);
  if (sid) {
    const known = host.kv.get(`sid:${s.issuer}|${sid}`);
    if (known && !ids.includes(known)) ids.push(known);
    host.kv.delete(`sid:${s.issuer}|${sid}`);
  }
  if (!ids.length) throw new Error("the logout token names no known account");
  return { externalIds: ids };
}
