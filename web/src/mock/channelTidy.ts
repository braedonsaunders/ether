import { groupKey, type Rule, type ChannelTidy, type TidyGroup } from "../pages/livetv/tidy";

type Station = {
  id: string;
  number: string;
  name: string;
  kind: string;
  group?: string;
  sourceId?: string;
  providerName?: string;
  tidy?: ChannelTidy;
};

export function createTidyMock() {
  let rule: Rule = { revision: "", groups: [], keep: {} };
  return (
    route: string,
    body: unknown,
    channels: Station[],
    owners: (c: Station) => string[],
    all: boolean,
  ) => {
    const draft = body as Rule & { offset: number; limit: number; originals: boolean };
    const members = (c: Station): TidyGroup[] => [
      { sourceId: c.sourceId ?? "", group: c.group ?? "" },
      ...owners(c).map((ownerGroupId) => ({ ownerGroupId })),
    ];
    const stations = channels.filter((c) => c.kind === "iptv" && c.sourceId);
    if (route === "GET /tidy") {
      const groups = new Map(stations.flatMap(members).map((g) => [groupKey(g), g]));
      return { body: all ? { ...rule, groups: [...groups.values()] } : rule };
    }
    if (draft.revision !== rule.revision)
      return { status: 409, body: { error: { message: "Channels changed" } } };
    const apply = route === "POST /tidy/apply";
    const groups = new Set(draft.groups?.map(groupKey));
    let changed = 0;
    const rows = stations.flatMap((c) => {
      const raw = c.providerName ?? c.name;
      const covered = members(c).some((g) => groups.has(groupKey(g)));
      const keepOriginal = covered && !!draft.keep?.[c.id];
      const active = covered && !keepOriginal && (!c.providerName || c.tidy?.cleanName);
      const nextName = active ? raw.replace(/^US\| /, "").replace(/ FHD( VIP)?$/, "") : raw;
      const hidden = !!active && raw === "=== Weekend ===";
      const different = nextName !== c.name || hidden !== !!c.tidy?.heading;
      if (different) changed++;
      const row = { id: c.id, name: c.name, number: c.number, nextName, hidden };
      if (apply && (!c.providerName || c.tidy?.cleanName)) {
        c.name = nextName;
        c.providerName = raw === nextName ? undefined : raw;
        c.tidy = { heading: hidden, keepOriginal, cleanName: raw !== nextName };
      }
      return (draft.originals ? keepOriginal : different) ? [row] : [];
    });
    if (apply) rule = { ...draft, revision: String(Number(rule.revision) + 1) };
    return {
      body: {
        changed,
        total: rows.length,
        rows: rows.slice(draft.offset, draft.offset + draft.limit),
      },
    };
  };
}
