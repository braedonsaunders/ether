import type {
  CollectionSort,
  CollectionSpec,
  Rule,
  RuleField,
  RuleOp,
  Source,
} from "../../../lib/contract";
import { blankSpec, normalizeSpec } from "../../../lib/rules";
import { scopeForType } from "../../collections/ContentScope";
import type { Library } from "../api";
import { readQuery, type Chip } from "./catalogQuery";

export function hasActiveBrowseFilter(params: URLSearchParams): boolean {
  return Boolean(
    params.get("q")?.trim() ||
    params.get("genre")?.trim() ||
    params.get("decade")?.trim() ||
    params.get("waiting") === "1" ||
    readQuery(params.get("filters")).chips.length > 0,
  );
}

function ruleFromBrowseChip(chip: Chip, mediaType: "movie" | "show"): Rule | null {
  const not = chip.op === "not";
  const setOp: RuleOp = not ? "notIn" : "in";
  switch (chip.field) {
    case "genre":
      return { field: "genre", op: setOp, value: [chip.value] };
    case "decade": {
      const n = Number(chip.value.replace(/s$/i, ""));
      if (chip.op === "min" && Number.isFinite(n)) return { field: "year", op: "gte", value: n };
      if (chip.op === "max" && Number.isFinite(n))
        return { field: "year", op: "lte", value: n + 9 };
      return { field: "decade", op: setOp, value: [chip.value.replace(/s$/i, "")] };
    }
    case "year":
    case "rating":
    case "votes":
    case "popularity":
    case "runtime": {
      const n = Number(chip.value);
      if (!Number.isFinite(n)) return null;
      const op: RuleOp =
        chip.op === "min" ? "gte" : chip.op === "max" ? "lte" : not ? "isNot" : "is";
      return { field: chip.field as RuleField, op, value: n };
    }
    case "language":
    case "country":
      return {
        field: chip.field,
        op: setOp,
        value: [chip.value],
        ...(chip.label ? { label: chip.label } : {}),
      };
    case "certification":
      if (chip.op === "min" || chip.op === "max") {
        return {
          field: "contentRating",
          op: chip.op === "min" ? "gte" : "lte",
          value: chip.value,
        };
      }
      return { field: "contentRating", op: setOp, value: [chip.value] };
    case "keyword": {
      const id = Number(chip.value);
      const label = chip.label || chip.value;
      return {
        field: "keyword",
        op: setOp,
        value: Number.isInteger(id) && id > 0 ? [id] : [{ name: label }],
        label,
      };
    }
    case "studio": {
      const label = chip.label || chip.value;
      return {
        field: mediaType === "show" ? "network" : "studio",
        op: setOp,
        value: [{ name: label }],
        label,
      };
    }
    case "collection": {
      const id = Number(chip.value);
      const label = chip.label || chip.value;
      return {
        field: "collection",
        op: setOp,
        value: Number.isInteger(id) && id > 0 ? [id] : [{ name: label }],
        label,
      };
    }
    case "cast":
    case "director":
    case "writer":
    case "composer": {
      const id = Number(chip.value);
      const label = chip.label || chip.value;
      const role = chip.field === "composer" ? "crew" : chip.field;
      return {
        field: "person",
        op: setOp,
        value: [
          {
            ...(Number.isInteger(id) && id > 0 ? { id } : {}),
            name: label,
            role,
          },
        ],
        label,
      };
    }
    case "released":
    case "dateAdded": {
      const date = chip.value.slice(0, 10);
      if (!date) return null;
      if (chip.op === "is") return { field: "released", op: "between", value: [date, date] };
      return { field: "released", op: chip.op === "max" ? "lte" : "gte", value: date };
    }
    case "etherAdded": {
      const date = chip.value.slice(0, 10);
      if (!date) return null;
      if (chip.op === "is") return { field: "addedAt", op: "between", value: [date, date] };
      return { field: "addedAt", op: chip.op === "max" ? "lte" : "gte", value: date };
    }
    case "anime":
      return { field: "keyword", op: "in", value: [{ name: "anime" }], label: "anime" };
    case "kids":
      return {
        field: "genre",
        op: "in",
        value: [mediaType === "show" ? "Kids" : "Family"],
      };
    case "watched":
      return {
        field: "watched",
        op: not ? "isNot" : "is",
        value: chip.value === "watched",
      };
    case "progress":
      return {
        field: "inProgress",
        op: not ? "isNot" : "is",
        value: chip.value === "true",
      };
    default:
      return null;
  }
}

export function collectionSpecFromBrowse(
  params: URLSearchParams,
  library: Pick<Library, "id" | "source" | "mediaType">,
  aiSpec?: CollectionSpec | null,
): CollectionSpec {
  const mediaType: "movie" | "show" = library.mediaType === "show" ? "show" : "movie";
  const contentScope = [library.source === "builtin" ? mediaType : `library:${library.id}`];
  const base = aiSpec ? normalizeSpec({ ...aiSpec, id: undefined }) : blankSpec(mediaType);
  const rules: Rule[] = [...(aiSpec ? base.rules : [])];
  const exclude: Rule[] = [...(aiSpec ? base.exclude : [])];

  if (!aiSpec) {
    const genre = params.get("genre")?.trim();
    if (genre) rules.push({ field: "genre", op: "in", value: [genre] });
    const decade = params.get("decade")?.trim();
    if (decade) rules.push({ field: "decade", op: "in", value: [decade.replace(/s$/i, "")] });
  }

  const queryState = readQuery(params.get("filters"));
  for (const chip of queryState.chips) {
    const rule = ruleFromBrowseChip(chip, mediaType);
    if (rule) rules.push(rule);
  }

  const rawSort = params.get("sort");
  const mappedSort: CollectionSort | undefined =
    rawSort === "popularity" ||
    rawSort === "released" ||
    rawSort === "rating" ||
    rawSort === "added" ||
    rawSort === "title"
      ? rawSort
      : rawSort === "year"
        ? "released"
        : undefined;
  const rawDesc = params.get("desc");
  const sort = !aiSpec && mappedSort ? mappedSort : base.sort;
  const sortDesc =
    !aiSpec && (rawDesc === "0" || rawDesc === "1")
      ? rawDesc === "1"
      : !aiSpec && mappedSort === "title"
        ? false
        : base.sortDesc;

  const waiting = params.get("waiting") === "1";
  const q = params.get("q")?.trim() ?? "";

  return normalizeSpec({
    ...base,
    id: undefined,
    name: base.name || (!aiSpec ? q : ""),
    mediaType,
    contentScope,
    sources: waiting ? [{ kind: "catalog" }] : base.sources,
    localOnly: waiting ? false : base.localOnly,
    releaseMode: waiting ? "upcoming" : base.releaseMode,
    lookaheadDays: waiting ? (base.lookaheadDays ?? 90) : base.lookaheadDays,
    match: queryState.chips.length > 0 ? (queryState.mode === "or" ? "any" : "all") : base.match,
    rules,
    exclude,
    sort,
    sortDesc,
  });
}

export function canTakeHandPickedTitles(
  spec: CollectionSpec,
  selectedTypes: Iterable<string>,
): boolean {
  if (!spec.id || spec.builtIn || spec.ownerUserId || spec.addonSync) return false;
  if (spec.releaseMode === "upcoming") return false;
  if (spec.rules.length > 0 || spec.exclude.length > 0) return false;
  if (
    spec.sources.some((source) => source.kind === "catalog" || source.kind.startsWith("ether-row:"))
  ) {
    return false;
  }
  if (spec.mediaType !== "mixed") {
    for (const type of selectedTypes) {
      if (type && type !== spec.mediaType) return false;
    }
  }
  return true;
}

export function appendHandPickedTitles(spec: CollectionSpec, keys: string[]): CollectionSpec {
  const cleanKeys = [...new Set(keys.filter(Boolean))];
  if (cleanKeys.length === 0) return spec;
  let updated = false;
  const nextSources: Source[] = spec.sources
    .filter((source) => source.kind !== "catalog")
    .map((source) => {
      if (!updated && source.kind === "titles") {
        updated = true;
        return {
          kind: "titles",
          keys: [...new Set([...source.keys, ...cleanKeys])],
        };
      }
      return source;
    });
  if (!updated) {
    nextSources.push({ kind: "titles", keys: cleanKeys });
  }
  return {
    ...spec,
    localOnly: false,
    sources: nextSources,
  };
}

export function newHandPickedCollectionSpec(
  items: { key: string; type?: string }[],
  libraryType?: string,
): CollectionSpec {
  const types = new Set(
    items
      .map((item) => item.type)
      .filter((type): type is "movie" | "show" => type === "movie" || type === "show"),
  );
  const mediaType: CollectionSpec["mediaType"] =
    types.size > 1
      ? "mixed"
      : types.has("show") || (types.size === 0 && libraryType === "show")
        ? "show"
        : "movie";
  const keys = [...new Set(items.map((item) => item.key).filter(Boolean))];
  return normalizeSpec({
    ...blankSpec(mediaType === "mixed" ? "movie" : mediaType),
    mediaType,
    contentScope: scopeForType(mediaType),
    sources: [{ kind: "titles", keys }],
    sort: "source",
    limit: 0,
    localOnly: false,
  });
}
