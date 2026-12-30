import type { Server } from "./connection";
import { asciiEqualFold, parseDN, type DN } from "./dn";
import { compileFilter } from "./filter";
import {
  presets,
  serverAssignedIDs,
  type GroupSource,
  type Preset,
} from "./presets";

export const usernamePlaceholder = "{username}";
export const dnPlaceholder = "{dn}";

/** An allowed or admin group: a full DN, or a bare name. */
export interface GroupRef {
  raw: string;
  dn: DN | null;
}

export interface Problem {
  /** The settings field the owner needs to change. */
  key: string;
  message: string;
  /** The value is not filled in yet, rather than wrong. */
  missing?: boolean;
}

export interface Settings {
  preset: Preset;
  activeDirectory: boolean;
  openLDAP: boolean;
  skipVerify: boolean;
  servers: Server[];
  startTLS: boolean;
  bindDN: string;
  bindPassword: string;
  requestTimeoutMs: number;
  userBase: string;
  userFilter: string;
  /** Attributes the account filter compares with {username} for equality. */
  assertionAttributes: string[];
  usernameAttribute: string;
  emailAttribute: string;
  displayNameAttribute: string;
  uniqueIdAttribute: string;
  uniqueIdServerAssigned: boolean;
  groupSource: GroupSource;
  membershipAttribute: string;
  groupBase: string;
  groupFilter: string;
  /** Which entries count as groups, without a membership test. */
  groupClassFilter: string;
  groupNameAttribute: string;
  nestedGroups: boolean;
  allowedGroups: GroupRef[];
  adminGroups: GroupRef[];
  testUsername: string;
  problems: Problem[];
}

type Raw = Record<string, unknown>;

const text = (raw: Raw, key: string) =>
  typeof raw[key] === "string" ? (raw[key] as string).trim() : "";

/** Splits on newlines only: group DNs contain commas. */
const lines = (value: string) =>
  value
    .split("\n")
    .map((line) => line.trim())
    .filter(Boolean);

const errorText = (error: unknown) =>
  error instanceof Error ? error.message : String(error);

function parseServer(raw: string): Server {
  if (/\s/.test(raw))
    throw new Error("must not contain spaces; put one address per line");
  const match = /^(ldaps?):\/\/([^/?#]*)(.*)$/i.exec(raw);
  if (!match) throw new Error("must start with ldap:// or ldaps://");
  const authority = match[2]!;
  if (raw.includes("@"))
    throw new Error("must not contain a user name or password");
  if (match[3] !== "" && match[3] !== "/")
    throw new Error(
      "must not contain a DN or query; set the search base separately",
    );
  if (!authority.startsWith("[") && authority.split(":").length > 2)
    throw new Error("put IPv6 addresses in brackets, such as ldap://[fd00::1]");
  const host = /^(\[[a-f0-9:.]+\]|[\p{L}\p{N}._-]+)(?::(\d{1,5}))?$/iu.exec(
    authority,
  );
  if (!host) throw new Error("needs one host name; put one address per line");
  const tls = match[1]!.toLowerCase() === "ldaps";
  const port = Number(host[2] ?? (tls ? 636 : 389));
  if (port < 1 || port > 65535) throw new Error("has an invalid port");
  return { tls, address: host[1]!.toLowerCase() + ":" + port };
}

/** Checks that a filter names a placeholder and compiles once it is filled. */
function filterProblem(template: string, placeholders: string[]): string {
  if (!placeholders.some((p) => template.includes(p)))
    return "must contain " + placeholders.join(" or ");
  let probe = template;
  for (const p of placeholders) probe = probe.split(p).join("probe");
  try {
    compileFilter(probe);
    return "";
  } catch (error) {
    return errorText(error);
  }
}

const attributeName = /^[A-Za-z0-9][A-Za-z0-9._;-]*$/;

function assertionAttributes(filter: string): string[] {
  const found: string[] = [];
  const pattern = /\(([A-Za-z0-9][A-Za-z0-9._;-]*)=\{username\}\)/g;
  for (const match of filter.matchAll(pattern))
    if (!found.some((name) => asciiEqualFold(name, match[1]!)))
      found.push(match[1]!);
  return found;
}

/**
 * The Active Directory and OpenLDAP filters keep the rule of version 1: the
 * sign-in name field must match exactly, whatever else the filter says. For
 * the other types, a filter with {username} is used as written.
 */
function accountFilter(
  raw: Raw,
  presetID: string,
  preset: Preset,
  login: string,
): { userFilter: string; userFilterKey: string } {
  const exact = "(" + login + "=" + usernamePlaceholder + ")";
  if (presetID === "ad" || presetID === "openldap") {
    const key = presetID === "ad" ? "adUserFilter" : "openLDAPUserFilter";
    const accounts =
      text(raw, key) ||
      (presetID === "ad"
        ? "(&(objectCategory=person)(objectClass=user))"
        : "(objectClass=inetOrgPerson)");
    return { userFilter: "(&" + exact + accounts + ")", userFilterKey: key };
  }
  const own = text(raw, "userFilter");
  return {
    userFilter: !own
      ? preset.userFilter
      : own.includes(usernamePlaceholder)
        ? own
        : "(&" + exact + own + ")",
    userFilterKey: "userFilter",
  };
}

/** A group filter without {dn} or {username} gets the membership test added. */
function membershipFilter(raw: Raw, presetID: string, preset: Preset) {
  const key =
    presetID === "ad"
      ? "adGroupFilter"
      : presetID === "openldap"
        ? "openLDAPGroupFilter"
        : "groupFilter";
  const own = text(raw, key);
  const complete =
    own.includes(dnPlaceholder) || own.includes(usernamePlaceholder);
  const member =
    presetID === "ad"
      ? "(member:1.2.840.113556.1.4.1941:=" + dnPlaceholder + ")"
      : "(|(member=" + dnPlaceholder + ")(uniqueMember=" + dnPlaceholder + "))";
  return {
    groupFilterKey: key,
    groupFilter: !own
      ? preset.groupFilter
      : complete
        ? own
        : "(&" + own + member + ")",
    groupClassFilter:
      own && !complete
        ? own
        : presetID === "ad"
          ? "(objectClass=group)"
          : "(|(objectClass=groupOfNames)(objectClass=groupOfUniqueNames))",
  };
}

/**
 * Turns the saved settings into Settings. It never throws: anything missing or
 * wrong is listed in problems, so sign-in can refuse and the setup test can
 * say what to fix.
 */
export function parseSettings(raw: Raw, bindPassword: string): Settings {
  const problems: Problem[] = [];
  const problem = (key: string, message: string) =>
    void problems.push({ key, message });
  const missing = (key: string, message: string) =>
    void problems.push({ key, message, missing: true });

  const presetID = text(raw, "preset") || "ad";
  const preset = Object.hasOwn(presets, presetID)
    ? presets[presetID]!
    : presets.ad!;
  if (!Object.hasOwn(presets, presetID))
    problem("preset", "Choose a directory type from the list");

  // Connection. A rejected line is named by its position only, because it may
  // hold a password.
  const servers: Server[] = [];
  const addresses = lines(text(raw, "directoryAddress"));
  addresses.forEach((line, i) => {
    try {
      servers.push(parseServer(line));
    } catch (error) {
      problem(
        "directoryAddress",
        "Server address " + (i + 1) + " " + errorText(error),
      );
    }
  });
  if (!addresses.length)
    missing("directoryAddress", "Enter at least one server address");
  const startTLS = text(raw, "ldapEncryption") !== "none";
  if (servers.some((server) => !server.tls)) {
    if (preset.requireLDAPS)
      problem(
        "directoryAddress",
        preset.label + " accepts only ldaps:// addresses",
      );
    else if (startTLS && preset.noStartTLS)
      problem(
        "directoryAddress",
        preset.label +
          " does not support StartTLS; use an ldaps:// address, or turn off encryption for ldap:// on a trusted network",
      );
  }
  const ca = text(raw, "certificateAuthority");
  if (
    ca &&
    !/-----BEGIN CERTIFICATE-----[\s\S]+-----END CERTIFICATE-----/.test(ca)
  )
    problem("certificateAuthority", "This is not a PEM certificate");
  // The bind name is not checked as a DN: Active Directory also accepts a
  // user principal name such as svc-ether@corp.example.
  const bindDN = text(raw, "bindDN");
  if (bindDN && !bindPassword)
    missing("bindPassword", "Enter the search account's password");
  const seconds =
    raw.requestTimeout === undefined ||
    raw.requestTimeout === "" ||
    raw.requestTimeout === null
      ? 5
      : Number(raw.requestTimeout);
  const timeoutOK = seconds >= 1 && seconds <= 5;
  if (!timeoutOK) problem("requestTimeout", "Enter 1 to 5 seconds");

  // Accounts.
  const userBase = text(raw, "userBase");
  if (!userBase) missing("userBase", "Enter where to look for accounts");
  else if (!parseDN(userBase))
    problem("userBase", "This is not a full directory name (DN)");
  const attribute = (key: string, fallback: string) => {
    // "auto" is the saved default of the ID field in version 1.
    const saved = text(raw, key);
    const value = (saved === "auto" ? "" : saved) || fallback;
    if (!attributeName.test(value))
      problem(key, "This is not a valid attribute name");
    return value;
  };
  const usernameAttribute = attribute(
    "loginAttribute",
    preset.usernameAttribute,
  );
  const { userFilter, userFilterKey } = accountFilter(
    raw,
    presetID,
    preset,
    usernameAttribute,
  );
  const badUserFilter = filterProblem(userFilter, [usernamePlaceholder]);
  if (badUserFilter)
    problem(userFilterKey, "The account filter " + badUserFilter);
  const emailAttribute = attribute("emailAttribute", preset.emailAttribute);
  const displayNameAttribute = attribute(
    "nameAttribute",
    preset.displayNameAttribute,
  );
  const uniqueIdAttribute = attribute("idAttribute", preset.uniqueIdAttribute);

  // Groups.
  const source = text(raw, "groupSource") || "default";
  let groupSource = preset.groupSource;
  if (source === "memberof" || source === "search" || source === "none")
    groupSource = source;
  else if (source !== "default")
    problem("groupSource", "Choose where to read groups from");
  const membershipAttribute =
    groupSource === "memberof"
      ? attribute("membershipAttribute", preset.membershipAttribute)
      : preset.membershipAttribute;
  const groupBase = text(raw, "groupBase") || userBase;
  const { groupFilter, groupClassFilter, groupFilterKey } = membershipFilter(
    raw,
    presetID,
    preset,
  );
  let groupNameAttribute = preset.groupNameAttribute;
  if (groupSource === "search") {
    if (groupBase && !parseDN(groupBase))
      problem("groupBase", "This is not a full directory name (DN)");
    const bad = filterProblem(groupFilter, [
      dnPlaceholder,
      usernamePlaceholder,
    ]);
    if (bad) problem(groupFilterKey, "The group filter " + bad);
    groupNameAttribute = attribute(
      "groupNameAttribute",
      preset.groupNameAttribute,
    );
  }
  // A line with "=" is a DN; anything else is a group name.
  const refs = (key: string): GroupRef[] =>
    lines(text(raw, key)).map((line) => {
      const dn = line.includes("=") ? parseDN(line) : null;
      if (line.includes("=") && !dn)
        problem(
          key,
          JSON.stringify(line) + " is not a full directory name (DN)",
        );
      return { raw: line, dn };
    });
  const allowedGroups = refs("allowedGroups");
  const adminGroups = refs("adminGroups");
  if (groupSource === "none") {
    if (allowedGroups.length)
      problem(
        "allowedGroups",
        "Allowed groups need a group source; choose one or clear this list",
      );
    if (adminGroups.length)
      problem(
        "adminGroups",
        "Admin groups need a group source; choose one or clear this list",
      );
  } else if (!preset.uniqueGroupNames) {
    // A bare name matches a group of that name in any container, so anyone
    // who can create a group elsewhere could make themselves an admin.
    const bare = adminGroups.find((ref) => !ref.raw.includes("="));
    if (bare)
      problem(
        "adminGroups",
        JSON.stringify(bare.raw) +
          " is a group name; with " +
          preset.label +
          ", list admin groups as full DNs, because names are unique only within their container",
      );
  }

  return {
    preset,
    activeDirectory: preset === presets.ad,
    openLDAP: preset === presets.openldap,
    skipVerify: raw.skipVerify === true,
    servers,
    startTLS,
    bindDN,
    bindPassword,
    requestTimeoutMs: (timeoutOK ? seconds : 5) * 1000,
    userBase,
    userFilter,
    assertionAttributes: assertionAttributes(userFilter),
    usernameAttribute,
    emailAttribute,
    displayNameAttribute,
    uniqueIdAttribute,
    uniqueIdServerAssigned:
      serverAssignedIDs.has(uniqueIdAttribute.toLowerCase()) ||
      (!!preset.serverAssignedID &&
        asciiEqualFold(uniqueIdAttribute, preset.uniqueIdAttribute)),
    groupSource,
    membershipAttribute,
    groupBase,
    groupFilter,
    groupClassFilter,
    groupNameAttribute,
    nestedGroups: raw.nestedGroups !== false,
    allowedGroups,
    adminGroups,
    testUsername: text(raw, "testUsername"),
    problems,
  };
}

export const problemSummary = (problems: Problem[]) =>
  problems.map((p) => p.message).join("; ");
