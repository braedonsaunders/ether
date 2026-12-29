import type { KeptRequest, KeptRequestsAnswer } from "../lib/keptRequests";

type Answer = { status: number; body: unknown };
const ok = (body: unknown): Answer => ({ status: 200, body });
const refuse = (status: number, code: string): Answer => ({
  status,
  body: { error: { code, message: code } },
});

const ago = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();

/** The requests of docs/admin-api.md: three that wait, one of each answer, and a viewer's own. */
export function createKeptRequestsMock(on: boolean) {
  const person = (id: number, name: string, minutes: number, shows?: "all") => ({
    id,
    name,
    via: "watchlist",
    state: "open" as const,
    askedAt: ago(minutes),
    ...(shows ? { shows: { seasons: "all" as const, future: true, specials: false } } : {}),
  });
  let requests: KeptRequest[] = [
    {
      id: 1,
      key: "1000000000000603",
      kind: "movie",
      title: "The Signal",
      year: 2014,
      revision: 2,
      openedAt: ago(180),
      new: true,
      profile: "HD",
      people: [person(2, "Alex", 180), { ...person(3, "Sam", 95), cannotSee: true }],
    },
    {
      id: 2,
      key: "2000000000000095",
      kind: "show",
      title: "A Very Long Journey Home Through the Mountains",
      year: 2021,
      revision: 1,
      openedAt: ago(60),
      new: true,
      profile: "HD",
      people: [person(3, "Sam", 60, "all")],
    },
    {
      id: 3,
      key: "1000000000000604",
      kind: "movie",
      title: "Westward",
      year: 1956,
      revision: 1,
      openedAt: ago(20),
      profile: "4K",
      kept: "ready",
      people: [person(2, "Alex", 20)],
    },
    {
      id: 4,
      key: "1000000000000605",
      kind: "movie",
      title: "Night Train",
      year: 2019,
      revision: 3,
      answeredAt: ago(1500),
      profile: "HD",
      kept: "looking",
      people: [{ ...person(2, "Alex", 1600), state: "approved", answeredAt: ago(1500) }],
    },
    {
      id: 5,
      key: "1000000000000606",
      kind: "movie",
      title: "Four Hours of Rain",
      year: 2023,
      revision: 2,
      answeredAt: ago(3000),
      people: [
        {
          ...person(3, "Sam", 3100),
          state: "declined",
          answeredAt: ago(3000),
          word: "Not for school nights.",
        },
      ],
    },
  ];
  const isOpen = (q: KeptRequest) => q.people.some(({ state }) => state === "open");

  return (method: string, path: string, body: unknown, query: URLSearchParams) => {
    if (!on) return undefined;
    if (method === "GET" && path === "/me/requests")
      return ok({
        requests: requests.map(({ key, kind, title, year, people, kept }) => ({
          key,
          kind,
          title,
          year,
          state: people[0]!.state === "approved" && kept === "ready" ? "here" : people[0]!.state,
          askedAt: people[0]!.askedAt,
          ...(people[0]!.word ? { word: people[0]!.word } : {}),
        })),
      });
    if (!path.startsWith("/kept-requests")) return undefined;
    const waiting = requests.filter(isOpen);
    if (method === "GET") {
      const all = query.get("state") === "open" ? waiting : requests.filter((q) => !isOpen(q));
      const answer: KeptRequestsAnswer = {
        open: waiting.length,
        requests: all.slice(0, Number(query.get("limit") ?? 50)),
        profiles: ["HD", "4K", "Kids"],
      };
      return ok(answer);
    }
    if (path === "/kept-requests/seen") {
      const { ids } = body as { ids: number[] };
      requests = requests.map((q) => (ids.includes(q.id) ? { ...q, new: undefined } : q));
      return ok({ seen: true });
    }
    const request = requests.find(({ id }) => id === Number(path.split("/")[2]));
    if (!request) return refuse(404, "not_found");
    const change = (people: KeptRequest["people"], over: Partial<KeptRequest> = {}) => {
      requests = requests.flatMap((q) =>
        q !== request
          ? [q]
          : people.length
            ? [{ ...q, ...over, people, revision: q.revision + 1 }]
            : [],
      );
    };
    if (path.endsWith("/allow")) {
      change(request.people.filter(({ state }) => state !== "declined"));
      return ok({ allowed: true });
    }
    const { revision, yes, word, profile } = body as {
      revision: number;
      yes: boolean;
      word?: string;
      profile?: string;
    };
    if (revision !== request.revision) return refuse(409, "changed");
    change(
      request.people.map((p) =>
        p.state === "open"
          ? { ...p, state: yes ? "approved" : "declined", answeredAt: ago(0), word }
          : p,
      ),
      {
        openedAt: undefined,
        new: undefined,
        answeredAt: ago(0),
        ...(yes ? { kept: request.kept ?? "looking", profile: profile ?? request.profile } : {}),
      },
    );
    return ok({ answered: true });
  };
}
