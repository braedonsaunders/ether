// Directory presets, ported from silo-plugin-auth-ldap. A preset supplies a
// default for every account and group setting left blank; an explicit value
// always wins.

export type GroupSource = "memberof" | "search" | "none";

export interface Preset {
  label: string;
  userFilter: string;
  usernameAttribute: string;
  emailAttribute: string;
  displayNameAttribute: string;
  uniqueIdAttribute: string;
  groupSource: GroupSource;
  membershipAttribute: string;
  groupFilter: string;
  groupNameAttribute: string;
  /** A permanent ID that a group search also reads, when the server has one. */
  groupIdAttribute: string;
  /** Rejects ldap:// addresses (Kanidm serves LDAPS only). */
  requireLDAPS?: boolean;
  /** The server refuses StartTLS (lldap, the authentik outpost). */
  noStartTLS?: boolean;
  /**
   * The directory assigns uniqueIdAttribute and never reuses a value, beyond
   * the standard attributes in serverAssignedIDs.
   */
  serverAssignedID?: boolean;
  /**
   * Group names are unique across the whole directory. Elsewhere a name is
   * unique only within its container, so admin groups must be full DNs.
   */
  uniqueGroupNames?: boolean;
}

// The three common static group shapes, so a directory without the memberOf
// overlay still resolves groups.
const staticGroups =
  "(|(&(objectClass=groupOfNames)(member={dn}))" +
  "(&(objectClass=groupOfUniqueNames)(uniqueMember={dn}))" +
  "(&(objectClass=posixGroup)(memberUid={username})))";

const base: Preset = {
  label: "Generic LDAP",
  userFilter: "(&(objectClass=person)(uid={username}))",
  usernameAttribute: "uid",
  emailAttribute: "mail",
  displayNameAttribute: "displayName",
  uniqueIdAttribute: "entryUUID",
  groupSource: "memberof",
  membershipAttribute: "memberOf",
  groupFilter: staticGroups,
  groupNameAttribute: "cn",
  groupIdAttribute: "entryUUID",
};

export const presets: Record<string, Preset> = {
  generic: base,
  lldap: {
    ...base,
    label: "lldap",
    groupFilter: "(&(objectClass=groupOfUniqueNames)(uniqueMember={dn}))",
    noStartTLS: true,
    uniqueGroupNames: true,
  },
  authentik: {
    ...base,
    label: "authentik LDAP outpost",
    userFilter: "(&(objectClass=user)(cn={username}))",
    usernameAttribute: "cn",
    // A stable hash of the account's primary key.
    uniqueIdAttribute: "uid",
    serverAssignedID: true,
    groupFilter: "(&(objectClass=group)(member={dn}))",
    noStartTLS: true,
    uniqueGroupNames: true,
  },
  ad: {
    ...base,
    label: "Active Directory / Samba",
    userFilter:
      "(&(objectCategory=person)(objectClass=user)(sAMAccountName={username}))",
    usernameAttribute: "sAMAccountName",
    uniqueIdAttribute: "objectGUID",
    // memberOf lists direct memberships only. The group search follows
    // nesting on the server.
    groupSource: "search",
    groupIdAttribute: "objectGUID",
    groupFilter: "(&(objectClass=group)(member:1.2.840.113556.1.4.1941:={dn}))",
  },
  freeipa: {
    ...base,
    label: "FreeIPA",
    uniqueIdAttribute: "ipaUniqueID",
    groupFilter: "(&(objectClass=groupOfNames)(member={dn}))",
    uniqueGroupNames: true,
  },
  openldap: {
    ...base,
    label: "OpenLDAP",
    userFilter: "(&(objectClass=inetOrgPerson)(uid={username}))",
    displayNameAttribute: "cn",
    // Works with or without the memberOf overlay.
    groupSource: "search",
  },
  kanidm: {
    ...base,
    label: "Kanidm",
    userFilter: "(&(class=person)(name={username}))",
    usernameAttribute: "name",
    displayNameAttribute: "displayname",
    uniqueIdAttribute: "uuid",
    serverAssignedID: true,
    membershipAttribute: "memberof",
    groupFilter: "(&(class=group)(member={dn}))",
    groupNameAttribute: "name",
    requireLDAPS: true,
    uniqueGroupNames: true,
  },
  glauth: {
    ...base,
    label: "GLAuth",
    userFilter: "(&(objectClass=posixAccount)(uid={username}))",
    displayNameAttribute: "cn",
    // GLAuth has no server-assigned ID. A uidNumber must never be reused, or
    // its next holder inherits the old Ether viewer.
    uniqueIdAttribute: "uidNumber",
    groupFilter: "(&(objectClass=posixGroup)(memberUid={username}))",
    uniqueGroupNames: true,
  },
};

/** Set by the directory when an entry is created and never reused. */
export const serverAssignedIDs = new Set([
  "entryuuid",
  "objectguid",
  "ipauniqueid",
  "nsuniqueid",
]);
