// Run from sdk/examples/ldap: npx tsx --test tests/ldap.test.ts
// Cases follow the test suite of silo-plugin-auth-ldap.
import { deepStrictEqual, equal, match, ok, throws } from "node:assert/strict";
import { test } from "node:test";
import { encode } from "../src/ber";
import { parseSettings } from "../src/config";
import {
  Entry,
  LDAPError,
  type Control,
  type Directory,
  type SearchRequest,
} from "../src/connection";
import { classifyBindError, policyDenial } from "../src/denial";
import { disabledReason } from "../src/disabled";
import { canonicalDN, parseDN, sameDN, withinBase } from "../src/dn";
import { compileFilter, escapeFilter } from "../src/filter";
import { find, lookup, verify } from "../src/provider";
import { testStep } from "../src/setup";
import { uniqueID, uniqueIDAssertion } from "../src/uniqueid";

type Attrs = Record<string, string[]>;
interface Fake {
  entries: { dn: string; password?: string; attrs: Attrs }[];
  binds: string[];
  /** Attributes and entries the search account can't see. */
  hidden: string[];
  /** Mimics the authentik outpost: "\2a" is a wildcard, and presence is always true. */
  authentik?: boolean;
  referrals?: string[];
  bindError?: LDAPError;
  bindControls?: Control[];
  down?: string[];
}

function matches(fake: Fake, attrs: Attrs, filter: string): boolean {
  let i = 0;
  const node = (): boolean => {
    i++; // (
    const op = filter[i]!;
    let result: boolean;
    if ("&|!".includes(op)) {
      i++;
      const parts: boolean[] = [];
      while (filter[i] === "(") parts.push(node());
      result =
        op === "&"
          ? parts.every(Boolean)
          : op === "|"
            ? parts.some(Boolean)
            : !parts[0];
    } else {
      const end = filter.indexOf(")", i);
      const [, name, rule, raw] = /^([^:=]+)(:[^=]+:)?=(.*)$/.exec(
        filter.slice(i, end),
      )!;
      i = end;
      const values =
        attrs[
          Object.keys(attrs).find(
            (k) => k.toLowerCase() === name!.toLowerCase(),
          ) ?? ""
        ] ?? [];
      const plain = raw!.replace(/\\([\da-f]{2})/gi, (_, h) =>
        String.fromCharCode(parseInt(h, 16)),
      );
      if (raw === "*" && !rule) result = fake.authentik || values.length > 0;
      else if (fake.authentik && plain.includes("*"))
        result = values.some((v) => v.startsWith(plain.split("*")[0]!));
      else result = values.some((v) => v.toLowerCase() === plain.toLowerCase());
    }
    i++; // )
    return result;
  };
  return node();
}

function directory(fake: Fake): Directory {
  return {
    close() {},
    bind(dn, password) {
      fake.binds.push(dn);
      if (dn === "cn=svc") return [];
      if (fake.bindError) throw fake.bindError;
      if (fake.entries.find((e) => e.dn === dn)?.password !== password)
        throw new LDAPError(49, "");
      return fake.bindControls ?? [];
    },
    search({ base, scope, filter, limit = 0 }: SearchRequest) {
      compileFilter(filter); // Every filter must also encode.
      const seen = fake.entries.filter((e) => !fake.hidden.includes(e.dn));
      const visible = seen.map((e) => ({
        dn: e.dn,
        attrs: Object.fromEntries(
          Object.entries({ objectClass: ["top"], ...e.attrs }).filter(
            ([k]) => !fake.hidden.includes(k),
          ),
        ),
      }));
      const toEntry = (e: { dn: string; attrs: Attrs }) => {
        const entry = new Entry(e.dn);
        for (const [k, v] of Object.entries(e.attrs))
          entry.add(k, v.map(encode));
        return entry;
      };
      if (scope === "base") {
        const top = { objectClass: ["top"] };
        const hit = [
          { dn: people, attrs: top },
          { dn: groups, attrs: top },
          ...visible,
        ].find((e) => sameDN(e.dn, base));
        if (!hit) throw new LDAPError(32, "");
        return {
          entries: matches(fake, hit.attrs, filter) ? [toEntry(hit)] : [],
          referrals: [],
        };
      }
      const found = visible.filter(
        (e) => e.dn.endsWith(base) && matches(fake, e.attrs, filter),
      );
      return {
        entries: (limit ? found.slice(0, limit) : found).map(toEntry),
        referrals: fake.referrals ?? [],
      };
    },
  };
}

const people = "ou=people,dc=x";
const groups = "ou=groups,dc=x";
const users = "cn=users," + groups;
const admins = "cn=admins," + groups;
const person = (uid: string, attrs: Attrs = {}) => ({
  dn: "uid=" + uid + "," + people,
  password: uid + "pw",
  attrs: {
    objectClass: ["person", "inetOrgPerson"],
    uid: [uid],
    entryUUID: ["id-" + uid],
    ...attrs,
  },
});

function lab(
  extra: Partial<Fake> = {},
  settings: Record<string, unknown> = {},
) {
  const fake: Fake = {
    binds: [],
    hidden: [],
    entries: [
      person("alice", {
        memberOf: [users],
        displayName: ["Alice"],
        mail: ["a@x"],
      }),
      person("bob", { memberOf: [admins] }),
    ],
    ...extra,
  };
  const s = () =>
    parseSettings(
      {
        preset: "generic",
        directoryAddress: "ldaps://a\nldaps://b",
        bindDN: "cn=svc",
        userBase: people,
        ...settings,
      },
      "svcpw",
    );
  const open = (server: { address: string }) => {
    if (fake.down?.includes(server.address)) throw new Error("down");
    return directory(fake);
  };
  return {
    fake,
    s,
    verify: (username: string, password: string) =>
      verify(s, { username, password }, open),
    find: (username: string) => find(s, { username }, open),
    lookup: (externalId: string) => lookup(s, { externalId }, open),
    test: () => testStep("groups", s(), open),
  };
}
const refused = { active: false };
const unavailable = { code: "PROVIDER_UNAVAILABLE" };

test("sign-in returns the account and its groups", () => {
  deepStrictEqual(lab().verify("alice", "alicepw").identity, {
    active: true,
    externalId: "id-alice",
    displayName: "Alice",
    email: "a@x",
    groups: [
      { id: "ldap:member", name: "ldap:member" },
      { id: users, name: "users" },
    ],
  });
  equal(lab().verify("alice", "nope").denial?.code, "INVALID_CREDENTIALS");
});

test("sign-in and re-check describe the account the same way", () => {
  const l = lab();
  deepStrictEqual(
    l.lookup("id-alice").identity,
    l.verify("alice", "alicepw").identity,
  );
  deepStrictEqual(
    l.find("alice").identity,
    l.verify("alice", "alicepw").identity,
  );
});

test("an empty password never reaches the directory", () => {
  const l = lab();
  deepStrictEqual(l.verify("alice", "").identity, refused);
  deepStrictEqual(l.fake.binds, []);
});

test("sign-in names stay inside the filter", () => {
  const l = lab();
  for (const name of ["al*", "*", "*)(uid=alice", "alice\0", "x".repeat(300)])
    deepStrictEqual(l.verify(name, "alicepw").identity, refused);
  equal(escapeFilter("a*)(x=\0ü"), "a\\2a\\29\\28x=\\00\\c3\\bc");
});

test("results are compared again when the server undoes the escaping", () => {
  const l = lab({ authentik: true });
  deepStrictEqual(l.verify("al*", "alicepw").identity, refused);
  equal(l.verify("alice", "alicepw").identity.active, true);
});

test("allowed and admin groups decide access", () => {
  const rules = { allowedGroups: users, adminGroups: "CN=Admins, " + groups };
  const l = lab({}, rules);
  l.fake.entries.push(person("carol", { memberOf: ["cn=other," + groups] }));
  equal(l.verify("alice", "alicepw").identity.active, true);
  const bob = l.verify("bob", "bobpw").identity;
  deepStrictEqual(bob.active && bob.groups.map((g) => g.id), [
    "ldap:admin",
    "ldap:member",
    admins,
  ]);
  equal(l.verify("carol", "carolpw").denial?.code, "NOT_PERMITTED");
  deepStrictEqual(l.lookup("id-carol").identity, refused);
  // The wrong password says nothing about the group rules.
  equal(l.verify("carol", "nope").denial?.code, "INVALID_CREDENTIALS");
});

test("a group can't pass itself off as another", () => {
  const l = lab({}, { preset: "lldap", adminGroups: "silo-admins" });
  l.fake.entries = [
    person("eve", {
      memberOf: [
        "cn=ſilo-admins," + groups,
        "cn=ldap:admin," + groups,
        "LDAP:Admin",
      ],
    }),
  ];
  const eve = l.verify("eve", "evepw").identity;
  ok(eve.active);
  ok(
    !eve.groups.some(
      (g) => /^ldap:admin$/i.test(g.id) || /^ldap:admin$/i.test(g.name),
    ),
  );
});

test("admin groups need full DNs unless names are unique", () => {
  const keys = (raw: Record<string, unknown>) =>
    parseSettings(
      { directoryAddress: "ldaps://a", userBase: people, ...raw },
      "",
    ).problems.map((p) => p.key);
  deepStrictEqual(keys({ preset: "openldap", adminGroups: "admins" }), [
    "adminGroups",
  ]);
  deepStrictEqual(keys({ preset: "freeipa", adminGroups: "admins" }), []);
  deepStrictEqual(keys({ preset: "openldap", adminGroups: admins }), []);
});

test("a disabled account is reported only after its password is proven", () => {
  const l = lab();
  l.fake.entries.push(
    person("dan", { memberOf: [users], nsAccountLock: ["TRUE"] }),
  );
  deepStrictEqual(l.verify("dan", "danpw").identity, {
    active: false,
    externalId: "id-dan",
  });
  deepStrictEqual(l.verify("dan", "nope").identity, refused);
  deepStrictEqual(l.lookup("id-dan").identity, refused);
});

test("a deleted account is gone only while other accounts are visible", () => {
  const l = lab();
  deepStrictEqual(l.lookup("id-nobody").identity, refused);
  l.fake.hidden = l.fake.entries.map((e) => e.dn);
  throws(() => l.lookup("id-alice"), unavailable);
});

test("hidden group data never ends a session", () => {
  const byMember = lab({ hidden: ["memberOf"] }, { allowedGroups: users });
  throws(() => byMember.lookup("id-alice"), unavailable);
  const bySearch = lab(
    { hidden: [users] },
    {
      preset: "openldap",
      userFilter: "(uid={username})",
      groupBase: groups,
      allowedGroups: users,
    },
  );
  bySearch.fake.entries.push({
    dn: users,
    attrs: {
      objectClass: ["groupOfNames"],
      cn: ["users"],
      member: ["uid=alice," + people],
    },
  });
  throws(() => bySearch.lookup("id-alice"), unavailable);
  bySearch.fake.hidden = [];
  equal(bySearch.lookup("id-alice").identity.active, true);
});

test("a group list that may be incomplete is never used", () => {
  const ranged = lab();
  ranged.fake.entries = [
    person("alice", { "memberOf;range=0-1499": [users], memberOf: [users] }),
  ];
  throws(() => ranged.verify("alice", "alicepw"), unavailable);
  const referred = lab(
    { referrals: ["ldap://other"] },
    { groupSource: "search" },
  );
  throws(() => referred.verify("alice", "alicepw"), unavailable);
});

test("without groups, sign-in works and reports only the rule group", () => {
  const alice = lab({ hidden: ["memberOf"] }, { groupSource: "none" }).verify(
    "alice",
    "alicepw",
  ).identity;
  deepStrictEqual(alice.active && alice.groups, [
    { id: "ldap:member", name: "ldap:member" },
  ]);
});

test("nested groups are followed without looping", () => {
  const outer = "cn=outer," + groups;
  const entries = [
    person("alice"),
    {
      dn: users,
      attrs: {
        objectClass: ["groupOfNames"],
        cn: ["users"],
        member: ["uid=alice," + people, outer],
      },
    },
    {
      dn: outer,
      attrs: { objectClass: ["groupOfNames"], cn: ["outer"], member: [users] },
    },
  ];
  const settings = { groupSource: "search", groupBase: groups };
  const names = (nestedGroups: boolean) => {
    const { identity } = lab({ entries }, { ...settings, nestedGroups }).verify(
      "alice",
      "alicepw",
    );
    return identity.active && identity.groups.map((g) => g.name).slice(1);
  };
  deepStrictEqual(names(false), ["users"]);
  deepStrictEqual(names(true), ["outer", "users"]);
});

test("two accounts with one ID are refused when the directory doesn't assign it", () => {
  const l = lab({}, { preset: "glauth", userFilter: "(uid={username})" });
  l.fake.entries = [
    person("alice", { uidNumber: ["5"], memberOf: [users] }),
    person("bob", { uidNumber: ["5"] }),
  ];
  throws(() => l.verify("alice", "alicepw"), unavailable);
  throws(() => l.lookup("5"), unavailable);
  l.fake.entries[1]!.attrs.uidNumber = ["6"];
  equal(l.verify("alice", "alicepw").identity.active, true);
});

test("a filter without a plain equality still supports re-checks", () => {
  const l = lab({}, { userFilter: "(uid:caseExactMatch:={username})" });
  equal(l.lookup("id-alice").identity.active, true);
  // Such a filter can't show that anyone is visible, so "gone" is unproven.
  throws(() => l.lookup("id-nobody"), unavailable);
});

test("an account the filter no longer admits loses access", () => {
  const l = lab(
    {},
    { userFilter: "(&(objectClass=person)(uid={username})(dept=film))" },
  );
  l.fake.entries[1]!.attrs.dept = ["film"];
  equal(l.lookup("id-alice").denial?.code, "NOT_PERMITTED");
});

test("sign-in fails over to the next server", () => {
  equal(
    lab({ down: ["a:636"] }).verify("alice", "alicepw").identity.active,
    true,
  );
  const down = lab({ down: ["a:636", "b:636"] });
  throws(() => down.verify("alice", "alicepw"), unavailable);
  throws(() => down.lookup("id-alice"), unavailable);
});

test("incomplete settings are unavailable, not a refusal", () => {
  throws(
    () => lab({}, { userBase: "" }).verify("alice", "alicepw"),
    unavailable,
  );
});

test("directory refusals map to the right denial", () => {
  const of = (code: number, message = "") =>
    classifyBindError(new LDAPError(code, message)).code;
  equal(
    of(
      49,
      "80090308: LdapErr: DSID-0C09, comment: AcceptSecurityContext error, data 52e, v4563",
    ),
    "INVALID_CREDENTIALS",
  );
  equal(of(49, "... data 533, v4563"), "ACCOUNT_DISABLED");
  equal(of(49, "... data 773, v4563"), "PASSWORD_EXPIRED");
  equal(of(49, "... data 530, v4563"), "NOT_PERMITTED");
  equal(
    of(53, "Account inactivated. Contact system administrator."),
    "ACCOUNT_DISABLED",
  );
  equal(
    of(19, "Exceed password retry limit. Please try later."),
    "ACCOUNT_DISABLED",
  );
  equal(of(19, "something else"), "PROVIDER_UNAVAILABLE");
  equal(of(13), "PROVIDER_UNAVAILABLE");
  equal(of(51, "busy"), "PROVIDER_UNAVAILABLE");
  equal(classifyBindError(new Error("reset")).code, "PROVIDER_UNAVAILABLE");
});

test("password policy controls count, also after a successful bind", () => {
  const behera = (error: number) => [
    {
      oid: "1.3.6.1.4.1.42.2.27.8.5.1",
      value: Uint8Array.of(0x30, 3, 0x81, 1, error),
    },
  ];
  equal(policyDenial(behera(0))?.code, "PASSWORD_EXPIRED");
  equal(policyDenial(behera(1))?.code, "ACCOUNT_DISABLED");
  equal(
    policyDenial([
      { oid: "1.3.6.1.4.1.42.2.27.8.5.1", value: Uint8Array.of(0x30, 0) },
    ]),
    null,
  );
  const expired = [{ oid: "2.16.840.1.113730.3.4.4", value: encode("0") }];
  equal(
    lab({ bindControls: expired }).verify("alice", "alicepw").denial?.code,
    "PASSWORD_EXPIRED",
  );
});

test("disabled flags", () => {
  const now = Date.parse("2026-06-01T00:00:00Z");
  const reason = (name: string, value: string) => {
    const entry = new Entry("x");
    entry.add(name, [encode(value)]);
    return disabledReason(entry, now);
  };
  for (const [name, value] of [
    ["userAccountControl", "514"],
    ["nsAccountLock", "true"],
    ["ak-active", "FALSE"],
    ["pwdAccountLockedTime", "000001010000Z"],
    ["accountStatus", "inactive"],
    ["accountExpires", "133500000000000000"],
    ["account_expire", "2026-05-31T23:59:59.123456789Z"],
    ["account_valid_from", "2026-07-01T00:00:00+02:00"],
  ] as const)
    ok(reason(name, value), name);
  for (const [name, value] of [
    ["userAccountControl", "512"],
    ["pwdAccountLockedTime", "20260501000000Z"],
    ["accountExpires", "0"],
    ["accountExpires", "9223372036854775807"],
    ["accountExpires", "139000000000000000"],
    ["account_expire", "2026-06-02T00:00:00Z"],
  ] as const)
    equal(reason(name, value), "", name);
});

test("GUIDs convert both ways", () => {
  const entry = new Entry("x");
  entry.add("objectGUID", [
    Uint8Array.of(
      0x33,
      0x22,
      0x11,
      0,
      0x55,
      0x44,
      0x77,
      0x66,
      0x88,
      0x99,
      0xaa,
      0xbb,
      0xcc,
      0xdd,
      0xee,
      0xff,
    ),
  ]);
  equal(uniqueID(entry, "objectGUID"), "00112233-4455-6677-8899-aabbccddeeff");
  equal(
    uniqueIDAssertion("objectGUID", "00112233-4455-6677-8899-aabbccddeeff"),
    "\\33\\22\\11\\00\\55\\44\\77\\66\\88\\99\\aa\\bb\\cc\\dd\\ee\\ff",
  );
  equal(uniqueIDAssertion("objectGUID", "nonsense"), null);
});

test("DNs have one spelling", () => {
  const canon = (dn: string) => canonicalDN(parseDN(dn)!);
  equal(
    canon("CN=Media\\, Users + OU=B , DC=X"),
    "cn=media\\, users+ou=b,dc=x",
  );
  ok(sameDN("OU=b+CN=a,dc=x", "cn=A+ou=B,DC=x"));
  ok(sameDN("cn=a\\20,dc=x", "cn=a\\ ,dc=x"));
  ok(sameDN("cn=\\c3\\9c,dc=x", "cn=Ü,dc=x"));
  ok(!sameDN("cn=ſilo,dc=x", "cn=silo,dc=x"));
  ok(!sameDN("cn=\\#04,dc=x", "cn=#04,dc=x"));
  equal(parseDN("not a dn"), null);
  equal(canon(canon("cn=\\ a\\+b\\ ,dc=x")), canon("cn=\\ a\\+b\\ ,dc=x"));
});

test("server addresses are checked without repeating them", () => {
  const problem = (directoryAddress: string) =>
    parseSettings({ directoryAddress, userBase: people }, "")
      .problems.map((p) => p.message)
      .join();
  for (const url of [
    "http://x",
    "x",
    "ldap://admin:secret@x",
    "ldaps://a,ldaps://b",
    "ldap://fe80::1",
    "ldap://x/dc=x",
    "ldap://x:99999",
    "ldap://a secret",
  ]) {
    ok(problem(url), url);
    ok(!problem(url).includes("secret"), url);
  }
  equal(problem("ldaps://[fd00::1]:1636\nldap://ldap.lan"), "");
});

test("the connection test names the step that fails", () => {
  match(
    lab({}, { testUsername: "alice" }).test().detail,
    /groups: users\. Sign-in is allowed\.$/,
  );
  const blocked = lab(
    {},
    { testUsername: "alice", allowedGroups: admins },
  ).test();
  equal(blocked.ok, false);
  match(blocked.detail, /not in an allowed group/);
});

// Version 1 of this package had other fields. Its saved settings, viewer links
// and group mappings must keep working after an update.
const uuid = (n: number) => "0000000" + n + "-0000-4000-8000-00000000000a";

test("version 1 OpenLDAP settings, links and UUID mappings keep working", () => {
  const settings = {
    preset: "openldap",
    directoryAddress: "ldaps://a",
    loginAttribute: "",
    openLDAPUserFilter: "(objectClass=inetOrgPerson)",
    openLDAPGroupFilter:
      "(|(objectClass=groupOfNames)(objectClass=groupOfUniqueNames))",
    idAttribute: "auto",
    groupBase: groups,
    skipVerify: false,
  };
  const outer = "cn=outer," + groups;
  const dynamic = "cn=dynamic," + groups;
  const group = (dn: string, n: number, member: string[]) => ({
    dn,
    attrs: {
      objectClass: ["groupOfNames"],
      cn: [dn.slice(3, dn.indexOf(","))],
      entryUUID: [uuid(n)],
      member,
    },
  });
  const l = lab({}, settings);
  l.fake.entries = [
    person("alice", {
      cn: ["Alice A"],
      entryUUID: [uuid(1).toUpperCase()],
      memberOf: [dynamic, "cn=elsewhere,dc=y"],
    }),
    group(users, 2, ["uid=alice," + people]),
    group(outer, 3, [users]),
    group(dynamic, 4, []),
  ];
  const alice = l.verify("alice", "alicepw").identity;
  ok(alice.active);
  equal(alice.externalId, uuid(1));
  equal(alice.displayName, "Alice A");
  const ids = alice.groups.map((g) => g.id);
  for (const id of [uuid(2), uuid(3), uuid(4), users, outer, dynamic])
    ok(ids.includes(id), id);
  equal(l.lookup(uuid(1)).identity.active, true);
});

test("an Active Directory account includes its primary group", () => {
  const sid = (rid: number) => {
    const bytes = new Uint8Array(12);
    bytes.set([1, 1, 0, 0, 0, 0, 0, 5]);
    bytes[8] = rid;
    return String.fromCharCode(...bytes);
  };
  const guid = (c: string) => c.repeat(16);
  const domainUsers = "cn=domain users," + groups;
  const l = lab(
    {},
    {
      preset: "ad",
      directoryAddress: "ldaps://a",
      adUserFilter: "(&(objectCategory=person)(objectClass=user))",
      adGroupFilter: "(objectClass=group)",
      groupBase: groups,
    },
  );
  l.fake.entries = [
    {
      dn: "cn=alice," + people,
      password: "alicepw",
      attrs: {
        objectClass: ["user"],
        objectCategory: ["person"],
        sAMAccountName: ["alice"],
        objectGUID: [guid("a")],
        objectSid: [sid(42)],
        primaryGroupID: ["7"],
      },
    },
    {
      dn: domainUsers,
      attrs: {
        objectClass: ["group"],
        cn: ["Domain Users"],
        objectGUID: [guid("b")],
        objectSid: [sid(7)],
      },
    },
  ];
  const alice = l.verify("alice", "alicepw").identity;
  deepStrictEqual(alice.active && alice.groups, [
    { id: "ldap:member", name: "ldap:member" },
    { id: "62626262-6262-6262-6262-626262626262", name: "Domain Users" },
    { id: domainUsers, name: "Domain Users" },
  ]);
  delete l.fake.entries[0]!.attrs.primaryGroupID;
  throws(() => l.verify("alice", "alicepw"), unavailable);
});

test("a version 1 filter never replaces the exact sign-in name", () => {
  const l = lab(
    {},
    {
      preset: "openldap",
      openLDAPUserFilter: "(|(uid={username})(mail={username}))",
      groupSource: "none",
    },
  );
  equal(l.verify("alice", "alicepw").identity.active, true);
  deepStrictEqual(l.verify("a@x", "alicepw").identity, refused);
});

test("a search base covers its own subtree only", () => {
  const within = (dn: string, base: string) =>
    withinBase(parseDN(dn)!, parseDN(base)!);
  ok(within("cn=a,OU=Groups,dc=x", groups));
  ok(!within("cn=a,ou=othergroups,dc=x", groups));
  ok(!within("dc=x", groups));
});
