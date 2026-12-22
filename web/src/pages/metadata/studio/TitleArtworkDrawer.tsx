import {
  Button,
  SearchSelect,
  Spinner,
  SubtabNav,
  cn,
  toast,
  type ContextMenuEntry,
} from "@braedonsaunders/appkit-ui";
import { ChevronDown, ImageIcon, Pin, Puzzle, RotateCcw, Trash2, Upload } from "lucide-react";
import {
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import { createPortal } from "react-dom";
import { Link } from "react-router-dom";
import { useAppOptional } from "../../../app-context";
import { ActionMenu } from "../../../components/ActionMenu";
import { Artwork } from "../../../components/Artwork";
import { Drawer } from "../../../components/Drawer";
import { ErrorPanel, MutationError } from "../../../components/feedback";
import { ListInput } from "../../../components/fields";
import { TitleSearch } from "../../../components/pickers";
import { t } from "../../../i18n";
import { searchSelectLabels } from "../../../i18n/appkit-labels";
import { useLocale } from "../../../i18n/react";
import { API_BASE, api, apiFetch } from "../../../lib/api";
import type { TitleCard } from "../../../lib/contract";
import { useAsync } from "../../../lib/hooks";
import { titleScheduleApi } from "../../libraries/browser/titleSchedule";
import { MediuxSets } from "./MediuxSets";

export type TitleArtworkTab = "mediux" | "tmdb" | "plugins" | "upload";

type Variant = { path: string; language?: string; tags?: string[] };
type Art = {
  posters?: Variant[];
  backdrops?: Variant[];
  stills?: Variant[];
  pinnedPoster?: string;
  pinnedBackdrop?: string;
  pinnedStill?: string;
};

/** The item a tab edits: the title itself, one of its seasons, or one episode. */
type Part = {
  key: string;
  type: "title" | "season" | "episode" | "collection";
  label: string;
};

export function useCanChangeArtwork() {
  const boot = useAppOptional()?.boot;
  return Boolean(boot?.authenticated && !boot.admins);
}

export function titleArtworkTarget(title: TitleCard): Part {
  const { type, key, title: label } = title;
  return { key, type: type === "season" || type === "episode" ? type : "title", label };
}

export function appendArtworkRevision(url: string | undefined, revision: number) {
  return url && revision ? url + (url.includes("?") ? "&" : "?") + "refresh=" + revision : url;
}

/** The actions for a season, episode or collection already in view. */
export function ArtworkActionsMenu({
  target,
  label,
  items = [],
  onSaved,
}: {
  target?: Part;
  label?: string;
  items?: ContextMenuEntry[];
  onSaved: () => void;
}) {
  const [open, setOpen] = useState(false);
  const trigger = useRef<HTMLButtonElement>(null);
  return (
    <>
      <ActionMenu
        triggerRef={trigger}
        label={label}
        variant="outline"
        scrollable
        items={[
          ...(target
            ? [
                {
                  key: "artwork",
                  label: t("Change artwork…"),
                  icon: ImageIcon,
                  onSelect: () => setOpen(true),
                },
              ]
            : []),
          ...items,
        ]}
      />
      {target ? (
        <TitleArtworkDrawer
          open={open}
          fixedTarget={target}
          restoreFocusTo={() => trigger.current}
          onClose={() => setOpen(false)}
          onSaved={onSaved}
        />
      ) : null}
    </>
  );
}

/** A collection the server can address with a rating key (not every collection has one). */
type CollectionTarget = { key: string; name: string };

function displayLanguage(locale: string, code: string) {
  try {
    return new Intl.DisplayNames([locale], { type: "language" }).of(code) ?? code;
  } catch {
    return code;
  }
}

const seasonLabel = (n: number) =>
  n === 0 ? t("Specials") : t("Season {number}", { number: String(n) });

/**
 * Seasons (with Specials) and, for a chosen season, its episodes. Only loaded
 * when a show's TMDB or Upload tab actually needs a part picker.
 */
function useShowParts(show: TitleCard | null, enabled: boolean, season: number | null) {
  const key = show?.type === "show" && enabled ? show.key : null;
  const schedule = useAsync(
    async (signal) => (key ? titleScheduleApi.show(key, signal) : null),
    [key],
    key ?? "",
  );
  const episodes = useAsync(
    async (signal) => (key && season != null ? titleScheduleApi.season(key, season, signal) : []),
    [key, season],
    `${key}:${season}`,
  );
  return { schedule, episodes };
}

/** One title's artwork: MediUX sets, TMDB choices, plugin art and uploads, edited in a drawer. */
export function TitleArtworkDrawer({
  open,
  title = null,
  fixedTarget,
  lang = "en",
  initialTab = "mediux",
  onPickTitle,
  onClose,
  onSaved,
  restoreFocusTo,
}: {
  open: boolean;
  title?: TitleCard | null;
  fixedTarget?: Part;
  lang?: string;
  initialTab?: TitleArtworkTab;
  onPickTitle?: (card: TitleCard) => void;
  onClose: () => void;
  onSaved: () => void;
  restoreFocusTo?: () => HTMLElement | null;
}) {
  const { locale } = useLocale();
  const [tab, setTab] = useState<TitleArtworkTab>(initialTab);
  const [importOpen, setImportOpen] = useState(false);
  const [pickerOpen, setPickerOpen] = useState(false);
  const pickerId = useId();
  const [footerEl, setFooterEl] = useState<HTMLDivElement | null>(null);
  const [part, setPart] = useState<Part | null>(null);
  const [season, setSeason] = useState<number | null>(null);
  const [collection, setCollection] = useState<CollectionTarget | null>(null);

  useEffect(() => {
    if (open) {
      setTab(initialTab);
    } else {
      setImportOpen(false);
      setPickerOpen(false);
      setPart(null);
      setSeason(null);
      setCollection(null);
    }
  }, [open, initialTab]);
  useEffect(() => {
    setPart(null);
    setSeason(null);
  }, [title?.key]);
  const collections = useAsync(
    async () =>
      pickerOpen
        ? (await api.collections())
            .map((c) => ({ key: c.key ?? "", name: c.name }))
            .filter((c) => c.key)
        : null,
    [pickerOpen],
  );

  const tabs = useMemo(
    () => [
      { key: "mediux", label: t("MediUX Sets") },
      { key: "tmdb", label: t("TMDB") },
      { key: "plugins", label: t("Plugins") },
      { key: "upload", label: t("Upload") },
    ],
    [locale],
  );

  const target =
    fixedTarget ??
    (collection
      ? { key: collection.key, type: "collection" as const, label: collection.name }
      : title
        ? (part ?? titleArtworkTarget(title))
        : null);
  const usesParts = !fixedTarget && !collection && (tab === "tmdb" || tab === "upload");
  const parts = useShowParts(title, open && usesParts, season);

  const subtitle = collection
    ? t("{name} (collection)", { name: collection.name })
    : title
      ? title.year
        ? t("{title} ({year})", { title: title.title, year: String(title.year) })
        : title.title
      : t("Choose a title");

  const titlePickerButton = (
    <button
      type="button"
      aria-expanded={pickerOpen}
      aria-controls={pickerId}
      aria-label={t("Change title: {title}", { title: subtitle })}
      onClick={() => setPickerOpen((v) => !v)}
      className="inline-flex max-w-full items-center gap-1 rounded text-sm text-fg-muted hover:text-fg focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50"
    >
      <span className="truncate">{subtitle}</span>
      <ChevronDown
        size={13}
        aria-hidden="true"
        className={cn("shrink-0 transition-transform", pickerOpen && "rotate-180")}
      />
    </button>
  );

  // The chooser opens in the drawer body: a popover inside the drawer header
  // would sit outside the dialog's focus trap.
  const titlePicker = pickerOpen ? (
    <div id={pickerId} className="space-y-2 rounded-xl border border-border bg-bg-subtle p-3">
      <TitleSearch
        autoFocus
        placeholder={t("Find another movie or show…")}
        onPick={(picked) => {
          setPickerOpen(false);
          setCollection(null);
          onPickTitle?.(picked);
        }}
      />
      {collections.data?.length ? (
        <div className="border-t border-border pt-2">
          <p className="px-1 pb-1 text-[11px] font-semibold uppercase tracking-wide text-fg-subtle">
            {t("Collections")}
          </p>
          <ul className="app-scroll max-h-48 space-y-0.5 overflow-y-auto">
            {collections.data.map((c) => (
              <li key={c.key}>
                <button
                  type="button"
                  aria-pressed={collection?.key === c.key}
                  onClick={() => {
                    setPickerOpen(false);
                    setCollection(c);
                  }}
                  className={cn(
                    "w-full truncate rounded-md px-2 py-1.5 text-left text-sm hover:bg-surface-hover",
                    collection?.key === c.key ? "bg-primary-subtle text-primary" : "text-fg",
                  )}
                >
                  {c.name}
                </button>
              </li>
            ))}
          </ul>
        </div>
      ) : null}
    </div>
  ) : null;

  function onDrawerKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (!open || event.defaultPrevented || !(event.target instanceof HTMLElement)) return;
    const dialog = event.target.closest<HTMLElement>('[role="dialog"]');
    if (!dialog || document.querySelector("[data-ui-overlay]")) return;
    if (event.key === "Escape") {
      event.stopPropagation();
      onClose();
    }
    // Episode details can already be stacked over a title inspector. When the
    // artwork drawer is third, its Tab handling must take precedence over both.
    if (event.key === "Tab" && document.querySelectorAll("[data-drawer-layer]").length > 2) {
      event.stopPropagation();
      const focusable = Array.from(
        dialog.querySelectorAll<HTMLElement>(
          'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), a[href], [tabindex="0"]',
        ),
      ).filter((el) => el.offsetParent !== null && el.tabIndex >= 0);
      const index = focusable.indexOf(event.target);
      const next = event.shiftKey
        ? (focusable[index - 1] ?? focusable.at(-1))
        : (focusable[index + 1] ?? focusable[0]);
      event.preventDefault();
      next?.focus();
    }
  }

  const drawer = (
    <Drawer
      open={open}
      onClose={onClose}
      onExitComplete={() => restoreFocusTo?.()?.focus({ preventScroll: true })}
      title={t("Title artwork")}
      description={fixedTarget ? fixedTarget.label : titlePickerButton}
      documentTitle={target?.label}
      size="lg"
      headerActions={
        target ? (
          <Button
            size="sm"
            variant="outline"
            aria-pressed={importOpen}
            onClick={() => {
              setTab("mediux");
              setImportOpen((v) => !v);
            }}
          >
            {t("Import URL / YAML")}
          </Button>
        ) : null
      }
      subtabs={
        <SubtabNav
          tabs={tabs}
          active={tab}
          onSelect={(key) => setTab(key as TitleArtworkTab)}
          ariaLabel={t("Artwork sources")}
        />
      }
      footer={<div ref={setFooterEl} className="flex w-full" />}
    >
      {titlePicker ? <div className="mb-4">{titlePicker}</div> : null}
      {!target ? (
        <div className="space-y-4">
          <TitleSearch
            placeholder={t("Find a movie or show…")}
            onPick={(picked) => onPickTitle?.(picked)}
          />
          <p className="py-6 text-center text-sm text-fg-muted">
            {t("Search for a movie or show to choose its artwork.")}
          </p>
        </div>
      ) : (
        <div className="space-y-4">
          {usesParts && title?.type === "show" ? (
            <PartPicker
              part={target!}
              season={season}
              parts={parts}
              onSeason={(n) => {
                setSeason(n);
                setPart(
                  n == null
                    ? null
                    : (() => {
                        const s = parts.schedule.data?.seasons?.find((x) => x.season === n);
                        return s?.key
                          ? { key: s.key, type: "season" as const, label: seasonLabel(n) }
                          : null;
                      })(),
                );
              }}
              onPart={setPart}
            />
          ) : null}
          {tab === "mediux" ? (
            <MediuxSets
              targetKey={target.key}
              importOpen={importOpen}
              onImportOpenChange={setImportOpen}
              footer={footerEl}
              onApplied={onSaved}
            />
          ) : tab === "tmdb" && target.type === "collection" ? (
            <p className="py-8 text-center text-sm text-fg-muted">
              {t(
                "TMDB alternates are chosen per movie. Use MediUX Sets or Upload for a collection.",
              )}
            </p>
          ) : tab === "tmdb" ? (
            <TmdbChoices
              target={target}
              lang={lang}
              footer={footerEl}
              onCancel={onClose}
              onSaved={() => {
                onSaved();
                onClose();
              }}
            />
          ) : tab === "plugins" ? (
            <PluginArtwork />
          ) : (
            <UploadArtwork target={target} onSaved={onSaved} />
          )}
        </div>
      )}
    </Drawer>
  );

  return (
    <div className="contents" onKeyDown={onDrawerKeyDown}>
      {drawer}
    </div>
  );
}

function PartPicker({
  part,
  season,
  parts,
  onSeason,
  onPart,
}: {
  part: Part;
  season: number | null;
  parts: ReturnType<typeof useShowParts>;
  onSeason: (n: number | null) => void;
  onPart: (part: Part | null) => void;
}) {
  const seasonId = useId();
  const episodeId = useId();
  const seasons = parts.schedule.data?.seasons ?? [];
  const episodes = parts.episodes.data ?? [];
  return (
    <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
      <div className="space-y-1">
        <label htmlFor={seasonId} className="block text-xs font-medium text-fg-muted">
          {t("Artwork for")}
        </label>
        <SearchSelect
          id={seasonId}
          ariaLabel={t("Artwork for")}
          value={season == null ? "" : String(season)}
          options={[
            { value: "", label: t("Whole show") },
            ...[...seasons]
              .sort((a, b) => a.season - b.season)
              .map((s) => ({ value: String(s.season), label: seasonLabel(s.season) })),
          ]}
          onChange={(v) => onSeason(v === "" ? null : Number(v))}
          {...searchSelectLabels()}
        />
      </div>
      {season != null ? (
        <div className="space-y-1">
          <label htmlFor={episodeId} className="block text-xs font-medium text-fg-muted">
            {t("Episode")}
          </label>
          <SearchSelect
            id={episodeId}
            ariaLabel={t("Episode")}
            value={part.type === "episode" ? part.key : ""}
            options={[
              { value: "", label: t("Season poster") },
              ...episodes.map((e) => ({
                value: e.key,
                label: t("E{number} · {title}", { number: String(e.episode), title: e.title }),
              })),
            ]}
            onChange={(v) => {
              const ep = episodes.find((e) => e.key === v);
              if (!ep) {
                onSeason(season);
                return;
              }
              onPart({
                key: ep.key,
                type: "episode",
                label: t("S{season}E{episode} · {title}", {
                  season: String(ep.season).padStart(2, "0"),
                  episode: String(ep.episode).padStart(2, "0"),
                  title: ep.title,
                }),
              });
            }}
            {...searchSelectLabels()}
          />
        </div>
      ) : null}
    </div>
  );
}

const FANART_HOST = "https://assets.fanart.tv/";

function variantThumbSrc(path: string, tmdbSize: string): string {
  return path.startsWith("https://") ? path : `https://image.tmdb.org/t/p/${tmdbSize}${path}`;
}

function isFanartVariant(path: string): boolean {
  return path.startsWith(FANART_HOST);
}

/** TMDB's alternates for the title, a season poster or an episode still, with pins. */
function TmdbChoices({
  target,
  lang,
  footer,
  onCancel,
  onSaved,
}: {
  target: Part;
  lang: string;
  footer: HTMLElement | null;
  onCancel: () => void;
  onSaved: () => void;
}) {
  const { locale } = useLocale();
  const [art, setArt] = useState<Art>({ posters: [], backdrops: [] });
  const [choices, setChoices] = useState<Art | null>(null);
  const [loadError, setLoadError] = useState<unknown>(null);
  const [saveError, setSaveError] = useState<unknown>(null);
  const [saving, setSaving] = useState(false);
  const [sourceFilter, setSourceFilter] = useState<"all" | "tmdb" | "fanart">("all");
  const [textlessOnly, setTextlessOnly] = useState(false);

  useEffect(() => {
    setSourceFilter("all");
    setTextlessOnly(false);
  }, [target.key]);

  useEffect(() => {
    const ctl = new AbortController();
    setChoices(null);
    setLoadError(null);
    setSaveError(null);
    void Promise.all([
      apiFetch<Art>(`/discovery/overlays/artwork/${target.key}`, { signal: ctl.signal }),
      apiFetch<Art>(`/discovery/overlays/variants/${target.key}?lang=${encodeURIComponent(lang)}`, {
        signal: ctl.signal,
      }),
    ])
      .then(([current, loaded]) => {
        if (ctl.signal.aborted) return;
        setChoices(loaded);
        setArt({
          ...current,
          posters: (loaded.posters ?? []).map((v) => ({
            ...v,
            tags: current.posters?.find((p) => p.path === v.path)?.tags ?? [],
          })),
          backdrops: loaded.backdrops,
        });
      })
      .catch((e) => {
        if (!ctl.signal.aborted) setLoadError(e);
      });
    return () => ctl.abort();
  }, [target.key, lang]);

  const save = async () => {
    setSaving(true);
    setSaveError(null);
    try {
      // Seasons and episodes patch their one slot so other choices stay untouched.
      const body =
        target.type === "season"
          ? { pinnedPoster: art.pinnedPoster ?? "" }
          : target.type === "episode"
            ? { pinnedStill: art.pinnedStill ?? "" }
            : art;
      await apiFetch(`/discovery/overlays/artwork/${target.key}`, {
        method: "PUT",
        body: JSON.stringify(body),
      });
      toast.success(t("Artwork saved"), { description: target.label });
      onSaved();
    } catch (e) {
      setSaveError(e);
    } finally {
      setSaving(false);
    }
  };

  const actions = (
    <div className="flex w-full flex-wrap items-center justify-between gap-2">
      <Button
        variant="ghost"
        disabled={!choices}
        onClick={() => setArt({ ...art, pinnedPoster: "", pinnedBackdrop: "", pinnedStill: "" })}
      >
        <RotateCcw size={14} /> {t("Use automatic choices")}
      </Button>
      <div className="flex flex-wrap gap-2">
        <Button variant="outline" onClick={onCancel}>
          {t("Cancel")}
        </Button>
        <Button disabled={!choices || saving} onClick={() => void save()}>
          {saving ? t("Saving…") : t("Save title artwork")}
        </Button>
      </div>
    </div>
  );
  if (loadError) return <ErrorPanel error={loadError} />;
  if (!choices)
    return (
      <div className="py-10 text-center">
        <Spinner size={20} label={t("Loading artwork choices")} />
        <FooterPortal target={footer}>{actions}</FooterPortal>
      </div>
    );

  const stills = target.type === "episode";
  const posterList = stills ? (choices.stills ?? []) : (choices.posters ?? []);
  const pinnedKey: "pinnedPoster" | "pinnedStill" = stills ? "pinnedStill" : "pinnedPoster";
  const fanartCount = stills ? 0 : posterList.filter((v) => isFanartVariant(v.path)).length;
  const tmdbCount = stills ? posterList.length : posterList.length - fanartCount;
  const textlessCount = stills ? 0 : posterList.filter((v) => !v.language).length;
  const showSourceFilters = !stills && fanartCount > 0 && tmdbCount > 0;
  const showTextlessFilter = !stills && textlessCount > 0 && textlessCount < posterList.length;
  const visiblePosters = stills
    ? posterList
    : posterList.filter((v) => {
        if (sourceFilter === "fanart" && !isFanartVariant(v.path)) return false;
        if (sourceFilter === "tmdb" && isFanartVariant(v.path)) return false;
        if (textlessOnly && v.language) return false;
        return true;
      });
  const filterChipClass = (active: boolean) =>
    cn(
      "rounded-md border px-2 py-1 text-[11px] font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary",
      active
        ? "border-primary bg-primary/10 text-fg"
        : "border-border bg-surface text-fg-muted hover:text-fg",
    );

  return (
    <div className="space-y-6">
      {saveError ? <MutationError error={saveError} /> : null}
      <section className="space-y-3" aria-label={stills ? t("Episode stills") : t("Posters")}>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="text-sm font-semibold text-fg">
            {stills ? t("Episode still") : t("Poster")}
          </h3>
          {showSourceFilters || showTextlessFilter ? (
            <div className="flex flex-wrap items-center gap-1.5">
              {showSourceFilters ? (
                <div
                  className="flex items-center gap-1"
                  role="group"
                  aria-label={t("Filter by source")}
                >
                  <button
                    type="button"
                    aria-pressed={sourceFilter === "all"}
                    className={filterChipClass(sourceFilter === "all")}
                    onClick={() => setSourceFilter("all")}
                  >
                    {t("All ({count})", { count: posterList.length })}
                  </button>
                  <button
                    type="button"
                    aria-pressed={sourceFilter === "tmdb"}
                    className={filterChipClass(sourceFilter === "tmdb")}
                    onClick={() => setSourceFilter("tmdb")}
                  >
                    {t("TMDB ({count})", { count: tmdbCount })}
                  </button>
                  <button
                    type="button"
                    aria-pressed={sourceFilter === "fanart"}
                    className={filterChipClass(sourceFilter === "fanart")}
                    onClick={() => setSourceFilter("fanart")}
                  >
                    {t("Fanart.tv ({count})", { count: fanartCount })}
                  </button>
                </div>
              ) : null}
              {showTextlessFilter ? (
                <button
                  type="button"
                  aria-pressed={textlessOnly}
                  className={filterChipClass(textlessOnly)}
                  onClick={() => setTextlessOnly((on) => !on)}
                >
                  {t("Textless ({count})", { count: textlessCount })}
                </button>
              ) : null}
            </div>
          ) : null}
        </div>
        {visiblePosters.length ? (
          <div className={cn("grid gap-3", stills ? "grid-cols-2" : "grid-cols-2 sm:grid-cols-4")}>
            {visiblePosters.map((variant) => {
              const pinned = art[pinnedKey] === variant.path;
              return (
                <div key={variant.path} className="space-y-2">
                  <button
                    type="button"
                    aria-pressed={pinned}
                    aria-label={
                      stills
                        ? t("Pin still {path}", { path: variant.path })
                        : variant.language
                          ? t("Pin poster ({language})", { language: variant.language })
                          : t("Pin poster (textless)")
                    }
                    className={cn(
                      "relative block w-full overflow-hidden rounded-lg border-2",
                      pinned ? "border-primary" : "border-transparent",
                    )}
                    onClick={() => setArt({ ...art, [pinnedKey]: pinned ? "" : variant.path })}
                  >
                    <Artwork
                      src={variantThumbSrc(variant.path, stills ? "w300" : "w185")}
                      alt={
                        stills
                          ? t("Episode still")
                          : variant.language
                            ? t("Poster ({language})", { language: variant.language })
                            : t("Poster (textless)")
                      }
                      className={stills ? "aspect-video" : "aspect-[2/3]"}
                    />
                    {pinned ? (
                      <span className="absolute left-1.5 top-1.5 inline-flex items-center gap-1 rounded bg-primary px-1.5 py-0.5 text-[11px] font-medium text-primary-fg">
                        <Pin size={11} /> {t("Pinned")}
                      </span>
                    ) : null}
                    {!stills && !variant.language ? (
                      <span className="absolute bottom-1.5 left-1.5 rounded bg-black/70 px-1.5 py-0.5 text-[10px] font-medium text-white">
                        {t("Textless")}
                      </span>
                    ) : null}
                    {isFanartVariant(variant.path) ? (
                      <span className="absolute bottom-1.5 right-1.5 rounded bg-black/70 px-1.5 py-0.5 text-[10px] font-medium text-white">
                        Fanart.tv
                      </span>
                    ) : null}
                  </button>
                  {!stills && target.type === "title" ? (
                    <ListInput
                      ariaLabel={t("Focus tags for {path}", { path: variant.path })}
                      placeholder={t("Drama, actor name")}
                      value={art.posters?.find((p) => p.path === variant.path)?.tags ?? []}
                      onChange={(tags) =>
                        setArt((current) => ({
                          ...current,
                          posters:
                            current.posters?.map((p) =>
                              p.path === variant.path ? { ...p, tags: tags.map(String) } : p,
                            ) ?? [],
                        }))
                      }
                    />
                  ) : null}
                </div>
              );
            })}
          </div>
        ) : posterList.length > 0 ? (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border bg-bg-subtle px-3 py-2.5 text-xs text-fg-muted">
            <span>{t("No posters match the current filters.")}</span>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => {
                setSourceFilter("all");
                setTextlessOnly(false);
              }}
            >
              {t("Show all")}
            </Button>
          </div>
        ) : (
          <p className="flex items-center gap-2 text-sm text-fg-muted">
            <ImageIcon size={14} />{" "}
            {stills
              ? t("TMDB has no alternate stills for this episode.")
              : t("TMDB has no alternate posters for this title.")}
          </p>
        )}
      </section>
      {target.type === "title" ? (
        <section className="space-y-2">
          <label htmlFor="pinned-backdrop" className="block text-sm font-semibold text-fg">
            {t("Backdrop")}
          </label>
          <div className="metadata-backdrops">
            {choices.backdrops?.map((v, index) => (
              <button
                type="button"
                key={v.path}
                aria-label={
                  v.language
                    ? t("Pin backdrop {number} ({language})", {
                        number: index + 1,
                        language: v.language,
                      })
                    : t("Pin backdrop {number} (textless)", { number: index + 1 })
                }
                aria-pressed={art.pinnedBackdrop === v.path}
                onClick={() =>
                  setArt({
                    ...art,
                    pinnedBackdrop: art.pinnedBackdrop === v.path ? "" : v.path,
                  })
                }
                className={cn(
                  "relative overflow-hidden rounded-lg border-2",
                  art.pinnedBackdrop === v.path ? "border-primary" : "border-transparent",
                )}
              >
                <Artwork
                  src={variantThumbSrc(v.path, "w300")}
                  alt={t("Backdrop {number}", { number: index + 1 })}
                  className="aspect-video"
                />
                {!v.language ? (
                  <span className="absolute bottom-1.5 left-1.5 rounded bg-black/70 px-1.5 py-0.5 text-[10px] font-medium text-white">
                    {t("Textless")}
                  </span>
                ) : null}
                {isFanartVariant(v.path) ? (
                  <span className="absolute bottom-1.5 right-1.5 rounded bg-black/70 px-1.5 py-0.5 text-[10px] font-medium text-white">
                    Fanart.tv
                  </span>
                ) : null}
              </button>
            ))}
          </div>
          <SearchSelect
            id="pinned-backdrop"
            ariaLabel={t("Backdrop")}
            value={art.pinnedBackdrop || ""}
            options={[
              { value: "", label: t("Automatic textless backdrop") },
              ...(art.pinnedBackdrop &&
              !(choices.backdrops ?? []).some((v) => v.path === art.pinnedBackdrop)
                ? [{ value: art.pinnedBackdrop, label: t("Pinned") }]
                : []),
              ...(choices.backdrops ?? []).map((v, index) => {
                const langLabel = v.language ? displayLanguage(locale, v.language) : t("Textless");
                return {
                  value: v.path,
                  label: t("Backdrop {number}", { number: index + 1 }),
                  hint: isFanartVariant(v.path) ? `Fanart.tv · ${langLabel}` : langLabel,
                };
              }),
            ]}
            onChange={(pinnedBackdrop) => setArt({ ...art, pinnedBackdrop })}
            {...searchSelectLabels()}
          />
        </section>
      ) : null}
      <FooterPortal target={footer}>{actions}</FooterPortal>
    </div>
  );
}

function FooterPortal({ target, children }: { target: HTMLElement | null; children: ReactNode }) {
  return target ? createPortal(children, target) : null;
}

/** Plugin artwork is per plugin-owned item today; regular titles have no plugin art route. */
function PluginArtwork() {
  return (
    <div className="flex flex-col items-center gap-3 px-6 py-10 text-center">
      <span className="grid h-10 w-10 place-items-center rounded-full bg-bg-subtle text-fg-muted">
        <Puzzle size={18} aria-hidden="true" />
      </span>
      <p className="max-w-sm text-sm text-fg-muted">
        {t("No installed plugin offers artwork for this title.")}
      </p>
      <Button asChild size="sm" variant="outline">
        <Link to="/plugins">{t("Browse plugins")}</Link>
      </Button>
    </div>
  );
}

type UploadKind = "poster" | "backdrop" | "logo" | "still";

function uploadKinds(target: Part): UploadKind[] {
  if (target.type === "episode") return ["still"];
  if (target.type === "season") return ["poster"];
  if (target.type === "collection") return ["poster", "backdrop"];
  return ["poster", "backdrop", "logo"];
}

function uploadLabel(kind: UploadKind) {
  return {
    poster: t("Poster"),
    backdrop: t("Backdrop"),
    logo: t("ClearLogo"),
    still: t("Episode title card"),
  }[kind];
}

/** Owner uploads, stored with the title so every cluster node serves the same image. */
function UploadArtwork({ target, onSaved }: { target: Part; onSaved: () => void }) {
  return (
    <ul className="space-y-3" aria-label={t("Uploaded artwork")}>
      {uploadKinds(target).map((kind) => (
        <UploadRow key={`${target.key}:${kind}`} target={target} kind={kind} onSaved={onSaved} />
      ))}
    </ul>
  );
}

function UploadRow({
  target,
  kind,
  onSaved,
}: {
  target: Part;
  kind: UploadKind;
  onSaved: () => void;
}) {
  const inputId = useId();
  const input = useRef<HTMLInputElement>(null);
  const [version, setVersion] = useState(0);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const path = `/catalog/title/${encodeURIComponent(target.key)}/manual-artwork/${kind}`;
  const landscape = kind === "backdrop" || kind === "still";

  const upload = async (file: File) => {
    setBusy(true);
    setError(null);
    try {
      const form = new FormData();
      form.append("file", file);
      await apiFetch(path, { method: "POST", body: form });
      setVersion((v) => v + 1);
      toast.success(t("Artwork uploaded"), { description: target.label });
      onSaved();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
      if (input.current) input.current.value = "";
    }
  };
  const remove = async () => {
    setBusy(true);
    setError(null);
    try {
      await apiFetch(path, { method: "DELETE" });
      setVersion((v) => v + 1);
      toast.success(t("Uploaded artwork removed"), { description: target.label });
      onSaved();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };

  return (
    <li className="flex items-center gap-3 rounded-xl border border-border bg-surface p-3">
      <div
        className={cn(
          "shrink-0 overflow-hidden rounded-md",
          landscape || kind === "logo" ? "w-32" : "w-20",
        )}
      >
        <Artwork
          src={`${API_BASE}${path}?v=${version}`}
          alt={t("Uploaded {kind}", { kind: uploadLabel(kind) })}
          title={t("No upload")}
          className={landscape ? "aspect-video" : kind === "logo" ? "aspect-[2/1]" : "aspect-[2/3]"}
          imgClassName="object-contain"
        />
      </div>
      <div className="min-w-0 flex-1 space-y-1">
        <p className="text-sm font-medium text-fg">{uploadLabel(kind)}</p>
        <p className="truncate text-xs text-fg-muted">{target.label}</p>
        {error ? <MutationError error={error} /> : null}
      </div>
      <div className="flex shrink-0 flex-wrap justify-end gap-2">
        <input
          ref={input}
          id={inputId}
          type="file"
          accept="image/jpeg,image/png,image/webp"
          className="sr-only"
          onChange={(e) => {
            const file = e.currentTarget.files?.[0];
            if (file) void upload(file);
          }}
        />
        <Button
          size="sm"
          variant="outline"
          disabled={busy}
          onClick={() => input.current?.click()}
          aria-label={t("Upload {kind}", { kind: uploadLabel(kind) })}
        >
          <Upload size={14} aria-hidden="true" />
          {busy ? t("Uploading…") : t("Upload")}
        </Button>
        <Button
          size="sm"
          variant="ghost"
          disabled={busy}
          onClick={() => void remove()}
          aria-label={t("Remove uploaded {kind}", { kind: uploadLabel(kind) })}
        >
          <Trash2 size={14} aria-hidden="true" />
        </Button>
      </div>
    </li>
  );
}
