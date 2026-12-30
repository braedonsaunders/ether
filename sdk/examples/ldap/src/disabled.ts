// Directory flags that mark an account disabled, ported from
// silo-plugin-auth-ldap. Servers ignore requested attributes they don't know.
import type { Entry } from "./connection";

export const statusAttributes = [
  "userAccountControl", // Active Directory, Samba
  "accountExpires", // Active Directory, Samba
  "nsAccountLock", // FreeIPA, 389 Directory Server
  "ak-active", // authentik LDAP outpost
  "pwdAccountLockedTime", // OpenLDAP ppolicy
  "accountStatus", // GLAuth
  "account_expire", // Kanidm (RFC 3339)
  "account_valid_from", // Kanidm (RFC 3339)
];

const day = (ms: number) => new Date(ms).toISOString().slice(0, 10);

/** Active Directory's accountExpires: 100 ns intervals since 1601 (UTC). */
function adExpiry(value: string): number | null {
  // 0 and 0x7FFFFFFFFFFFFFFF mean "never".
  if (!/^\d+$/.test(value) || value === "9223372036854775807") return null;
  const ticks = Number(value);
  const ms = ticks / 1e4 - 11_644_473_600_000;
  // Dates past year 9999 are not real expiry dates.
  return ticks > 0 && ms < 253_402_300_800_000 ? ms : null;
}

function rfc3339(value: string): number | null {
  if (
    !/^\d{4}-\d\d-\d\d[Tt]\d\d:\d\d:\d\d(\.\d+)?([Zz]|[+-]\d\d:\d\d)$/.test(
      value,
    )
  )
    return null;
  // Engines accept at most milliseconds.
  const ms = Date.parse(value.replace(/(\.\d{3})\d+/, "$1").toUpperCase());
  return Number.isNaN(ms) ? null : ms;
}

/**
 * Says why the directory marks an entry disabled, or "". Temporary lockouts
 * after failed passwords are left out: anyone who can guess a sign-in name
 * could otherwise end that person's sessions.
 */
export function disabledReason(entry: Entry, now: number): string {
  const value = (name: string) => entry.value(name).trim();
  const control = value("userAccountControl");
  if (/^-?\d+$/.test(control) && Number(control) & 2)
    return "userAccountControl has ACCOUNTDISABLE set";
  if (value("nsAccountLock").toLowerCase() === "true")
    return "nsAccountLock is TRUE";
  if (value("ak-active").toLowerCase() === "false") return "ak-active is FALSE";
  if (value("pwdAccountLockedTime") === "000001010000Z")
    return "pwdAccountLockedTime marks an administrative lock";
  if (value("accountStatus").toLowerCase() === "inactive")
    return "accountStatus is inactive";
  const expires = adExpiry(value("accountExpires"));
  if (expires !== null && expires <= now)
    return "accountExpires passed on " + day(expires);
  const kanidmExpires = rfc3339(value("account_expire"));
  if (kanidmExpires !== null && kanidmExpires <= now)
    return "account_expire passed on " + day(kanidmExpires);
  const validFrom = rfc3339(value("account_valid_from"));
  if (validFrom !== null && validFrom > now)
    return "account_valid_from is " + day(validFrom);
  return "";
}
