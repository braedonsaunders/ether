// Group matching and the allowed/admin rules, ported from
// silo-plugin-auth-ldap.
import type { GroupRef, Settings } from "./config";
import { asciiEqualFold, canonicalDN, parseDN, type DN } from "./dn";

export interface DirectoryGroup {
  dn: DN | null;
  /** Shown to the owner. A Kanidm "@domain" suffix is removed. */
  name: string;
  /** The first RDN value as written. */
  rawName: string;
  /** The permanent ID from a group search, or "". */
  uuid: string;
}

/**
 * Groups this plugin adds itself, so Viewers > Access can map "passed the
 * allowed groups" and "is an admin" the way Silo's managed role does.
 */
export const memberGroup = "ldap:member";
export const adminGroup = "ldap:admin";

/** Builds a group from a memberOf value. A value that is no DN is a name. */
export function groupFromDN(value: string): DirectoryGroup {
  const dn = parseDN(value);
  const first = dn?.[0]?.[0];
  if (!first) return { dn: null, name: value, rawName: value, uuid: "" };
  const at = first.value.lastIndexOf("@");
  return {
    dn,
    uuid: "",
    rawName: first.value,
    name:
      asciiEqualFold(first.type, "spn") && at > 0
        ? first.value.slice(0, at)
        : first.value,
  };
}

export function matches(group: DirectoryGroup, ref: GroupRef): boolean {
  if (ref.dn)
    return !!group.dn && canonicalDN(ref.dn) === canonicalDN(group.dn);
  return (
    asciiEqualFold(ref.raw, group.name) ||
    asciiEqualFold(ref.raw, group.rawName)
  );
}

export interface Gate {
  allowed: boolean;
  admin: boolean;
}

/**
 * An empty allowed list lets everyone in. Members of an admin group always
 * pass.
 */
export function applyGate(s: Settings, groups: DirectoryGroup[]): Gate {
  const inAny = (refs: GroupRef[]) =>
    refs.some((ref) => groups.some((group) => matches(group, ref)));
  const admin = inAny(s.adminGroups);
  return {
    admin,
    allowed: !s.allowedGroups.length || admin || inAny(s.allowedGroups),
  };
}

export interface EtherGroup {
  id: string;
  name: string;
}

/**
 * The group's ID for Ether: its canonical DN, or its raw name where the
 * directory keeps names unique. "" when it has neither.
 */
export const stableID = (s: Settings, group: DirectoryGroup) =>
  group.dn
    ? canonicalDN(group.dn)
    : s.preset.uniqueGroupNames
      ? group.rawName
      : "";

const reserved = (value: string) =>
  value.trim().toLowerCase() === memberGroup ||
  value.trim().toLowerCase() === adminGroup;

/** Adds the two rule groups. No directory group can pass itself off as one. */
export function etherGroups(directory: EtherGroup[], gate: Gate): EtherGroup[] {
  return [
    ...(gate.admin ? [{ id: adminGroup, name: adminGroup }] : []),
    ...(gate.allowed ? [{ id: memberGroup, name: memberGroup }] : []),
    ...directory
      .filter((group) => !reserved(group.id))
      .map((group) =>
        reserved(group.name) ? { ...group, name: group.id } : group,
      )
      .sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0)),
  ];
}
