// Turns directory refusals into typed denials, ported from
// silo-plugin-auth-ldap. Ether itself only learns "no" or "unavailable"; the
// connection test shows the reason.
import { Reader } from "./ber";
import { code as result, LDAPError, type Control } from "./connection";

export type DenialCode =
  | "INVALID_CREDENTIALS"
  | "NOT_PERMITTED"
  | "ACCOUNT_DISABLED"
  | "PASSWORD_EXPIRED"
  | "PROVIDER_UNAVAILABLE";

export class Denial extends Error {
  constructor(
    readonly code: DenialCode,
    detail: string,
  ) {
    super(detail);
  }
}

export const unavailable = (what: string, error?: unknown) =>
  new Denial(
    "PROVIDER_UNAVAILABLE",
    error === undefined
      ? what
      : what + ": " + (error instanceof Error ? error.message : String(error)),
  );

// The sub-code Active Directory and Samba put in the message of a failed
// bind, such as "... data 52e, v4563".
const adDenials: Record<string, [DenialCode, string]> = {
  "525": ["INVALID_CREDENTIALS", "user not found"],
  "52e": ["INVALID_CREDENTIALS", "invalid credentials"],
  "530": ["NOT_PERMITTED", "logon not permitted at this time"],
  "531": ["NOT_PERMITTED", "logon not permitted at this workstation"],
  "532": ["PASSWORD_EXPIRED", "password expired"],
  "533": ["ACCOUNT_DISABLED", "account disabled"],
  "568": ["ACCOUNT_DISABLED", "too many security IDs"],
  "701": ["ACCOUNT_DISABLED", "account expired"],
  "773": ["PASSWORD_EXPIRED", "password must be reset"],
  "775": ["ACCOUNT_DISABLED", "account locked out"],
};

const passwordPolicy = "1.3.6.1.4.1.42.2.27.8.5.1";
const passwordExpired = "2.16.840.1.113730.3.4.4";

/**
 * Reads password-policy response controls. They can arrive on a failed bind
 * (OpenLDAP ppolicy) or on a successful one (389 Directory Server and FreeIPA
 * let the bind through so the person can change the password).
 */
export function policyDenial(controls: Control[]): Denial | null {
  for (const control of controls) {
    if (control.oid === passwordExpired)
      return new Denial("PASSWORD_EXPIRED", "the password has expired");
    if (control.oid !== passwordPolicy || !control.value.length) continue;
    const value = new Reader(control.value).child(0x30);
    while (!value.done) {
      const { tag, data } = value.next();
      if (tag !== 0x81) continue;
      if (data[0] === 0)
        return new Denial(
          "PASSWORD_EXPIRED",
          "password policy: password expired",
        );
      if (data[0] === 1)
        return new Denial(
          "ACCOUNT_DISABLED",
          "password policy: account locked",
        );
      if (data[0] === 2)
        return new Denial(
          "PASSWORD_EXPIRED",
          "password policy: password must be changed",
        );
    }
  }
  return null;
}

export function classifyBindError(error: unknown): Denial {
  if (!(error instanceof LDAPError))
    return unavailable("the password check failed", error);
  const policy = policyDenial(error.controls);
  if (policy) return policy;
  const said = error.diagnostic ? " (" + error.diagnostic + ")" : "";
  const lower = error.diagnostic.toLowerCase();
  const has = (...parts: string[]) =>
    parts.some((part) => lower.includes(part));
  switch (error.code) {
    case result.invalidCredentials: {
      const sub = /\bdata ([0-9a-f]{3,8})\b/.exec(lower)?.[1] ?? "";
      const ad = Object.hasOwn(adDenials, sub) ? adDenials[sub] : undefined;
      if (ad) return new Denial(ad[0], ad[1] + " (data " + sub + ")");
      if (
        has(
          "password expired",
          "password has expired",
          "must change",
          "must be changed",
        )
      )
        return new Denial("PASSWORD_EXPIRED", "password expired" + said);
      if (
        has(
          "account inactivated",
          "account is locked",
          "account locked",
          "account disabled",
        )
      )
        return new Denial(
          "ACCOUNT_DISABLED",
          "account disabled or locked" + said,
        );
      return new Denial("INVALID_CREDENTIALS", "wrong password");
    }
    case result.unwillingToPerform:
      // FreeIPA and 389 Directory Server: "Account inactivated".
      return new Denial(
        "ACCOUNT_DISABLED",
        "the directory is unwilling to check this account" + said,
      );
    case result.constraintViolation:
      // 389 Directory Server: "Exceed password retry limit."
      if (has("retry limit", "locked"))
        return new Denial("ACCOUNT_DISABLED", "account locked" + said);
      if (has("expired"))
        return new Denial("PASSWORD_EXPIRED", "password expired" + said);
      break;
    case result.noSuchObject:
    case result.invalidDNSyntax:
      return new Denial(
        "INVALID_CREDENTIALS",
        "the directory does not know this account",
      );
    case result.confidentialityRequired:
    case result.strongAuthRequired:
      return unavailable(
        "the directory requires an encrypted connection; use ldaps:// or StartTLS",
      );
  }
  return unavailable("the password check failed", error);
}
