import { parseSettings, type Settings } from "./config";
import { find, lookup, verify, type Answer } from "./provider";
import { testStep, type Step } from "./setup";

declare const ether: {
  settings: { get(): Record<string, unknown> };
  secret: { get(name: string): string };
};

interface Request {
  method: string;
  path: string;
  body?: unknown;
}

const setupPath = "/ether/v1/setup/";

function currentSettings(): Settings {
  const raw = ether.settings.get() ?? {};
  let password = "";
  // Asking for a secret that was never saved is an error.
  if (typeof raw.bindDN === "string" && raw.bindDN.trim())
    try {
      password = ether.secret.get("bindPassword") ?? "";
    } catch {
      // Reported as a missing password.
    }
  return parseSettings(raw, password);
}

function signIn(operation: string, input: Record<string, unknown>) {
  let run: () => Answer;
  if (operation === "verify") run = () => verify(currentSettings, input);
  else if (operation === "find") run = () => find(currentSettings, input);
  else if (operation === "lookup") run = () => lookup(currentSettings, input);
  else return { status: 404, body: "" };
  // Ether discards log lines from sign-in calls, so a refusal's reason is shown
  // by the connection test with a test sign-in name instead.
  try {
    return { status: 200, body: run().identity };
  } catch {
    return { status: 503, body: "" };
  }
}

export function handle(req: Request) {
  if (req.method === "GET" && req.path === "/ether/health")
    return { status: 200, body: { status: "ok" } };
  if (req.method !== "POST") return { status: 404, body: "" };
  const input =
    req.body && typeof req.body === "object"
      ? (req.body as Record<string, unknown>)
      : {};

  if (req.path === "/ether/configure") {
    // Setup saves one step at a time, so refuse wrong values but not gaps.
    const password =
      typeof input.bindPassword === "string" ? input.bindPassword : "";
    const wrong = parseSettings(input, password).problems.filter(
      (p) => !p.missing,
    );
    return {
      status: 200,
      body: {
        errors: Object.fromEntries(wrong.map((p) => [p.key, p.message])),
      },
    };
  }
  if (req.path === "/ether/test") {
    // The Test button on the settings page: every check in one go.
    const { ok, detail } = testStep("groups", currentSettings());
    return { status: 200, body: { ok, message: detail } };
  }
  if (req.path.startsWith("/ether/sign-in/"))
    return signIn(req.path.slice("/ether/sign-in/".length), input);
  const step = req.path.startsWith(setupPath)
    ? req.path.slice(setupPath.length)
    : "";
  if (step === "connection" || step === "accounts" || step === "groups")
    return {
      status: 200,
      body: testStep(step satisfies Step, currentSettings()),
    };
  return { status: 404, body: "" };
}
