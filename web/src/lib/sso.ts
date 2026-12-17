import { t } from "../i18n";
import { API_BASE } from "./api";

/**
 * Sign-in through a sign-in plugin's provider (such as OpenID Connect), in
 * the same tab: the page asks Ether for the provider URL, the provider sends
 * the browser back with a one-use handle in the fragment, and the page
 * redeems it for a session. The binding cookie Ether set at the start
 * proves it is the same browser.
 */
export type SSOSurface = "owner" | "viewer-portal";

/** A sign-in plugin that signs people in through a browser redirect. */
export interface SSOProvider {
  id: string;
  name: string;
  auto: boolean;
}

/** sessionStorage key that limits automatic attempts in one tab. */
const AUTO_KEY = "ether-sso-auto";
/** sessionStorage key set while this tab links an account. */
const LINK_KEY = "ether.sso-link";
/** sessionStorage key naming the provider this tab went to. */
const PROVIDER_KEY = "ether.sso-provider";
const AUTO_RETRY_MS = 5 * 60 * 1000;

/** The local sign-in form was asked for (?local=1), e.g. after a failure or sign-out. */
export function localRequested(location: Location = window.location): boolean {
  return new URLSearchParams(location.search).has("local");
}

/**
 * Whether this page may start single sign-on without a click. The server
 * marks only top-level page loads from an ordinary browser (never an app's
 * web view, a TV, a script or ?local=1), and one tab tries at most once
 * every few minutes, so a provider problem cannot become a redirect loop.
 */
export function autoSignInAllowed(
  doc: Document = document,
  location: Location = window.location,
): boolean {
  if (localRequested(location)) return false;
  if (!doc.querySelector('meta[name="ether-sso"][content="auto"]')) return false;
  try {
    const last = Number(sessionStorage.getItem(AUTO_KEY) || 0);
    return Date.now() - last >= AUTO_RETRY_MS;
  } catch {
    return false;
  }
}

function markAutoAttempt() {
  try {
    sessionStorage.setItem(AUTO_KEY, String(Date.now()));
  } catch {
    // Without storage the server-side ?local=1 on failure still stops loops.
  }
}

export interface SSOReturn {
  handle?: string;
  error?: string;
}

/** Reads the provider's answer from the fragment and removes it from the address bar. */
export function takeSSOReturn(location: Location = window.location): SSOReturn {
  const params = new URLSearchParams(location.hash.slice(1));
  const handle = params.get("sso") ?? undefined;
  const error = params.get("sso_error") ?? undefined;
  if (handle || error) {
    window.history.replaceState(window.history.state, "", location.pathname + location.search);
  }
  return { handle, error };
}

export class SSOError extends Error {
  constructor(
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
}

async function post<T>(path: string, body: unknown, token?: string): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`, {
    method: "POST",
    credentials: "same-origin",
    headers: {
      "Content-Type": "application/json",
      "X-Ether-Request": "1",
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
    },
    body: JSON.stringify(body),
  });
  const text = await res.text();
  let data: { error?: { code?: string; message?: string } } & Record<string, unknown> = {};
  try {
    data = text ? JSON.parse(text) : {};
  } catch {
    data = {};
  }
  if (!res.ok) {
    throw new SSOError(data.error?.code ?? String(res.status), data.error?.message ?? "");
  }
  return data as T;
}

function rememberProvider(id: string) {
  try {
    sessionStorage.setItem(PROVIDER_KEY, id);
  } catch {
    // Messages then name the first provider.
  }
}

/** The provider this tab went to, for messages after it comes back. */
export function returnedProvider(providers: SSOProvider[] | undefined): SSOProvider | undefined {
  let id = "";
  try {
    id = sessionStorage.getItem(PROVIDER_KEY) ?? "";
  } catch {
    id = "";
  }
  return providers?.find((p) => p.id === id) ?? providers?.[0];
}

/** Sends this tab to the provider. `open` continues to a web player afterwards. */
export async function startSSO(
  provider: string,
  surface: SSOSurface,
  options: { open?: string; auto?: boolean } = {},
): Promise<void> {
  if (options.auto) markAutoAttempt();
  const { url } = await post<{ url: string }>(
    `/auth/sign-in/${encodeURIComponent(provider)}/start`,
    {
      surface,
      ...(options.open ? { open: options.open } : {}),
    },
  );
  rememberProvider(provider);
  window.location.assign(url);
}

/** Redeems the handle the provider sent back for a session token. */
export async function finishSSO(surface: SSOSurface, handle: string): Promise<string> {
  const { token } = await post<{ token: string }>("/auth/sign-in/finish", { handle, surface });
  return token;
}

/** Starts linking the provider account to the signed-in viewer (portal token). */
export async function startSSOLink(token: string, provider: string): Promise<void> {
  const { url } = await post<{ url: string }>(
    `/me/sign-in/${encodeURIComponent(provider)}/link`,
    {},
    token,
  );
  try {
    sessionStorage.setItem(LINK_KEY, "1");
  } catch {
    // The portal then treats the return as a sign-in, which fails safely.
  }
  rememberProvider(provider);
  window.location.assign(url);
}

/** True once, when this tab comes back from linking an account. */
export function takeSSOLinkPending(): boolean {
  try {
    const pending = sessionStorage.getItem(LINK_KEY) === "1";
    sessionStorage.removeItem(LINK_KEY);
    return pending;
  } catch {
    return false;
  }
}

export async function finishSSOLink(token: string, handle: string): Promise<void> {
  await post("/me/sign-in/link/finish", { handle }, token);
}

export async function unlinkSSO(token: string): Promise<void> {
  await post("/me/sign-in/unlink", {}, token);
}

/**
 * Ends the session on the server and returns where the browser goes next:
 * the provider's sign-out page when the plugin gave one, otherwise the
 * local sign-in form (never straight back into an automatic sign-in).
 */
export async function signOutSSO(surface: SSOSurface, token: string): Promise<string> {
  const fallback = signedOutURL();
  try {
    const { url } = await post<{ url: string }>("/auth/sign-in/sign-out", { surface }, token);
    return url || fallback;
  } catch {
    return fallback;
  }
}

/** The current page with ?local=1, so it shows the sign-in form. */
export function signedOutURL(location: Location = window.location): string {
  const params = new URLSearchParams(location.search);
  params.delete("open");
  params.set("local", "1");
  return `${location.pathname}?${params.toString()}`;
}

/**
 * Adds ?local=1 to the address without leaving the page, after Ether
 * refused a provider account, so a reload shows the form instead of
 * trying the same account again.
 */
export function stayLocal(location: Location = window.location) {
  const params = new URLSearchParams(location.search);
  if (params.has("local")) return;
  params.set("local", "1");
  window.history.replaceState(
    window.history.state,
    "",
    `${location.pathname}?${params.toString()}${location.hash}`,
  );
}

/** A sentence for a failed sign-in, by error code. */
export function ssoErrorMessage(code: string, provider: string): string {
  switch (code) {
    case "cancelled":
      return t("Signing in with {provider} was cancelled.", { provider });
    case "expired":
      return t("That sign-in expired. Try again.");
    case "not_linked":
      return t(
        "That {provider} account has no access here. Ask the owner, or sign in another way.",
        {
          provider,
        },
      );
    case "not_owner":
      return t("That {provider} account can't open the console.", { provider });
    case "identity_conflict":
      return t("That {provider} account can't be linked to you. Ask the owner.", { provider });
    case "sign_in_unavailable":
      return t("{provider} couldn't be reached. Try again later.", { provider });
    default:
      return t("Signing in with {provider} didn't finish. Try again.", { provider });
  }
}
