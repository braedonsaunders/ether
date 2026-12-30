// The connection test, ported from silo-plugin-auth-ldap and split over
// Ether's three setup steps. Each step also repeats the checks before it.
import { problemSummary, type Settings } from "./config";
import { Denial } from "./denial";
import { sameDN } from "./dn";
import { connect, type Opener, type Session } from "./session";

export type Step = "connection" | "accounts" | "groups";

export interface TestResult {
  ok: boolean;
  detail: string;
  fields?: Record<string, string>;
}

const stepFields: Record<Step, string[]> = {
  connection: [
    "preset",
    "directoryAddress",
    "ldapEncryption",
    "skipVerify",
    "certificateAuthority",
    "bindDN",
    "bindPassword",
    "requestTimeout",
  ],
  accounts: [
    "userBase",
    "userFilter",
    "adUserFilter",
    "openLDAPUserFilter",
    "loginAttribute",
    "emailAttribute",
    "nameAttribute",
    "idAttribute",
  ],
  groups: [
    "groupSource",
    "membershipAttribute",
    "groupBase",
    "groupFilter",
    "adGroupFilter",
    "openLDAPGroupFilter",
    "groupNameAttribute",
    "nestedGroups",
    "allowedGroups",
    "adminGroups",
    "testUsername",
  ],
};
const order: Step[] = ["connection", "accounts", "groups"];

const text = (error: unknown) =>
  error instanceof Error ? error.message : String(error);

export function testStep(step: Step, s: Settings, open?: Opener): TestResult {
  const keys = order
    .slice(0, order.indexOf(step) + 1)
    .flatMap((name) => stepFields[name]);
  const problems = s.problems.filter((problem) => keys.includes(problem.key));
  if (problems.length)
    return {
      ok: false,
      detail: problemSummary(problems),
      fields: Object.fromEntries(problems.map((p) => [p.key, p.message])),
    };

  const done: string[] = [];
  let session: Session | undefined;
  try {
    const connected = connect(s, open);
    session = connected.session;
    const encrypted = connected.server.tls
      ? "LDAPS"
      : s.startTLS
        ? "StartTLS"
        : "";
    done.push(
      "Connected to " +
        connected.server.address +
        (encrypted ? " with " + encrypted : "") +
        ".",
    );
    if (!encrypted)
      done.push(
        "Passwords cross the network unencrypted; use ldaps:// or StartTLS outside a trusted network.",
      );
    if (encrypted && s.skipVerify)
      done.push("The server's certificate is not checked.");
    if (connected.attempts.length)
      done.push(
        "No answer from " +
          connected.attempts
            .map((a) => a.server.address + " (" + a.error + ")")
            .join(", ") +
          ".",
      );
    session.bindService();
    done.push(
      s.bindDN
        ? "The search account signed in."
        : "Searching without a search account.",
    );
    if (step === "connection") return { ok: true, detail: done.join(" ") };

    readable(session, s.userBase, "account search base");
    const visible = session.accountsVisible();
    if (visible) done.push("The account filter finds accounts.");
    else if (!s.assertionAttributes.length)
      done.push(
        "The account filter has no plain (attribute={username}) test, so it can't list accounts. Re-checks then can't confirm that a deleted account is gone.",
      );
    else
      throw new Error(
        "No account under " +
          s.userBase +
          " matches the account filter. Check the search base, the filter and what the search account may read",
      );
    if (step === "accounts") return { ok: true, detail: done.join(" ") };

    if (s.groupSource === "search") {
      readable(session, s.groupBase, "group search base");
      done.push("The group search base is readable.");
    }
    done.push(
      s.testUsername
        ? testAccount(session, s)
        : "Enter a test sign-in name to check one person's groups and access.",
    );
    return { ok: true, detail: done.join(" ") };
  } catch (error) {
    return {
      ok: false,
      detail: [
        ...done,
        text(error).replace(/^./, (c) => c.toUpperCase()) + ".",
      ].join(" "),
    };
  } finally {
    session?.close();
  }
}

function readable(session: Session, dn: string, what: string) {
  try {
    session.readBase(dn);
  } catch (error) {
    throw new Error(
      "the " + what + " " + dn + " could not be read: " + text(error),
    );
  }
}

function testAccount(session: Session, s: Settings): string {
  const name = JSON.stringify(s.testUsername);
  let found;
  try {
    found = session.findAccount(s.testUsername);
  } catch (error) {
    if (error instanceof Denial)
      throw new Error("looking up " + name + ": " + error.message);
    throw error;
  }
  const { entry, id } = found;
  const ev = session.evaluate(entry);
  const names = [...new Set(ev.groups.map((group) => group.name))].sort();
  const facts =
    "found " +
    entry.dn +
    " (" +
    s.uniqueIdAttribute +
    " " +
    id +
    "), groups: " +
    (names.join(", ") || "none");
  if (ev.disabled)
    throw new Error(
      facts + ". The directory marks this account disabled: " + ev.disabled,
    );
  if (!ev.gate.allowed)
    throw new Error(
      facts + ". It is not in an allowed group, so sign-in would be refused",
    );
  if (!ev.membership)
    throw new Error(
      facts +
        ". Sign-in would be refused because the groups are not certain: " +
        ev.membershipProblem,
    );
  // Ether re-checks by unique ID; make sure that finds the same entry.
  const again = session.accountByID(id);
  if (typeof again === "string" || !sameDN(again.dn, entry.dn))
    throw new Error(
      facts +
        ". Looking the account up by " +
        s.uniqueIdAttribute +
        " does not find it again, so every re-check would fail",
    );
  return (
    facts.replace(/^f/, "F") +
    ". Sign-in is allowed" +
    (ev.gate.admin
      ? ", as an admin (ldap:admin)."
      : s.adminGroups.length
        ? ", not as an admin."
        : ".")
  );
}
