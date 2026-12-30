// The directory session behind sign-in, re-checks and the setup test. Ported
// from silo-plugin-auth-ldap: one connection per request, closed before the
// answer, with no state kept in between.
import { dnPlaceholder, usernamePlaceholder, type Settings } from "./config";
import {
  code,
  LDAPError,
  open,
  type ConnectOptions,
  type Control,
  type Directory,
  type Entry,
  type SearchRequest,
  type Server,
} from "./connection";
import { Denial, unavailable } from "./denial";
import { disabledReason, statusAttributes } from "./disabled";
import { canonicalDN, parseDN, sameDN, withinBase } from "./dn";
import { escapeFilter } from "./filter";
import {
  applyGate,
  groupFromDN,
  stableID,
  type DirectoryGroup,
  type EtherGroup,
  type Gate,
} from "./groups";
import { uniqueID, uniqueIDAssertion } from "./uniqueid";

export type Opener = (server: Server, options: ConnectOptions) => Directory;

/** Entries groupDataVisible reads while looking for a membership value. */
const membershipProbeSize = 50;
/** Sign-in names signInFinds tries for one account. */
const maxSignInProbes = 4;
// Ether gives a sign-in 15 seconds and a dial up to 5, so a new server is
// tried only while there is time left to use it.
const connectBudgetMs = 9_000;
const maxNestedGroups = 256;
const maxNestedDepth = 12;
const maxExternalID = 1024;
/** Active Directory's LDAP_MATCHING_RULE_IN_CHAIN. */
const inChain = "1.2.840.113556.1.4.1941";

const message = (error: unknown) =>
  error instanceof Error ? error.message : String(error);

const fold = (value: string) => value.toLowerCase();

/** What the directory says about an account. */
export interface Evaluation {
  groups: DirectoryGroup[];
  gate: Gate;
  /** Why the account is disabled, or "". */
  disabled: string;
  /**
   * The complete membership, or null when it can't be established. Ether
   * grants by the first matching group, so a partial list is never sent.
   */
  membership: EtherGroup[] | null;
  membershipProblem: string;
}

export interface Attempt {
  server: Server;
  error: string;
}

/**
 * Connects to the first server that answers. Only a connection failure moves
 * on to the next: a working server that refuses a bind is an answer, not an
 * outage.
 */
export function connect(
  s: Settings,
  openServer: Opener = open,
): { session: Session; server: Server; attempts: Attempt[] } {
  const attempts: Attempt[] = [];
  const started = Date.now();
  for (const server of s.servers) {
    if (attempts.length && Date.now() - started > connectBudgetMs) break;
    try {
      const directory = openServer(server, {
        startTLS: s.startTLS,
        requestTimeoutMs: s.requestTimeoutMs,
        domainScope: s.activeDirectory,
      });
      return { session: new Session(directory, s), server, attempts };
    } catch (error) {
      attempts.push({ server, error: message(error) });
    }
  }
  throw unavailable(
    "no directory server answered (" +
      attempts.map((a) => a.server.address + ": " + a.error).join("; ") +
      ")",
  );
}

export class Session {
  constructor(
    private readonly directory: Directory,
    private readonly s: Settings,
  ) {}

  close() {
    this.directory.close();
  }

  /** Binds as the search account, or stays anonymous when none is set. */
  bindService() {
    if (!this.s.bindDN) return;
    try {
      this.directory.bind(this.s.bindDN, this.s.bindPassword);
    } catch (error) {
      throw unavailable("the search account could not sign in", error);
    }
  }

  bindUser(dn: string, password: string): Control[] {
    return this.directory.bind(dn, password);
  }

  private accountAttributes(): string[] {
    const s = this.s;
    const seen = new Set<string>();
    return [
      s.usernameAttribute,
      s.uniqueIdAttribute,
      s.emailAttribute,
      s.displayNameAttribute,
      ...s.assertionAttributes,
      ...(s.groupSource === "memberof" || this.followsMemberOf()
        ? [s.membershipAttribute]
        : []),
      ...(s.activeDirectory && s.groupSource === "search"
        ? ["objectSid", "primaryGroupID"]
        : []),
      ...statusAttributes,
    ].filter((name) => !seen.has(fold(name)) && seen.add(fold(name)));
  }

  private find(
    filter: string,
    attributes: string[],
    limit: number,
    base = this.s.userBase,
  ) {
    return this.directory.search({ base, filter, attributes, limit }).entries;
  }

  /** The account filter with every account's name accepted. */
  presenceFilter = () => this.s.userFilter.split(usernamePlaceholder).join("*");

  /**
   * Finds the one entry the account filter matches for a sign-in name. The
   * escaped filter should already guarantee an exact match, but some servers
   * (the authentik outpost) turn an escaped "\2a" back into a wildcard, so the
   * value is compared again here.
   */
  accountByName(username: string): Entry {
    const s = this.s;
    let entries: Entry[];
    try {
      entries = this.find(
        s.userFilter.split(usernamePlaceholder).join(escapeFilter(username)),
        this.accountAttributes(),
        2,
      );
    } catch (error) {
      throw unavailable("the account search failed", error);
    }
    if (s.assertionAttributes.length)
      entries = entries.filter((entry) =>
        s.assertionAttributes.some((name) =>
          entry.values(name).some((value) => fold(value) === fold(username)),
        ),
      );
    if (entries.length !== 1)
      throw new Denial(
        "INVALID_CREDENTIALS",
        entries.length
          ? "the account filter matched more than one entry"
          : "no entry matched the account filter",
      );
    return entries[0]!;
  }

  /**
   * Runs the sign-in lookup and reads the unique ID. Unless the directory
   * assigns the ID, an ID that another entry shares is refused: it would hand
   * one person's Ether viewer to another.
   */
  findAccount(username: string): { entry: Entry; id: string } {
    const s = this.s;
    const entry = this.accountByName(username);
    const id = uniqueID(entry, s.uniqueIdAttribute);
    if (!id.trim() || id.length > maxExternalID)
      throw unavailable(
        "the account has no usable " + s.uniqueIdAttribute + " attribute",
      );
    if (!s.uniqueIdServerAssigned) {
      let holders: Entry[];
      try {
        holders = this.find(this.idFilter(id)!, [s.uniqueIdAttribute], 2);
      } catch (error) {
        throw unavailable("the unique ID lookup failed", error);
      }
      if (this.withID(holders, id).length > 1)
        throw unavailable(
          "more than one entry has this " + s.uniqueIdAttribute,
        );
    }
    return { entry, id };
  }

  private idFilter(id: string): string | null {
    const value = uniqueIDAssertion(this.s.uniqueIdAttribute, id);
    return value === null
      ? null
      : "(" + this.s.uniqueIdAttribute + "=" + value + ")";
  }

  private withID(entries: Entry[], id: string): Entry[] {
    return entries.filter(
      (entry) => fold(uniqueID(entry, this.s.uniqueIdAttribute)) === fold(id),
    );
  }

  /**
   * Finds an account by its unique ID. "gone" and "filtered" end the person's
   * sessions, so they are answered only when the search account can still see
   * some account; otherwise this throws and Ether tries again later.
   */
  accountByID(id: string): Entry | "gone" | "filtered" {
    const bare = this.idFilter(id);
    if (!bare) return "gone";
    const lookup = (filter: string) => {
      let entries: Entry[];
      try {
        entries = this.find(filter, this.accountAttributes(), 2);
      } catch (error) {
        throw unavailable("the account lookup failed", error);
      }
      entries = this.withID(entries, id);
      if (entries.length > 1)
        throw unavailable("more than one entry has this unique ID");
      return entries[0];
    };
    const direct = lookup("(&" + this.presenceFilter() + bare + ")");
    if (direct) return direct;
    // "{username}" becomes "*", which is a presence test only in a plain
    // equality. With (uid:caseExactMatch:={username}) it matches nobody, so
    // look the ID up alone and ask whether sign-in would still find it.
    const entry = lookup(bare);
    if (entry && this.signInFinds(entry)) return entry;
    this.requireAccountsVisible();
    return entry ? "filtered" : "gone";
  }

  /** Whether the sign-in lookup, run with the entry's own names, finds it. */
  private signInFinds(entry: Entry): boolean {
    const names = new Set(
      [this.s.usernameAttribute, ...this.s.assertionAttributes]
        .flatMap((name) => entry.values(name))
        .filter(Boolean),
    );
    for (const name of [...names].slice(0, maxSignInProbes)) {
      try {
        if (sameDN(this.accountByName(name).dn, entry.dn)) return true;
      } catch (error) {
        if (!(error instanceof Denial) || error.code === "PROVIDER_UNAVAILABLE")
          throw error;
      }
    }
    return false;
  }

  /** Whether the search account sees any account the filter admits. */
  accountsVisible(): boolean {
    return this.find(this.presenceFilter(), ["1.1"], 1).length > 0;
  }

  private requireAccountsVisible() {
    let visible: boolean;
    try {
      visible = this.accountsVisible();
    } catch (error) {
      throw unavailable("the account lookup failed", error);
    }
    if (!visible)
      throw unavailable(
        "the search account sees no accounts under " + this.s.userBase,
      );
  }

  /** Reads groups and applies the group rules and the disabled flags. */
  evaluate(entry: Entry): Evaluation {
    const { groups, incomplete } = this.readGroups(entry);
    const evaluation: Evaluation = {
      groups,
      gate: applyGate(this.s, groups),
      disabled: disabledReason(entry, Date.now()),
      membership: null,
      membershipProblem: incomplete,
    };
    if (incomplete) return evaluation;
    if (
      this.s.groupSource !== "none" &&
      !groups.length &&
      !this.groupDataVisible()
    ) {
      evaluation.membershipProblem = "the search account sees no group data";
      return evaluation;
    }
    const membership = new Map<string, EtherGroup>();
    for (const group of groups) {
      const id = stableID(this.s, group);
      if (!id) {
        evaluation.membershipProblem =
          "group " +
          JSON.stringify(group.rawName) +
          " has no DN, and " +
          this.s.preset.label +
          " keeps group names unique only within their container";
        return evaluation;
      }
      // The DN and the UUID both work in Viewers > Access. A UUID survives a
      // rename, and mappings made with version 1 use it.
      for (const key of [id, group.uuid])
        if (key && !membership.has(key))
          membership.set(key, { id: key, name: group.name });
    }
    evaluation.membership = [...membership.values()];
    return evaluation;
  }

  private readGroups(entry: Entry): {
    groups: DirectoryGroup[];
    incomplete: string;
  } {
    const s = this.s;
    if (s.groupSource === "none") return { groups: [], incomplete: "" };
    if (s.groupSource === "memberof") {
      // Active Directory sends a long list a range at a time, as
      // "memberOf;range=0-1499", which a plain lookup doesn't see.
      const ranged = entry
        .names()
        .some((name) => name.startsWith(fold(s.membershipAttribute) + ";"));
      return {
        groups: entry.values(s.membershipAttribute).map(groupFromDN),
        incomplete: ranged
          ? "the directory sent only part of the group list"
          : "",
      };
    }

    const groups = new Map<string, DirectoryGroup>();
    let referred = false;
    const attributes = [
      s.groupNameAttribute,
      s.preset.groupIdAttribute,
      ...(this.followsMemberOf() ? [s.membershipAttribute] : []),
    ];
    const run = (request: Omit<SearchRequest, "attributes">): Entry[] => {
      try {
        const result = this.directory.search({ ...request, attributes });
        referred ||= result.referrals.length > 0;
        return result.entries;
      } catch (error) {
        throw unavailable("the group search failed", error);
      }
    };
    /** Records the groups and returns those not seen before. */
    const add = (found: Entry[]): Entry[] =>
      found.filter((entry) => {
        const group = groupFromDN(entry.dn);
        group.name = entry.value(s.groupNameAttribute) || group.name;
        group.uuid = uniqueID(entry, s.preset.groupIdAttribute);
        const key = group.dn ? canonicalDN(group.dn) : entry.dn;
        if (groups.has(key)) return false;
        groups.set(key, group);
        return true;
      });
    const parentsOf = (member: Entry, username: string): Entry[] => {
      // One pass over the template, so a DN that contains "{username}" stays
      // as the directory wrote it.
      const filter = s.groupFilter.replace(/\{dn\}|\{username\}/g, (found) =>
        escapeFilter(found === dnPlaceholder ? member.dn : username),
      );
      const parents = add(run({ base: s.groupBase, filter }));
      if (!this.followsMemberOf()) return parents;
      const base = parseDN(s.groupBase);
      for (const value of member.values(s.membershipAttribute)) {
        const dn = parseDN(value);
        if (
          !dn ||
          !base ||
          !withinBase(dn, base) ||
          groups.has(canonicalDN(dn))
        )
          continue;
        if (this.exists(value))
          parents.push(
            ...add(
              run({ base: value, scope: "base", filter: s.groupClassFilter }),
            ),
          );
      }
      return parents;
    };
    let level = parentsOf(entry, entry.value(s.usernameAttribute));
    if (s.activeDirectory) {
      const primary = this.primaryGroup(entry, run);
      if (primary) {
        add(
          run({
            base: primary.dn,
            scope: "base",
            filter: s.groupClassFilter,
          }),
        );
        level.push(...parentsOf(primary, primary.dn));
      }
    }
    // Active Directory's in-chain rule already follows nesting.
    if (s.nestedGroups && !s.groupFilter.includes(inChain)) {
      for (let depth = 1; level.length; depth++) {
        if (depth > maxNestedDepth || groups.size > maxNestedGroups)
          throw unavailable("the account's groups are nested too deeply");
        // A group's DN stands in for {username}, so it never matches a
        // memberUid value.
        level = level.flatMap((group) => parentsOf(group, group.dn));
      }
    }
    return {
      groups: [...groups.values()],
      incomplete: referred
        ? "the group search was referred to another directory"
        : "",
    };
  }

  /**
   * OpenLDAP groups can be visible only in memberOf (dynamic groups), so the
   * search also reads those.
   */
  private followsMemberOf(): boolean {
    return this.s.openLDAP && this.s.groupSource === "search";
  }

  /**
   * Active Directory's primary group (usually Domain Users) is in neither
   * memberOf nor member. Its SID is the account's, with the last part replaced
   * by primaryGroupID.
   */
  private primaryGroup(
    entry: Entry,
    run: (request: Omit<SearchRequest, "attributes">) => Entry[],
  ): Entry | undefined {
    const sid = Uint8Array.from(entry.raw("objectSid")[0] ?? []);
    const rid = entry.value("primaryGroupID");
    if (sid.length < 12 || sid.length !== 8 + 4 * sid[1]! || !/^\d+$/.test(rid))
      throw unavailable("the account's primary group could not be read");
    new DataView(sid.buffer).setUint32(sid.length - 4, Number(rid), true);
    return run({
      base: this.s.groupBase,
      filter: "(&(objectClass=group)(objectSid=" + escapeFilter(sid) + "))",
    })[0];
  }

  /**
   * Whether the search account can see group data at all, asked before an
   * empty group list is taken to mean "in no group".
   */
  private groupDataVisible(): boolean {
    const s = this.s;
    try {
      if (s.groupSource === "memberof") return this.membershipVisible();
      // "*" in an extensible match such as Active Directory's in-chain rule is
      // a literal value, not a presence test.
      const filter = s.groupFilter
        .replace(/\{dn\}|\{username\}/g, "*")
        .replace(/:(?:dn:)?[0-9.]+:=\*\)/g, "=*)");
      return this.find(filter, ["1.1"], 1, s.groupBase).length > 0;
    } catch (error) {
      throw unavailable("the group visibility check failed", error);
    }
  }

  private membershipVisible(): boolean {
    // Some servers ignore the presence filter (the authentik outpost returns
    // every account), so look through a batch for a value.
    const name = this.s.membershipAttribute;
    return this.find("(" + name + "=*)", [name], membershipProbeSize).some(
      (entry) => entry.values(name).length > 0,
    );
  }

  /**
   * Guards a "not in an allowed group" answer. Groups look empty both when an
   * account left them and when the search account lost access to them, so some
   * membership value, or one of the configured groups, has to be visible.
   */
  requireGroupsVisible() {
    const s = this.s;
    const check = (): boolean => {
      if (s.groupSource === "memberof") return this.membershipVisible();
      return [...s.allowedGroups, ...s.adminGroups].some((ref) =>
        ref.dn
          ? this.exists(ref.raw)
          : this.find(
              "(" + s.groupNameAttribute + "=" + escapeFilter(ref.raw) + ")",
              ["1.1"],
              1,
              s.groupBase,
            ).length > 0,
      );
    };
    let visible: boolean;
    try {
      visible = check();
    } catch (error) {
      throw unavailable("the group visibility check failed", error);
    }
    if (!visible)
      throw unavailable("the search account sees none of the group data");
  }

  /** Whether the entry is visible. A DN that doesn't exist is false. */
  private exists(dn: string): boolean {
    try {
      return this.readBase(dn);
    } catch (error) {
      if (error instanceof LDAPError && error.code === code.noSuchObject)
        return false;
      throw error;
    }
  }

  /**
   * Reads one entry. Some directories (Kanidm) accept a search at their suffix
   * without returning the suffix entry; a missing DN throws.
   */
  readBase(dn: string): boolean {
    return (
      this.directory.search({
        base: dn,
        scope: "base",
        filter: "(objectClass=*)",
        attributes: ["1.1"],
        limit: 1,
      }).entries.length > 0
    );
  }
}

/** The account's name to show: the display name, or its sign-in name. */
export const displayName = (s: Settings, entry: Entry) =>
  entry.value(s.displayNameAttribute) ||
  [s.usernameAttribute, ...s.assertionAttributes]
    .map((name) => entry.value(name))
    .find(Boolean) ||
  "";
