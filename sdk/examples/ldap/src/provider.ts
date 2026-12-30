// The three sign-in operations Ether calls. The checks and their order are
// Silo's (Authenticate and CheckAccount in silo-plugin-auth-ldap); the answers
// are Ether's.
import { problemSummary, type Settings } from "./config";
import type { Entry } from "./connection";
import { classifyBindError, Denial, policyDenial, unavailable } from "./denial";
import { etherGroups, type EtherGroup } from "./groups";
import {
  connect,
  displayName,
  type Evaluation,
  type Opener,
  type Session,
} from "./session";

export type Identity =
  | { active: false; externalId?: string }
  | {
      active: true;
      externalId: string;
      displayName: string;
      email: string;
      groups: EtherGroup[];
    };

/** What Ether gets, and why. */
export interface Answer {
  identity: Identity;
  denial?: Denial;
}

const maxUsernameBytes = 256;

function withSession<T>(
  s: Settings,
  open: Opener | undefined,
  run: (session: Session) => T,
): T {
  if (s.problems.length)
    throw unavailable(
      "the settings are incomplete: " + problemSummary(s.problems),
    );
  const { session } = connect(s, open);
  try {
    session.bindService();
    return run(session);
  } finally {
    session.close();
  }
}

function identity(
  s: Settings,
  entry: Entry,
  id: string,
  ev: Evaluation,
  typed = "",
): Identity {
  // Ether grants access by the first matching group. With an unknown
  // membership, any answer could grant too much or end valid sessions.
  if (!ev.membership)
    throw unavailable(
      "the account's groups are not certain: " + ev.membershipProblem,
    );
  return {
    active: true,
    externalId: id,
    displayName: displayName(s, entry) || typed,
    email: entry.value(s.emailAttribute),
    groups: etherGroups(ev.membership, ev.gate),
  };
}

function cleanUsername(raw: unknown): string {
  const username = typeof raw === "string" ? raw.trim() : "";
  if (
    !username ||
    new TextEncoder().encode(username).length > maxUsernameBytes ||
    /\p{Cc}/u.test(username)
  )
    throw new Denial(
      "INVALID_CREDENTIALS",
      "the sign-in name is empty, too long or has control characters",
    );
  return username;
}

/** Runs a check and turns a plain refusal into {active: false}. */
function answer(run: () => Answer): Answer {
  try {
    return run();
  } catch (error) {
    if (error instanceof Denial && error.code !== "PROVIDER_UNAVAILABLE")
      return { identity: { active: false }, denial: error };
    throw error;
  }
}

/** Checks a password: is it right, and who is this person? */
export function verify(
  getSettings: () => Settings,
  input: { username?: unknown; password?: unknown },
  open?: Opener,
): Answer {
  return answer(() => {
    const username = cleanUsername(input.username);
    const password = typeof input.password === "string" ? input.password : "";
    // An empty password is an unauthenticated bind, which many servers accept.
    if (!password)
      throw new Denial("INVALID_CREDENTIALS", "the password is empty");
    const s = getSettings();
    return withSession(s, open, (session) => {
      const { entry, id } = session.findAccount(username);
      // Read groups with the search account before the password bind, so they
      // don't depend on the person's own read rights.
      const ev = session.evaluate(entry);
      let controls;
      try {
        controls = session.bindUser(entry.dn, password);
      } catch (error) {
        throw classifyBindError(error);
      }
      const policy = policyDenial(controls);
      if (policy) throw policy;
      // Flags and group rules count only once the password is proven, so they
      // don't reveal an account's state to someone guessing.
      if (ev.disabled)
        return {
          identity: { active: false, externalId: id },
          denial: new Denial("ACCOUNT_DISABLED", ev.disabled),
        };
      // No ID here: Ether then re-checks the account by ID itself, and lookup
      // makes sure group data is visible before it ends anyone's sessions.
      if (!ev.gate.allowed)
        throw new Denial("NOT_PERMITTED", "not a member of an allowed group");
      return { identity: identity(s, entry, id, ev, username) };
    });
  });
}

/** Finds one account by its exact sign-in name, for the owner to link. */
export function find(
  getSettings: () => Settings,
  input: { username?: unknown },
  open?: Opener,
): Answer {
  return answer(() => {
    const username = cleanUsername(input.username);
    const s = getSettings();
    return withSession(s, open, (session) => {
      const { entry, id } = session.findAccount(username);
      const ev = session.evaluate(entry);
      if (ev.disabled) throw new Denial("ACCOUNT_DISABLED", ev.disabled);
      if (!ev.gate.allowed)
        throw new Denial("NOT_PERMITTED", "not a member of an allowed group");
      return { identity: identity(s, entry, id, ev, username) };
    });
  });
}

/**
 * Re-checks an account by its unique ID, without its password. A plain
 * {active: false} ends the person's sessions, so it is given only when the
 * search account can see the data behind it.
 */
export function lookup(
  getSettings: () => Settings,
  input: { externalId?: unknown },
  open?: Opener,
): Answer {
  return answer(() => {
    const id = typeof input.externalId === "string" ? input.externalId : "";
    if (!id.trim())
      throw new Denial("INVALID_CREDENTIALS", "the account ID is empty");
    const s = getSettings();
    return withSession(s, open, (session) => {
      const entry = session.accountByID(id);
      if (entry === "gone")
        throw new Denial(
          "INVALID_CREDENTIALS",
          "no account has this unique ID any more",
        );
      if (entry === "filtered")
        throw new Denial(
          "NOT_PERMITTED",
          "the account no longer matches the account filter",
        );
      const ev = session.evaluate(entry);
      if (ev.disabled) throw new Denial("ACCOUNT_DISABLED", ev.disabled);
      if (!ev.gate.allowed || (!ev.groups.length && s.adminGroups.length))
        session.requireGroupsVisible();
      if (!ev.gate.allowed)
        throw new Denial("NOT_PERMITTED", "not a member of an allowed group");
      return { identity: identity(s, entry, id, ev) };
    });
  });
}
