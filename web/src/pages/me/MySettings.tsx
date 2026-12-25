import {
  Badge,
  Button,
  Input,
  Select,
  SettingsSection,
  Switch,
  toast,
} from "@braedonsaunders/appkit-ui";
import { ArrowDown, ArrowUp, X } from "lucide-react";
import { useCallback, useEffect, useMemo, useState, type ReactNode } from "react";
import { RatingLimitRow } from "../../components/UserLimits";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import {
  ListText,
  OrderedLanguagePicker,
  QUALITIES,
  qualityLabel,
  SUBTITLE_MODES,
} from "../viewers/shared";
import { HideTitlePicker, type PickableTitle, type PickedTitle } from "./HideTitlePicker";

/** A rule a viewer adds on top of the owner's catalogue rules: hide only. */
type HideRule = {
  name?: string;
  action?: string;
  mediaType: string;
  match: string;
  rules: { field: string; op: string; value: unknown; labels?: string[] }[];
  scope?: string;
};

type Bedtime = {
  time: string;
  weekendTime?: string;
  wakeTime: string;
  days?: number[];
  timezone?: string;
};

type Settings = {
  hiddenLibraries?: number[];
  libraryOrder?: number[];
  hiddenRows?: string[];
  audioLanguages?: string[];
  subtitleLanguages?: string[];
  subtitleMode?: string;
  preferredQuality?: string;
  maxContentRating?: string;
  bedtime?: Bedtime | null;
  allowedHours?: number[];
  blockedGenres?: string[];
  blockedKeywords?: string[];
  liveTV?: boolean;
  personalChannel?: boolean;
  personalChannelName?: string;
  catalogueHides?: HideRule[];
};

type Library = { id: number; name: string; adult?: boolean; hidden: boolean; ownerOnly?: boolean };

/** A version the viewer picked in an app, which Ether plays again. */
type VersionChoice = {
  id: string;
  title: string;
  kind: "movie" | "show" | "episode";
  season?: number;
  episode?: number;
  label: string;
};

type MySettingsReply = {
  versionChoices?: VersionChoice[];
  kid: boolean;
  keys: string[];
  locks: Record<string, boolean>;
  settings: Settings;
  rowKinds: string[];
  libraries?: Library[];
  liveTVAvailable?: boolean;
  maxHideRules?: number;
  qualityCapped?: boolean;
};

/** The settings the owner edits here; the others have their own console controls. */
const OWNER_KEYS = ["libraries", "home", "quality", "catalogue"];

/** Which setting group (lock key) each field belongs to. */
const FIELD_KEYS: Record<keyof Settings, string> = {
  hiddenLibraries: "libraries",
  libraryOrder: "libraries",
  hiddenRows: "home",
  audioLanguages: "languages",
  subtitleLanguages: "languages",
  subtitleMode: "languages",
  preferredQuality: "quality",
  maxContentRating: "rating",
  bedtime: "bedtime",
  allowedHours: "bedtime",
  blockedGenres: "blocked",
  blockedKeywords: "blocked",
  liveTV: "livetv",
  personalChannel: "livetv",
  personalChannelName: "livetv",
  catalogueHides: "catalogue",
};

/** The fields a simple hide rule can test. */
const HIDE_FIELDS = ["title", "genre", "keyword", "studio", "country", "language"];

class SaveError extends Error {
  constructor(readonly status: number) {
    super(String(status));
  }
}

/** Who is changing the settings: the viewer, or the owner in the console. */
type Source = { token: string; viewerId?: undefined } | { viewerId: number; token?: undefined };

async function call(
  { token, viewerId }: Source,
  body?: Partial<Settings> & { useAutomatic?: string[] },
): Promise<MySettingsReply> {
  if (viewerId !== undefined) {
    const reply = await apiFetch<{ own: MySettingsReply }>(
      `/viewers/${viewerId}/self-service`,
      body ? { method: "PUT", body: JSON.stringify(body) } : {},
    );
    return reply.own;
  }
  const res = await fetch("/ether/api/me/settings", {
    method: body ? "PUT" : "GET",
    headers: {
      Authorization: `Bearer ${token}`,
      "X-Ether-Request": "1",
      ...(body ? { "Content-Type": "application/json" } : {}),
    },
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!res.ok) throw new SaveError(res.status);
  return (await res.json()) as MySettingsReply;
}

/** Movies and shows this viewer may see: the server owner's and a parent's blocks apply. */
async function searchTitles({ token, viewerId }: Source, query: string): Promise<PickableTitle[]> {
  const q = `?q=${encodeURIComponent(query)}`;
  if (viewerId !== undefined) {
    const reply = await apiFetch<{ titles: PickableTitle[] }>(
      `/viewers/${viewerId}/self-service/titles${q}`,
    );
    return reply.titles;
  }
  const res = await fetch(`/ether/api/me/settings/titles${q}`, {
    headers: { Authorization: `Bearer ${token}`, "X-Ether-Request": "1" },
  });
  if (!res.ok) throw new SaveError(res.status);
  return ((await res.json()) as { titles: PickableTitle[] }).titles;
}

function rowLabel(kind: string): string {
  switch (kind) {
    case "continue-watching":
      return t("Continue watching");
    case "up-next":
      return t("Up next");
    case "favorites":
      return t("Favorites");
    case "watchlist":
      return t("Watchlist");
    case "playlists":
      return t("Playlists");
    case "recently-added":
      return t("Recently added");
    case "new-releases":
      return t("New releases");
    case "trending":
      return t("Trending");
    case "popular":
      return t("Popular");
    case "top-10":
      return t("Top 10");
    case "top-rated":
      return t("Top rated");
    case "because-you-watched":
      return t("Because you watched");
    case "hidden-gems":
      return t("Hidden gems");
    case "popular-on-server":
      return t("Popular on this server");
    default: {
      const text = kind.replace(/-/g, " ");
      return text.charAt(0).toUpperCase() + text.slice(1);
    }
  }
}

function choiceDetail(choice: VersionChoice): string {
  const what =
    choice.kind === "show"
      ? t("Whole show")
      : choice.kind === "movie"
        ? t("Movie")
        : `S${choice.season ?? 0}E${choice.episode ?? 0}`;
  return choice.label ? `${what} · ${choice.label}` : what;
}

function hideFieldLabel(field: string): string {
  switch (field) {
    case "title":
      return t("Title");
    case "genre":
      return t("Genre");
    case "keyword":
      return t("Keyword");
    case "studio":
      return t("Studio");
    case "country":
      return t("Country");
    default:
      return t("Language");
  }
}

/** A rule this page can edit: one "is one of" condition on a simple field. */
function simpleRule(rule: HideRule): { field: string; values: string[] } | null {
  const [only] = rule.rules;
  if (rule.rules.length !== 1 || !only || !HIDE_FIELDS.includes(only.field) || only.op !== "in") {
    return null;
  }
  const values = Array.isArray(only.value) ? only.value.filter((v) => typeof v === "string") : [];
  return { field: only.field, values: values as string[] };
}

function makeRule(mediaType: string, field: string, values: string[]): HideRule {
  return { action: "hide", mediaType, match: "all", rules: [{ field, op: "in", value: values }] };
}

function titleRule(picked: PickedTitle[]): HideRule {
  const rule = makeRule(
    "mixed",
    "title",
    picked.map((p) => p.key),
  );
  return { ...rule, rules: rule.rules.map((r) => ({ ...r, labels: picked.map((p) => p.label) })) };
}

function pickedTitles(rule: HideRule): PickedTitle[] {
  const labels = rule.rules[0]?.labels ?? [];
  return (simpleRule(rule)?.values ?? []).map((key, i) => ({ key, label: labels[i] || key }));
}

/**
 * "My settings" on /ether/me: the settings a viewer changes for themselves.
 * A setting the owner locked shows read-only; a Kids account gets fewer.
 */
export function MySettings({ token, viewerId }: { token?: string; viewerId?: number }) {
  const byOwner = viewerId !== undefined;
  const source = useMemo<Source>(
    () => (viewerId !== undefined ? { viewerId } : { token: token ?? "" }),
    [token, viewerId],
  );
  const [data, setData] = useState<MySettingsReply | null>(null);
  const [draft, setDraft] = useState<Settings>({});
  const [saving, setSaving] = useState(false);
  const findTitles = useCallback((query: string) => searchTitles(source, query), [source]);

  useEffect(() => {
    let active = true;
    setData(null);
    void call(source)
      .then((next) => {
        if (!active || !next) return;
        setData(next);
        setDraft(next.settings);
      })
      .catch(() => {
        // An older server has no My settings: show nothing.
      });
    return () => {
      active = false;
    };
  }, [source]);

  const locked = useCallback(
    (key: string) => !byOwner && data?.locks[key] === true,
    [byOwner, data],
  );

  const changed = (() => {
    if (!data) return {} as Partial<Settings>;
    const out: Partial<Settings> = {};
    for (const field of Object.keys(draft) as (keyof Settings)[]) {
      if (locked(FIELD_KEYS[field])) continue;
      if (JSON.stringify(draft[field]) !== JSON.stringify(data.settings[field])) {
        (out as Record<string, unknown>)[field] = draft[field];
      }
    }
    return out;
  })();
  const dirty = Object.keys(changed).length > 0;

  const save = async () => {
    if (!dirty || saving) return;
    setSaving(true);
    // A rule with nothing to match yet is not sent.
    const body = { ...changed };
    if (body.catalogueHides) {
      body.catalogueHides = body.catalogueHides.filter((r) => {
        const simple = simpleRule(r);
        return !simple || simple.values.length > 0;
      });
    }
    try {
      const next = await call(source, body);
      setData(next);
      setDraft(next.settings);
      toast.success(t("Changes saved"));
    } catch (e) {
      toast.error(
        byOwner
          ? errorMessage(e)
          : e instanceof SaveError && e.status === 403
            ? t("Set by the server owner.")
            : t("Your settings could not be saved. Check them and try again."),
      );
    } finally {
      setSaving(false);
    }
  };

  /** Applies at once and leaves unsaved edits on the page alone. */
  const useAutomatic = async (id: string) => {
    if (saving) return;
    setSaving(true);
    try {
      setData(await call(source, { useAutomatic: [id] }));
      toast.success(t("Changes saved"));
    } catch (e) {
      toast.error(
        byOwner
          ? errorMessage(e)
          : e instanceof SaveError && e.status === 403
            ? t("Set by the server owner.")
            : t("Your settings could not be saved. Check them and try again."),
      );
    } finally {
      setSaving(false);
    }
  };

  if (!data) return null;
  const has = (key: string) => data.keys.includes(key) && (!byOwner || OWNER_KEYS.includes(key));
  const patch = (next: Partial<Settings>) => setDraft((d) => ({ ...d, ...next }));

  /** A setting group, read-only with the owner's note when locked. */
  const group = (key: string, title: string, children: ReactNode) => {
    if (!has(key)) return null;
    const isLocked = locked(key);
    return (
      <SettingsSection
        title={title}
        description={isLocked ? t("Set by the server owner.") : undefined}
      >
        {isLocked ? (
          <div className="px-5 pt-4">
            <Badge variant="secondary">{t("Locked by owner")}</Badge>
          </div>
        ) : null}
        <fieldset disabled={isLocked || saving} className="min-w-0">
          {children}
        </fieldset>
      </SettingsSection>
    );
  };

  // The owner turns adult libraries on with their own switches.
  const libraries = (data.libraries ?? []).filter((lib) => !byOwner || !lib.ownerOnly);
  const hiddenLibraries = new Set(draft.hiddenLibraries ?? []);
  const orderedLibraries = (() => {
    const order = draft.libraryOrder ?? [];
    const rank = new Map(order.map((id, i) => [id, i]));
    return [...libraries].sort(
      (a, b) => (rank.get(a.id) ?? order.length) - (rank.get(b.id) ?? order.length),
    );
  })();
  const moveLibrary = (from: number, to: number) => {
    if (to < 0 || to >= orderedLibraries.length) return;
    const ids = orderedLibraries.map((l) => l.id);
    const [picked] = ids.splice(from, 1);
    if (picked === undefined) return;
    ids.splice(to, 0, picked);
    patch({ libraryOrder: ids });
  };
  const hiddenRows = new Set(draft.hiddenRows ?? []);
  const hides = draft.catalogueHides ?? [];
  const choices = data.versionChoices ?? [];
  const maxHides = data.maxHideRules ?? 20;
  const setHide = (index: number, rule: HideRule) =>
    patch({ catalogueHides: hides.map((r, i) => (i === index ? rule : r)) });

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-base font-semibold text-fg">
          {byOwner ? t("What this viewer chose") : t("My settings")}
        </h2>
        <div className="flex gap-2">
          {dirty ? (
            <Button
              variant="outline"
              type="button"
              disabled={saving}
              onClick={() => setDraft(data.settings)}
            >
              {t("Discard")}
            </Button>
          ) : null}
          <Button type="button" disabled={!dirty || saving} onClick={() => void save()}>
            {t("Save changes")}
          </Button>
        </div>
      </div>

      {group(
        "libraries",
        t("Libraries"),
        orderedLibraries.map((lib, index) => (
          <SettingsRow
            key={lib.id}
            className="max-sm:flex-row max-sm:items-center"
            title={lib.name}
            description={lib.ownerOnly ? t("Only the server owner can turn this on.") : undefined}
            control={
              <div className="flex items-center gap-1">
                <Button
                  variant="ghost"
                  size="sm"
                  type="button"
                  aria-label={t("Move up")}
                  disabled={index === 0}
                  onClick={() => moveLibrary(index, index - 1)}
                >
                  <ArrowUp size={14} />
                </Button>
                <Button
                  variant="ghost"
                  size="sm"
                  type="button"
                  aria-label={t("Move down")}
                  disabled={index === orderedLibraries.length - 1}
                  onClick={() => moveLibrary(index, index + 1)}
                >
                  <ArrowDown size={14} />
                </Button>
                <Switch
                  aria-label={lib.name}
                  checked={!lib.ownerOnly && !hiddenLibraries.has(lib.id)}
                  disabled={lib.ownerOnly}
                  onChange={(e) => {
                    const next = new Set(hiddenLibraries);
                    if (e.target.checked) next.delete(lib.id);
                    else next.add(lib.id);
                    patch({ hiddenLibraries: [...next] });
                  }}
                />
              </div>
            }
          />
        )),
      )}

      {group(
        "home",
        t("Home rows"),
        data.rowKinds.map((kind) => (
          <SettingsRow
            key={kind}
            className="max-sm:flex-row max-sm:items-center"
            title={rowLabel(kind)}
            control={
              <Switch
                aria-label={rowLabel(kind)}
                checked={!hiddenRows.has(kind)}
                onChange={(e) => {
                  const next = new Set(hiddenRows);
                  if (e.target.checked) next.delete(kind);
                  else next.add(kind);
                  patch({ hiddenRows: [...next] });
                }}
              />
            }
          />
        )),
      )}

      {group(
        "languages",
        t("Audio and subtitles"),
        <>
          <SettingsRow
            stacked
            title={t("Audio languages")}
            control={
              <OrderedLanguagePicker
                ariaLabel={t("Audio languages")}
                value={draft.audioLanguages}
                disabled={locked("languages") || saving}
                onChange={(audioLanguages) => patch({ audioLanguages })}
              />
            }
          />
          <SettingsRow
            stacked
            title={t("Subtitle languages")}
            control={
              <OrderedLanguagePicker
                ariaLabel={t("Subtitle languages")}
                value={draft.subtitleLanguages}
                disabled={locked("languages") || saving}
                onChange={(subtitleLanguages) => patch({ subtitleLanguages })}
              />
            }
          />
          <SettingsRow
            title={t("Subtitles")}
            control={
              <Select
                className="w-full sm:w-64"
                aria-label={t("Subtitles")}
                value={draft.subtitleMode ?? "off"}
                onChange={(e) => patch({ subtitleMode: e.currentTarget.value })}
              >
                {SUBTITLE_MODES.map((o) => (
                  <option key={o.value} value={o.value}>
                    {o.label}
                  </option>
                ))}
              </Select>
            }
          />
        </>,
      )}

      {group(
        "quality",
        t("Quality"),
        <>
          <SettingsRow
            title={t("Preferred quality")}
            description={
              byOwner && data.qualityCapped
                ? t("A quality cap is set for this viewer.")
                : t(
                    "Plays the best copy at or below this quality when there is one. It never forces a conversion.",
                  )
            }
            control={
              <Select
                className="w-full sm:w-48"
                aria-label={t("Preferred quality")}
                value={draft.preferredQuality ?? "auto"}
                disabled={byOwner && data.qualityCapped}
                onChange={(e) => patch({ preferredQuality: e.currentTarget.value })}
              >
                {QUALITIES.map((q) => (
                  <option key={q} value={q}>
                    {qualityLabel(q)}
                  </option>
                ))}
              </Select>
            }
          />
          {choices.length > 0 ? (
            <SettingsRow
              title={byOwner ? t("Picked versions") : t("Your choices")}
              description={
                byOwner
                  ? t(
                      "Versions this viewer picked in an app. Ether plays them again until you use automatic.",
                    )
                  : t(
                      "Versions you picked in an app. Ether plays them again until you use automatic.",
                    )
              }
            />
          ) : null}
          {choices.map((choice) => (
            <SettingsRow
              key={choice.id}
              className="max-sm:flex-row max-sm:items-center"
              title={choice.title}
              description={choiceDetail(choice)}
              control={
                <Button
                  variant="outline"
                  size="sm"
                  type="button"
                  aria-label={t("Use automatic for {title}", { title: choice.title })}
                  onClick={() => void useAutomatic(choice.id)}
                >
                  {t("Use automatic")}
                </Button>
              }
            />
          ))}
        </>,
      )}

      {group(
        "rating",
        t("Content rating limit"),
        <RatingLimitRow
          value={draft.maxContentRating ?? ""}
          disabled={locked("rating") || saving}
          onChange={(maxContentRating) => patch({ maxContentRating })}
        />,
      )}

      {group(
        "bedtime",
        t("Bedtime"),
        <>
          <SettingsRow
            className="max-sm:flex-row max-sm:items-center"
            title={t("Bedtime")}
            control={
              <Switch
                aria-label={t("Bedtime")}
                checked={!!draft.bedtime}
                onChange={(e) =>
                  patch({
                    allowedHours: [],
                    bedtime: e.target.checked
                      ? { ...(draft.bedtime ?? {}), time: "22:00", wakeTime: "06:00" }
                      : null,
                  })
                }
              />
            }
          />
          {draft.bedtime ? (
            <>
              <SettingsRow
                title={t("Bedtime on school nights")}
                control={
                  <input
                    type="time"
                    className="rounded border border-border bg-background px-3 py-2"
                    aria-label={t("Bedtime on school nights")}
                    value={draft.bedtime.time}
                    onChange={(e) =>
                      patch({ bedtime: { ...draft.bedtime!, time: e.target.value } })
                    }
                  />
                }
              />
              <SettingsRow
                title={t("Bedtime on weekend nights")}
                control={
                  <input
                    type="time"
                    className="rounded border border-border bg-background px-3 py-2"
                    aria-label={t("Bedtime on weekend nights")}
                    value={draft.bedtime.weekendTime ?? ""}
                    onChange={(e) =>
                      patch({
                        bedtime: { ...draft.bedtime!, weekendTime: e.target.value || undefined },
                      })
                    }
                  />
                }
              />
              <SettingsRow
                title={t("Wake time")}
                control={
                  <input
                    type="time"
                    className="rounded border border-border bg-background px-3 py-2"
                    aria-label={t("Wake time")}
                    value={draft.bedtime.wakeTime || "06:00"}
                    onChange={(e) =>
                      patch({ bedtime: { ...draft.bedtime!, wakeTime: e.target.value } })
                    }
                  />
                }
              />
            </>
          ) : null}
        </>,
      )}

      {group(
        "blocked",
        t("Blocked genres and keywords"),
        <>
          <SettingsRow
            stacked
            title={t("Blocked genres")}
            control={
              <ListText
                ariaLabel={t("Blocked genres")}
                value={draft.blockedGenres}
                disabled={locked("blocked") || saving}
                onChange={(blockedGenres) => patch({ blockedGenres })}
              />
            }
          />
          <SettingsRow
            stacked
            title={t("Blocked keywords")}
            control={
              <ListText
                ariaLabel={t("Blocked keywords")}
                value={draft.blockedKeywords}
                disabled={locked("blocked") || saving}
                onChange={(blockedKeywords) => patch({ blockedKeywords })}
              />
            }
          />
        </>,
      )}

      {data.liveTVAvailable
        ? group(
            "livetv",
            t("Live TV"),
            <>
              <SettingsRow
                className="max-sm:flex-row max-sm:items-center"
                title={t("Live TV")}
                control={
                  <Switch
                    aria-label={t("Live TV")}
                    checked={draft.liveTV !== false}
                    onChange={(e) => patch({ liveTV: e.target.checked })}
                  />
                }
              />
              <SettingsRow
                className="max-sm:flex-row max-sm:items-center"
                title={t("Personal channel")}
                control={
                  <Switch
                    aria-label={t("Personal channel")}
                    checked={draft.personalChannel !== false}
                    onChange={(e) => patch({ personalChannel: e.target.checked })}
                  />
                }
              />
              {draft.personalChannel !== false ? (
                <SettingsRow
                  title={t("Channel name")}
                  control={
                    <Input
                      className="w-full sm:w-64"
                      aria-label={t("Channel name")}
                      maxLength={80}
                      value={draft.personalChannelName ?? ""}
                      onChange={(e) => patch({ personalChannelName: e.target.value })}
                    />
                  }
                />
              ) : null}
            </>,
          )
        : null}

      {group(
        "catalogue",
        t("Hide titles"),
        <>
          <p className="px-5 pt-4 text-sm text-fg-muted">
            {byOwner
              ? t(
                  "Hides more titles, on top of your rules. The viewer can undo these unless you lock this; to block a title for good, use your own rules for this viewer.",
                )
              : data.kid
                ? t(
                    "Hide movies and shows you don't want to see. Anything a parent or the server owner blocked stays blocked.",
                  )
                : t("Your own rules hide more titles. The server owner's rules still apply.")}
          </p>
          {hides.map((rule, index) => {
            const simple = simpleRule(rule);
            return (
              <SettingsRow
                key={index}
                stacked
                title={t("Rule {number}", { number: index + 1 })}
                control={
                  <div className="flex flex-wrap items-start gap-2">
                    {simple ? (
                      <>
                        {simple.field !== "title" ? (
                          <Select
                            className="w-full sm:w-40"
                            aria-label={t("Hide")}
                            value={rule.mediaType}
                            onChange={(e) =>
                              setHide(
                                index,
                                makeRule(e.currentTarget.value, simple.field, simple.values),
                              )
                            }
                          >
                            <option value="mixed">{t("Movies and shows")}</option>
                            <option value="movie">{t("Movies")}</option>
                            <option value="show">{t("TV shows")}</option>
                          </Select>
                        ) : null}
                        <Select
                          className="w-full sm:w-36"
                          aria-label={t("Where")}
                          value={simple.field}
                          onChange={(e) =>
                            setHide(
                              index,
                              // Title keys and words never carry over to each other.
                              makeRule(
                                e.currentTarget.value === "title" ? "mixed" : rule.mediaType,
                                e.currentTarget.value,
                                simple.field === "title" || e.currentTarget.value === "title"
                                  ? []
                                  : simple.values,
                              ),
                            )
                          }
                        >
                          {HIDE_FIELDS.map((field) => (
                            <option key={field} value={field}>
                              {hideFieldLabel(field)}
                            </option>
                          ))}
                        </Select>
                        <div className="min-w-0 flex-1">
                          {simple.field === "title" ? (
                            <HideTitlePicker
                              picked={pickedTitles(rule)}
                              search={findTitles}
                              disabled={locked("catalogue") || saving}
                              onChange={(picked) => setHide(index, titleRule(picked))}
                            />
                          ) : (
                            <ListText
                              ariaLabel={hideFieldLabel(simple.field)}
                              value={simple.values}
                              disabled={locked("catalogue") || saving}
                              onChange={(values) =>
                                setHide(index, makeRule(rule.mediaType, simple.field, values))
                              }
                            />
                          )}
                        </div>
                      </>
                    ) : (
                      <span className="text-sm text-fg-muted">
                        {rule.name || t("Rule {number}", { number: index + 1 })}
                      </span>
                    )}
                    <Button
                      variant="ghost"
                      size="sm"
                      type="button"
                      aria-label={t("Remove")}
                      onClick={() => patch({ catalogueHides: hides.filter((_, i) => i !== index) })}
                    >
                      <X size={14} />
                    </Button>
                  </div>
                }
              />
            );
          })}
          <div className="px-5 py-4">
            <Button
              variant="outline"
              type="button"
              disabled={hides.length >= maxHides}
              onClick={() => patch({ catalogueHides: [...hides, makeRule("mixed", "title", [])] })}
            >
              {t("Add rule")}
            </Button>
          </div>
        </>,
      )}
    </div>
  );
}
