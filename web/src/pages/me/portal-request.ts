import { t } from "../../i18n";
import { signInAdmissionMessage } from "../../lib/sign-in-error";

export class PortalError extends Error {
  code: string;
  constructor(
    code: string,
    message: string,
    readonly fields?: { field: string }[],
  ) {
    super(message);
    this.code = code;
  }
}

/** One call of the viewer portal's own API. */
export async function request<T>(
  path: string,
  token: string,
  body?: unknown,
  method?: "POST" | "PUT" | "DELETE",
  signal?: AbortSignal,
): Promise<T> {
  const res = await fetch(`/ether/api/me${path}`, {
    signal,
    method: method ?? (body === undefined ? "GET" : "POST"),
    headers: {
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(body === undefined ? {} : { "Content-Type": "application/json", "X-Ether-Request": "1" }),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await res.text();
  const data = text
    ? (JSON.parse(text) as { error?: { code?: string; fields?: { field: string }[] } })
    : {};
  if (!res.ok) {
    throw new PortalError(
      data.error?.code ?? "",
      failureMessage(res.status, data.error?.code),
      data.error?.fields,
    );
  }
  return (text ? JSON.parse(text) : undefined) as T;
}

function failureMessage(status: number, code: string | undefined): string {
  const admissionMessage = signInAdmissionMessage(code);
  if (admissionMessage) return admissionMessage;
  if (code === "invite_unavailable")
    return t(
      "This invite link has already been used or has expired. Ask the person who sent it for a new one.",
    );
  if (code === "used")
    return t(
      "This code has already been used to sign in a device. If the TV still isn't signed in, start again on the TV to get a new code.",
    );
  if (code === "expired")
    return t("That code has expired. Get a new one on your TV and try again.");
  if (code === "invalid")
    return t("That code isn't valid. Check the code on your TV and try again.");
  if (status === 429) return t("Too many tries. Wait a moment, then enter the code again.");
  if (status === 401) return t("Sign-in failed. Check your credentials.");
  return t("The request could not be completed. Try again.");
}
