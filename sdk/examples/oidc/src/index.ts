import { fromBase64, toBase64 } from "./base64";
import {
  complete,
  discover,
  logout,
  lookup,
  readSettings,
  settingsErrors,
  start,
  type Host,
} from "./oidc";

declare const ether: {
  settings: { get(): Record<string, unknown> };
  secret: { get(name: string): string };
  kv: Host["kv"];
  http: {
    fetch(req: {
      method?: string;
      url: string;
      headers?: Record<string, string>;
      body?: string;
    }): {
      status: number;
      body: string;
    };
  };
  crypto: { run(operation: string, ...args: unknown[]): unknown };
};

function clientSecret(): string {
  try {
    return ether.secret.get("clientSecret") ?? "";
  } catch {
    // A public client has no secret.
    return "";
  }
}

function host(): Host {
  return {
    settings: () => readSettings(ether.settings.get(), clientSecret()),
    fetch: (req) => ether.http.fetch({ ...req, headers: { ...req.headers } }),
    kv: ether.kv,
    random: (length) =>
      fromBase64(ether.crypto.run("random", length) as string),
    sha256: (data) =>
      fromBase64(ether.crypto.run("sha256", toBase64(data)) as string),
    rsa256Verify: (n, e, data, signature) =>
      ether.crypto.run(
        "rsa256Verify",
        toBase64(n),
        toBase64(e),
        toBase64(data),
        toBase64(signature),
      ) === true,
    now: () => Date.now(),
  };
}

const routes: Record<string, (body: Record<string, unknown>) => unknown> = {
  // Passwords never reach a redirect provider.
  verify: () => ({ active: false }),
  find: () => ({ active: false }),
  lookup: (body) =>
    lookup(host(), { externalId: String(body.externalId ?? "") }),
  start: (body) =>
    start(host(), {
      callbackUrl: String(body.callbackUrl ?? ""),
      state: String(body.state ?? ""),
    }),
  complete: (body) =>
    complete(host(), {
      callbackUrl: String(body.callbackUrl ?? ""),
      query: (body.query ?? {}) as Record<string, string>,
      data: typeof body.data === "string" ? body.data : undefined,
      signedOutUrl: String(body.signedOutUrl ?? ""),
    }),
  logout: (body) =>
    logout(host(), {
      contentType: String(body.contentType ?? ""),
      body: String(body.body ?? ""),
    }),
};

export function handle(req: { method: string; path: string; body?: unknown }) {
  if (req.method === "GET" && req.path === "/ether/health") {
    return { status: 200, body: { status: "ok" } };
  }
  if (req.method !== "POST") return { status: 404, body: "" };
  const body =
    req.body && typeof req.body === "object"
      ? (req.body as Record<string, unknown>)
      : {};
  if (req.path === "/ether/configure") {
    return {
      status: 200,
      body: { errors: settingsErrors(readSettings(body, "")) },
    };
  }
  if (req.path === "/ether/test") {
    try {
      const h = host();
      const s = h.settings();
      const problems = Object.keys(settingsErrors(s));
      if (problems.length)
        return {
          status: 200,
          body: { ok: false, message: `Check ${problems.join(", ")}.` },
        };
      discover(h, s, true);
      return {
        status: 200,
        body: {
          ok: true,
          message: "The provider's discovery document is usable.",
        },
      };
    } catch (err) {
      return {
        status: 200,
        body: {
          ok: false,
          message:
            err instanceof Error
              ? err.message
              : "The provider could not be reached.",
        },
      };
    }
  }
  const route = req.path.startsWith("/ether/sign-in/")
    ? routes[req.path.slice("/ether/sign-in/".length)]
    : undefined;
  if (!route) return { status: 404, body: "" };
  try {
    return { status: 200, body: route(body) };
  } catch {
    // Never echo provider answers or tokens. Ether treats an error as a
    // temporary failure, and a failed sign-in falls back to the local form.
    return { status: 503, body: "" };
  }
}
