// Recommendations: the designer for every page of rows (design §2.6). A slim
// toolbar picks the page, who it's edited for and how it's previewed; the
// page settings live in a drawer. The page itself takes the full width: it
// is the only list of rows, and it is the live preview.
// One drawer adds and edits rows. Every edit goes into one page draft, kept
// in local storage until Save or Discard.
import {
  Badge,
  Button,
  EmptyState,
  Input,
  Popover,
  Select,
  SearchSelect,
  Spinner,
  Switch,
  cn,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import {
  AlertTriangle,
  CalendarClock,
  ChevronDown,
  ChevronRight,
  Eye,
  EyeOff,
  X,
  GripVertical,
  Library,
  Pin,
  Plus,
  RotateCcw,
  Save,
  Settings2,
  ShieldCheck,
  SlidersHorizontal,
  Sparkles,
  Trash2,
  Undo2,
  User,
  Users,
} from "lucide-react";
import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
} from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { RatingLimitRow } from "../../components/UserLimits";
import {
  equalValue,
  pageSettingKeys,
  rebasePage,
  rowEdits,
  saveScope,
  variantEdits,
} from "./draftChanges";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { SubtabNav } from "../../components/layout";
import { useViewers, viewerName } from "../../components/pickers";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { Workspace } from "../../components/workspace";
import { t, tn } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { ApiError, api, errorMessage, isAbort } from "../../lib/api";
import type { Device, Viewer } from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import {
  PAGE_HOME,
  FEATURED_BANNER,
  audienceNeedsViewer,
  variantFor,
  clearOverride,
  deviceLabel,
  effectiveLength,
  effectiveRow,
  experienceLabel,
  formatPreviewAt,
  hasOverride,
  insertRow,
  normalizePins,
  pinRowsInListOrder,
  newRowId,
  loadDraft,
  moveRow,
  hasCollectionCardSelection,
  peekDraft,
  removeRow,
  replaceRow,
  rowForSource,
  scheduleSummary,
  setOverride,
  storeDraft,
  toLocalInput,
  withMode,
  type PageDoc,
  type PageLength,
  type PageRow,
  type PageSource,
  type PageSummary,
  type PagePreview,
  type PreviewRow,
  type RowPage,
  type RowPlacement,
} from "../../lib/pages";
import {
  collectionIdsFromAddParam,
  pageFitsCollection,
  recommendationContext,
  rememberRecommendationContext,
} from "../../lib/recommendations";
import { RowDrawer, type DrawerState } from "./RowDrawer";
import {
  KindChip,
  PlacementChip,
  previewCountReason,
  previewHiddenReason,
  RowBody,
  VelaOnlyChip,
} from "./RowVisuals";
import { ChildSetup } from "./ChildSetup";
import { TuningPanel } from "./TuningPanel";

const DEVICES: Device[] = ["tv", "mobile", "desktop", "web"];

// ---------------------------------------------------------------- small parts

function Section({ title, hint, children }: { title: string; hint?: string; children: ReactNode }) {
  return (
    <section className="space-y-2" aria-label={title}>
      <div>
        <h3 className="text-xs font-semibold uppercase tracking-wider text-fg-subtle">{title}</h3>
        {hint ? <p className="mt-0.5 text-sm text-fg-muted">{hint}</p> : null}
      </div>
      <div className="space-y-3 rounded-xl border border-border bg-surface p-3.5 text-sm">
        {children}
      </div>
    </section>
  );
}

function Line({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <div className="space-y-1 border-t border-border-subtle pt-3 first:border-0 first:pt-0">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <span className="font-medium text-fg">{label}</span>
        {children}
      </div>
      {hint ? <p className="text-xs text-fg-muted">{hint}</p> : null}
    </div>
  );
}

function LengthInput({
  label,
  value,
  placeholder,
  onChange,
}: {
  label: string;
  value: number | undefined;
  placeholder?: number;
  onChange: (n: number | undefined) => void;
}) {
  return (
    <Input
      aria-label={label}
      type="number"
      inputMode="numeric"
      min={1}
      max={50}
      className="h-8 w-16"
      placeholder={placeholder ? String(placeholder) : undefined}
      value={value ?? ""}
      onChange={(e) => {
        const raw = e.currentTarget.value;
        if (raw === "") return onChange(undefined);
        const n = Math.round(Number(raw));
        if (Number.isFinite(n)) onChange(Math.min(50, Math.max(1, n)));
      }}
    />
  );
}

/**
 * The gap between two rows: "+" inserts a new row at exactly this position.
 * It has its own height in the flow, so it never covers a row's posters or
 * text; on wide screens the label shows on hover, on touch screens always.
 */
function InsertGap({
  at,
  onAdd,
  active,
  onDrop,
  dropIndex,
  dropTarget,
}: {
  at: number;
  onAdd: (at: number) => void;
  active?: boolean;
  onDrop?: () => void;
  /** The row a drop here lands before (-1: the end), for touch drags. */
  dropIndex?: number;
  dropTarget?: boolean;
}) {
  const [over, setOver] = useState(false);
  const line = cn(
    "h-px flex-1 transition-colors",
    active || over || dropTarget
      ? "h-0.5 bg-primary"
      : "bg-border-subtle group-hover/gap:bg-primary/50 group-focus-within/gap:bg-primary/50",
  );
  return (
    <div
      className="group/gap flex h-10 items-center gap-2 px-2"
      data-drop-index={dropIndex}
      onDragOver={(e) => {
        if (!onDrop) return;
        e.preventDefault();
        setOver(true);
      }}
      onDragLeave={() => setOver(false)}
      onDrop={(e) => {
        e.preventDefault();
        setOver(false);
        onDrop?.();
      }}
    >
      <div className={line} />
      <button
        type="button"
        aria-label={t("Add a row at position {at}", { at })}
        onClick={() => onAdd(at)}
        className={cn(
          "inline-flex h-7 shrink-0 items-center gap-1 rounded-full border px-2.5 text-xs font-medium transition-colors",
          active
            ? "border-primary bg-primary text-primary-fg"
            : "border-dashed border-border bg-bg text-fg-muted hover:border-solid hover:border-primary hover:text-primary focus-visible:border-primary focus-visible:text-primary",
        )}
      >
        <Plus size={12} />
        {active ? (
          t("New row at #{at}", { at })
        ) : (
          <span className="sm:hidden sm:group-hover/gap:inline sm:group-focus-within/gap:inline">
            {t("Add a row here")}
          </span>
        )}
      </button>
      <div className={line} />
    </div>
  );
}

// ---------------------------------------------------------------- one row in the page

interface DisplayRow {
  row: PreviewRow;
  /** 1-based position in the editor list. */
  position?: number;
  index: number;
}

function PageRowView({
  item,
  title,
  emptySurface,
  onSkippedSetting,
  previewNames,
  pageRow,

  showRating,
  compact,
  emptyHint,
  collection,
  selected,
  fresh,
  justViewer,
  sourceTitle,
  pluginName,
  libraryName,
  viewers,
  onEdit,
  onPreviewAs,
  onPreviewAt,
  onPin,
  onHide,
  hideFor,
  onReset,
  onDragStart,
  onDragEnd,
  onDropBefore,
  onTouchDrag,
  dropTarget,
  continued,
}: {
  item: DisplayRow;
  title: string;
  emptySurface: boolean;
  previewNames: ReadonlyMap<string, string>;
  onSkippedSetting: (reason: NonNullable<PreviewRow["skippedTitles"]>[number]["reason"]) => void;
  pageRow: PageRow | undefined;

  showRating: boolean;
  compact: boolean;
  emptyHint?: string;
  collection: boolean;
  selected: boolean;
  fresh: boolean;
  justViewer: string | null;
  sourceTitle: string;
  pluginName?: string;
  libraryName?: string;
  viewers: Viewer[];
  onEdit: () => void;
  onPreviewAs: (viewer: number) => void;
  onPreviewAt: (at: string) => void;
  onPin: () => void;
  onHide: () => void;
  /** Editing for one viewer: the row is hidden just for them, not removed. */
  hideFor?: string;
  onReset: () => void;
  onDragStart: () => void;
  onDragEnd: () => void;
  onDropBefore: () => void;
  /** Touch screens have no HTML drag: the handle drags with the finger. */
  onTouchDrag: (e: ReactPointerEvent) => void;
  /** A finger dragging a row is over this one. */
  dropTarget: boolean;
  /** The next library of a one-row-per-library row: its pin is the block's. */
  continued?: boolean;
}) {
  const r = item.row;
  const [over, setOver] = useState(false);
  const mode = pageRow?.placement.mode ?? r.mode ?? "auto";
  const audience = pageRow?.placement.audience;
  const names = (ids: number[] | undefined) =>
    (ids ?? [])
      .map((id) => viewers.find((v) => v.id === id))
      .filter(Boolean)
      .map((v) => viewerName(v!))
      .join(", ");
  const audienceText =
    audience?.mode === "only"
      ? t("Only {viewers}", { viewers: names(audience.viewers) })
      : audience?.mode === "except"
        ? t("Everyone except {viewers}", { viewers: names(audience.viewers) })
        : "";
  const when = pageRow ? scheduleSummary(pageRow.placement.when, pageRow.placement.devices) : "";
  const isBanner = r.kind === FEATURED_BANNER;
  const draggable = Boolean(pageRow && !isBanner);
  const fixedPosition =
    mode === "pinned" ? (pageRow?.placement.position ?? item.position) : undefined;
  const editButton = (
    <Button
      variant="ghost"
      size="sm"
      className="h-7 gap-1 px-2 text-xs"
      onClick={onEdit}
      aria-label={t("Edit {row}", { row: title })}
    >
      <SlidersHorizontal size={13} /> {t("Edit")}
    </Button>
  );
  const hintViewer = viewers.find((v) => v.id === r.previewAs);
  const hiddenAt = r.previewAt;
  return (
    <section
      aria-label={fixedPosition ? t("#{n}: {title}", { n: fixedPosition, title }) : title}
      draggable={draggable}
      data-drop-index={isBanner ? undefined : item.index}
      onDragStart={(e) => {
        e.dataTransfer.effectAllowed = "move";
        e.dataTransfer.setData("text/plain", r.hubId);
        onDragStart();
      }}
      onDragEnd={onDragEnd}
      onDragOver={(e) => {
        if (isBanner) return;
        e.preventDefault();
        setOver(true);
      }}
      onDragLeave={() => setOver(false)}
      onDrop={(e) => {
        if (isBanner) return;
        e.preventDefault();
        setOver(false);
        onDropBefore();
      }}
      className={cn(
        "group/row rounded-xl px-2 py-3 transition-colors hover:bg-surface/60",
        selected && "bg-surface/70 ring-2 ring-primary/70",
        fresh && "border border-dashed border-primary/70 bg-primary-subtle/20",
        (r.ghost || r.pageFull) && !emptyHint && "opacity-55",
        (over || dropTarget) && "border-t-2 border-primary",
      )}
    >
      {/* The whole header opens the row's drawer; its own buttons keep their job. */}
      <div
        className="mb-1.5 flex cursor-pointer flex-wrap items-center gap-x-2 gap-y-1"
        onClick={(e) => {
          if (!(e.target as HTMLElement).closest("button, a, input")) onEdit();
        }}
      >
        {draggable ? (
          <span
            className="-m-1.5 cursor-grab touch-none p-1.5 text-fg-subtle"
            onPointerDown={onTouchDrag}
            title={t("Drag to move")}
            aria-hidden
          >
            <GripVertical size={14} />
          </span>
        ) : (
          <span className="w-3.5" />
        )}
        {fixedPosition ? (
          <span
            className={cn(
              "grid size-6 place-items-center rounded-md text-xs font-semibold tabular-nums",
              mode === "pinned" ? "bg-success-subtle text-success" : "bg-bg-subtle text-fg-muted",
            )}
          >
            {fixedPosition}
          </span>
        ) : null}
        <button
          type="button"
          onClick={onEdit}
          title={t("Edit this row")}
          className="text-left text-base font-semibold text-fg hover:underline"
        >
          {title}
        </button>
        {isBanner ? <Badge variant="outline">{t("Top banner")}</Badge> : null}
        {fresh ? <Badge variant="info">{t("New · in the draft")}</Badge> : null}
        {emptySurface ? <Badge variant="outline">{t("Hidden when empty")}</Badge> : null}
        {r.ghost && !emptyHint && !emptySurface ? (
          <Badge variant="outline" className="gap-1 font-normal">
            {r.emptyReason === "not-now" ? <CalendarClock size={11} /> : null}
            {r.emptyReason === "not-now" ? t("Not right now") : t("Not in this preview")}
          </Badge>
        ) : null}
        {continued || isBanner ? null : (
          <PlacementChip mode={mode} position={pageRow?.placement.position} />
        )}
        <KindChip collection={collection} />
        {r.present.surface ? <VelaOnlyChip /> : null}
        {audienceText ? (
          <Badge variant="outline" className="gap-1 font-normal">
            <Users size={11} /> {audienceText}
          </Badge>
        ) : null}
        {when ? (
          <Badge variant="outline" className="gap-1 font-normal">
            <CalendarClock size={11} /> {when}
          </Badge>
        ) : null}
        {justViewer ? (
          <Badge variant="info" className="gap-1">
            <User size={11} /> {t("Just {viewer}", { viewer: justViewer })}
            <button
              type="button"
              className="ml-1 underline"
              onClick={onReset}
              aria-label={t("Reset {row} to Everyone", { row: title })}
            >
              {t("Reset to Everyone")}
            </button>
          </Badge>
        ) : null}
        <div className="ml-auto flex gap-0.5">
          {!pageRow || isBanner || mode === "hide" ? null : (
            <Button
              variant="ghost"
              size="sm"
              className="h-7 gap-1 px-2 text-xs"
              onClick={onPin}
              aria-label={
                mode === "pinned"
                  ? t("Unpin {row}", { row: title })
                  : t("Pin {row} here", { row: title })
              }
            >
              <Pin size={13} /> {mode === "pinned" ? t("Unpin") : t("Pin here")}
            </Button>
          )}
          <Button
            variant="ghost"
            size="sm"
            className="h-7 gap-1 px-2 text-xs"
            onClick={onHide}
            aria-label={
              hideFor != null && mode === "hide"
                ? t("Show {row} again", { row: title })
                : hideFor != null
                  ? t("Hide {row} for {viewer}", { row: title, viewer: hideFor })
                  : t("Remove {row}", { row: title })
            }
            title={
              hideFor != null
                ? r.kind === "genre-showcase"
                  ? t("Hides this row whichever genre it shows.")
                  : undefined
                : t("Takes it off the page. Add it again with +.")
            }
          >
            {hideFor != null ? (
              <>
                {mode === "hide" ? (
                  <>
                    <Eye size={13} /> {t("Show again")}
                  </>
                ) : (
                  <>
                    <EyeOff size={13} /> {t("Hide for {viewer}", { viewer: hideFor })}
                  </>
                )}
              </>
            ) : (
              <>
                <Trash2 size={13} /> {t("Remove")}
              </>
            )}
          </Button>
          {editButton}
        </div>
      </div>
      {hideFor != null && mode !== "hide" && r.kind === "genre-showcase" ? (
        <p className="mb-1 text-xs text-fg-muted">
          {t("Hides this row whichever genre it shows.")}
        </p>
      ) : null}
      {r.keptRepeats ? (
        <p className="text-xs text-fg-muted">
          {tn(
            r.keptRepeats,
            "Kept {count} title also shown above so this row stays full",
            "Kept {count} titles also shown above so this row stays full",
          )}
        </p>
      ) : null}
      {r.skippedTitles?.length ? (
        <details className="my-2 text-xs text-fg-muted">
          <summary className="cursor-pointer">
            {tn(r.skippedTitles.length, "{count} title skipped", "{count} titles skipped")}
          </summary>
          <ul className="mt-2 list-disc space-y-1 ps-5">
            {r.skippedTitles.map((item) => (
              <li key={`${item.ratingKey}:${item.reason}`}>
                <span className="font-medium text-fg">{item.title}</span> ·{" "}
                {
                  {
                    earlier_row:
                      item.earlierRowHubId && previewNames.has(item.earlierRowHubId)
                        ? t("Already shows in {row}", {
                            row: previewNames.get(item.earlierRowHubId)!,
                          })
                        : t("Already shows in an earlier row"),
                    home_overlap: t("Already shows on Home"),
                    watched: t("Already watched"),
                    restriction: t("Hidden by this viewer’s limits"),
                  }[item.reason]
                }{" "}
                <button
                  type="button"
                  className="text-primary underline"
                  onClick={() => onSkippedSetting(item.reason)}
                >
                  {
                    {
                      earlier_row: t("Keep this row whole"),
                      home_overlap: t("Skip titles Home already shows"),
                      watched: t("Hide watched"),
                      restriction: t("Content rating limit"),
                    }[item.reason]
                  }
                </button>
              </li>
            ))}
          </ul>
        </details>
      ) : null}
      {emptyHint ? <p className="text-xs text-fg-muted">{emptyHint}</p> : null}
      {r.pageFull ? (
        <p className="mb-2 text-xs text-fg-muted">{t("May not show: the page is full")}</p>
      ) : null}
      {emptyHint ? null : r.ghost ? (
        <div className="flex flex-wrap items-center gap-x-2 text-xs text-fg-muted">
          <span className="break-words">{previewHiddenReason(r)}</span>
          {hintViewer ? (
            <Button
              variant="ghost"
              size="sm"
              className="h-7 px-2 text-xs"
              onClick={() => onPreviewAs(hintViewer.id)}
            >
              {t("Preview as {viewer} ›", { viewer: viewerName(hintViewer) })}
            </Button>
          ) : null}
          {hiddenAt ? (
            <Button
              variant="ghost"
              size="sm"
              className="h-7 px-2 text-xs"
              onClick={() => onPreviewAt(hiddenAt)}
            >
              {t("Preview at {when} ›", { when: formatPreviewAt(new Date(hiddenAt)) })}
            </Button>
          ) : null}
        </div>
      ) : compact ? null : (
        <>
          <p className="mb-2 max-w-3xl text-xs text-fg-muted">
            <span className="font-medium text-fg">{t("Why here:")} </span>
            {r.why === "Picked for this page" ? t("Picked for this page") : r.why || r.reason}
            {sourceTitle ? <span className="ml-1 text-fg-subtle">· {sourceTitle}</span> : null}
            {libraryName ? <span className="ml-1 text-fg-subtle">· {libraryName}</span> : null}
            {r.note ? <span className="ml-1 text-fg-subtle">· {r.note}</span> : null}
          </p>
          {(r.flags ?? []).map((f) => (
            <p
              key={f}
              className="mb-2 mr-2 inline-flex items-center gap-1.5 rounded-md bg-warning-subtle px-2 py-1 text-xs text-warning"
            >
              <AlertTriangle size={12} /> {f}
            </p>
          ))}
          <RowBody
            row={r}
            showRating={showRating}
            style={pageRow?.look.style}
            card={pageRow?.look.card}
            numbered={pageRow?.look.numbered ?? undefined}
            pluginName={pluginName}
          />
        </>
      )}
    </section>
  );
}

/** Fan-out rows stay one block: a bracket names the row the owner made. */
function Block({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div
      className="relative mt-2.5 rounded-2xl border border-border-subtle pl-1"
      role="group"
      aria-label={label}
    >
      <span className="absolute -top-2.5 left-4 bg-bg px-1.5 text-[11px] font-medium text-fg-subtle">
        {label}
      </span>
      {children}
    </div>
  );
}

// ---------------------------------------------------------------- the designer

interface Pending {
  row: PageRow;
  beforeId: string | null;
  at: number;
  duplicate?: PageRow;
}

export default function Recommendations() {
  const [params, setParams] = useSearchParams();
  const page =
    params.get("page") ?? (params.has("add") ? null : (recommendationContext()?.page ?? PAGE_HOME));
  return (
    <PageEditor key={page ?? "choose-page"} pageKey={page} params={params} setParams={setParams} />
  );
}

function PageEditor({
  pageKey,
  params,
  setParams,
}: {
  pageKey: string | null;
  params: URLSearchParams;
  setParams: ReturnType<typeof useSearchParams>[1];
}) {
  const navigate = useNavigate();
  const { locale } = useLocale();
  const addParam = params.get("add");
  const editingFor = params.get("editing") ? Number(params.get("editing")) : null;
  const asParam = params.get("as");
  const positionParam = Number(params.get("position"));
  useEffect(() => {
    if (pageKey) rememberRecommendationContext(pageKey, editingFor);
  }, [pageKey, editingFor]);
  const setQuery = useCallback(
    (patch: Record<string, string | null>) => {
      setParams(
        (prev) => {
          const next = new URLSearchParams(prev);
          for (const [k, v] of Object.entries(patch)) {
            if (v === null) next.delete(k);
            else next.set(k, v);
          }
          return next;
        },
        { replace: true },
      );
    },
    [setParams],
  );

  const { viewers, error: viewersError } = useViewers();
  const keptPreview = useMemo(() => {
    try {
      return pageKey ? localStorage.getItem(previewStorageKey(pageKey)) : null;
    } catch {
      return null;
    }
  }, [pageKey, asParam, editingFor]);
  const requestedPreview = asParam ?? keptPreview;
  const explicitPreview =
    requestedPreview === "typical" || viewers?.some((v) => v.id === Number(requestedPreview));
  const needDefault = editingFor == null && !explicitPreview;
  const firstWithHistory = useAsync(
    async (signal) => {
      if (!viewers) return;
      for (const viewer of viewers) {
        if (
          viewer.plays30d > 0 ||
          viewer.hoursWatched30d > 0 ||
          (viewer.lastActive &&
            (await api.viewer(viewer.id, signal).catch(() => null))?.recent?.length)
        )
          return { viewers, viewer: viewer.id };
        if (signal.aborted) return;
      }
      return { viewers, viewer: null };
    },
    [viewers],
  );
  const previewAs =
    editingFor ??
    (explicitPreview
      ? requestedPreview === "typical"
        ? null
        : Number(requestedPreview)
      : (firstWithHistory.data?.viewer ?? null));
  const previewReady = !needDefault || firstWithHistory.data?.viewers === viewers;
  useEffect(() => {
    if (editingFor != null || !pageKey || !asParam || !explicitPreview) return;
    try {
      localStorage.setItem(previewStorageKey(pageKey), asParam);
    } catch {
      /* storage unavailable */
    }
  }, [editingFor, pageKey, asParam, explicitPreview]);
  const pages = useAsync(async () => {
    const r = await api.pages();
    return (Array.isArray(r) ? r : ((r as { pages?: PageSummary[] }).pages ?? [])) as PageSummary[];
  }, []);
  const addCollections = useAsync(async () => {
    if (pageKey || (!addParam?.startsWith("collection:") && !addParam?.startsWith("collections:")))
      return null;
    const ids = addParam.startsWith("collections:")
      ? collectionIdsFromAddParam(addParam)
      : [addParam.slice("collection:".length)];
    const all = await api.collections();
    return all.filter((c) => c.id && ids.includes(c.id));
  }, [pageKey, addParam]);
  const doc = useAsync<PageDoc | null>(
    (signal) => (pageKey ? api.page(pageKey, signal) : Promise.resolve(null)),
    [pageKey],
  );
  const sources = useAsync(
    (signal) => (pageKey ? api.pageSources(pageKey, signal) : Promise.resolve(null)),
    [pageKey],
  );

  // ---- the draft ------------------------------------------------------------
  const [draft, setDraft] = useState<RowPage | null>(null);
  const [adopted, setAdopted] = useState<PageDoc | null | undefined>(undefined);
  const [originalBase, setOriginalBase] = useState<RowPage | null>(null);
  const [recovery, setRecovery] = useState<{ page: RowPage; base?: RowPage } | null>(null);
  const [changeDetails, setChangeDetails] = useState(false);
  const [limits, setLimits] = useState<Record<number, string>>({});
  const [ratingDraft, setRatingDraft] = useState<{ viewer: number; value: string } | null>(null);
  const [savingRating, setSavingRating] = useState(false);
  const [previewRefresh, setPreviewRefresh] = useState(0);
  if (doc.data !== adopted) {
    setAdopted(doc.data);
    if (doc.data) {
      const kept = loadDraft(doc.data.page.key, doc.data.page.revision);
      const incoming = doc.data.page;
      const stale = !kept && peekDraft(incoming.key);
      const base = stale ? readDraftBase(stale) : undefined;
      const canRecover =
        stale &&
        stale.revision !== incoming.revision &&
        recovery?.page !== stale &&
        (!base || !equalValue(normalizePins(base), normalizePins(stale)));
      if (canRecover && recovery?.page.revision !== stale.revision)
        setRecovery({ page: stale, base });
      const rebased =
        canRecover && base && recovery?.page.revision !== stale.revision
          ? rebasePage(base, stale, incoming)
          : null;
      setOriginalBase(null);
      setDraft(normalizePins(kept ?? rebased ?? incoming));
    } else setDraft(null);
  }
  const normalizedSaved = useMemo(
    () => (doc.data ? normalizePins(doc.data.page) : null),
    [doc.data],
  );
  const saved = originalBase?.key === pageKey ? originalBase : normalizedSaved;
  const dirty = Boolean(
    draft &&
    saved &&
    (rowEdits(saved, draft).length ||
      variantEdits(saved, draft).length ||
      pageSettingKeys.some((key) => !equalValue(saved[key], draft[key]))),
  );
  useEffect(() => {
    if (!draft || !saved) return;
    storeDraft(dirty ? draft : null, saved.key, saved.revision);
    if (dirty) {
      try {
        localStorage.setItem(draftBaseKey(saved), JSON.stringify(saved));
      } catch {
        /* Storage can be unavailable. */
      }
    }
  }, [draft, saved, dirty]);
  // No "Leave site?" prompt: the draft is kept in local storage, which is
  // what "kept if you leave" promises.

  const [dismissedLimits, setDismissedLimits] = useState<number[]>([]);
  const [compact, setCompact] = useState(() => {
    try {
      return localStorage.getItem("ether.recommendations.compact") === "true";
    } catch {
      return false;
    }
  });
  const [posterPreviewOpen, setPosterPreviewOpen] = useState(true);
  const [saveSummary, setSaveSummary] = useState<{
    message: string;
    shared: { viewer: number; row: string }[];
  } | null>(null);
  useEffect(() => {
    try {
      localStorage.setItem("ether.recommendations.compact", String(compact));
    } catch {
      // Compact mode still works without browser storage.
    }
  }, [compact]);
  useEffect(() => {
    if (!saveSummary || saveSummary.shared.length) return;
    const timer = window.setTimeout(() => setSaveSummary(null), 5000);
    return () => window.clearTimeout(timer);
  }, [saveSummary]);
  const [pending, setPending] = useState<Pending | null>(null);
  const [drawer, setDrawer] = useState<DrawerState | null>(null);
  const [device, setDevice] = useState<Device>("tv");
  const [at, setAt] = useState<Date | null>(null);
  const [childSetup, setChildSetup] = useState(false);
  const [settingsOpen, setSettingsOpen] = useState(false);
  const [settingsTab, setSettingsTab] = useState<"settings" | "tuning">("settings");
  const [saving, setSaving] = useState(false);
  const [conflict, setConflict] = useState(false);

  // Links from Collections and library tabs: ?row= opens a row, ?add= a new one.
  const handledLink = useRef<string | null>(null);
  useEffect(() => {
    if (!draft || !sources.data) return;
    const rowParam = params.get("row");
    const sig = `${draft.key}|${editingFor}|${rowParam}|${addParam}`;
    if (handledLink.current === sig) return;
    handledLink.current = sig;
    const listed = sources.data.sources;
    const linkedRow = (kind: string, ref: string) => {
      const builtIn =
        kind === "collection" && ref
          ? listed.find(
              (source) =>
                source.collectionId === ref ||
                Object.hasOwn(source.collectionNames ?? {}, ref) ||
                Object.values(source.collectionIds ?? {}).includes(ref),
            )
          : undefined;
      const source = builtIn ?? listed.find((source) => source.kind === kind);
      if (!source) return undefined;
      const refParam = source.params?.find((param) => param.type === "ref");
      const shelf = Object.entries(builtIn?.collectionIds ?? {}).find(([, id]) => id === ref)?.[0];
      const sourceParams = shelf
        ? { shelf }
        : !builtIn && ref && refParam
          ? { [refParam.key]: ref }
          : {};
      const row = rowForSource(source, sourceParams, { page: draft, editingFor });
      if (builtIn) row.source = { ...row.source, params: sourceParams, collectionId: ref };
      return row;
    };
    if (rowParam && draft.rows.some((r) => r.id === rowParam)) {
      setDrawer({ kind: "edit", rowId: rowParam });
    } else if (addParam?.startsWith("collections:")) {
      const alreadyOnPage = new Set(
        draft.rows
          .filter((row) => editorAudienceAllows(row, editingFor))
          .map((row) =>
            row.source.kind === "collection"
              ? row.source.params?.collection
              : row.source.collectionId,
          ),
      );
      let next = draft;
      let at = collectionPosition(draft, editingFor, positionParam);
      for (const id of collectionIdsFromAddParam(addParam)) {
        if (alreadyOnPage.has(id)) continue;
        const row = linkedRow("collection", id);
        if (!row) continue;
        row.id = newRowId(next.rows.map((entry) => entry.id));
        row.placement = withMode(row.placement, "pinned", at);
        next = insertPending(next, { row, beforeId: null, at });
        at++;
      }
      if (next !== draft) setDraft(next);
      setQuery({ page: draft.key, add: null, position: null });
    } else if (addParam) {
      const separator = listed.some((source) => source.kind === addParam)
        ? -1
        : addParam.indexOf(":");
      const kind = separator < 0 ? addParam : addParam.slice(0, separator);
      const ref = separator < 0 ? "" : addParam.slice(separator + 1);
      const at =
        kind === "collection"
          ? collectionPosition(draft, editingFor, positionParam)
          : draft.rows.filter((row) => row.source.kind !== FEATURED_BANNER).length + 1;
      const row = linkedRow(kind, ref);
      const rowSource = row ? listed.find((s) => s.kind === row.source.kind) : undefined;
      const rowComplete = Boolean(
        row &&
        !audienceNeedsViewer(row.placement) &&
        hasCollectionCardSelection(row) &&
        (row.source.collectionId ||
          !(rowSource?.params ?? []).some((p) => p.required && !row.source.params?.[p.key])),
      );
      if (row && rowComplete) {
        const existing =
          kind === "collection" && ref
            ? draft.rows.find(
                (r) =>
                  editorAudienceAllows(effectiveRow(draft, r, editingFor), editingFor) &&
                  effectiveRow(draft, r, editingFor).placement.mode !== "hide" &&
                  ((r.source.kind === "collection" && r.source.params?.collection === ref) ||
                    r.source.collectionId === ref),
              )
            : undefined;
        const existingRow = existing && effectiveRow(draft, existing, editingFor);
        if (existingRow?.placement.mode === "pinned" && !positionParam) {
          setPending(null);
          setDrawer({ kind: "edit", rowId: existingRow.id });
        } else {
          const selectedRow = existingRow ?? row;
          const addedRow = {
            ...selectedRow,
            placement: withMode(
              selectedRow.placement,
              row.source.kind === FEATURED_BANNER ? "auto" : "pinned",
              at,
            ),
          };
          setPending(null);
          setDraft(insertPending(draft, { row: addedRow, beforeId: null, at }));
          setDrawer({ kind: "edit", rowId: addedRow.id });
        }
        setQuery({ page: draft.key, add: null, position: null });
      } else {
        if (row)
          setPending({
            row: {
              ...row,
              placement: withMode(
                row.placement,
                row.source.kind === FEATURED_BANNER ? "auto" : "pinned",
                at,
              ),
            },
            beforeId: null,
            at,
          });
        setDrawer({ kind: "add", at, picking: !row });
      }
    }
  }, [draft, sources.data, params, addParam, editingFor, positionParam, setQuery]);

  // Rows still missing a required choice stay in the drawer until complete.
  const pendingSource = pending
    ? sources.data?.sources.find((s) => s.kind === pending.row.source.kind)
    : undefined;
  const pendingComplete = Boolean(
    pending &&
    !audienceNeedsViewer(pending.row.placement) &&
    hasCollectionCardSelection(pending.row) &&
    (pending.row.source.collectionId ||
      !(pendingSource?.params ?? []).some(
        (p) => p.required && !pending.row.source.params?.[p.key],
      )),
  );
  const pendingShown = pending && pendingComplete ? pending : null;
  const incompleteAudience =
    draft &&
    (draft.rows.some((row) => audienceNeedsViewer(row.placement)) ||
      draft.variants?.some((variant) =>
        variant.rows.some((row) => audienceNeedsViewer(row.placement)),
      ));
  const previewPage = useMemo(() => {
    if (!draft) return null;
    const page = pendingShown ? insertPending(draft, pendingShown) : draft;
    if (!incompleteAudience) return normalizePins(page);
    // Keep showing the last saved audience while an editor is choosing viewers.
    const audience = (placement: RowPlacement, fallback?: RowPlacement) =>
      audienceNeedsViewer(placement)
        ? { ...placement, audience: fallback?.audience ?? { mode: "everyone" as const } }
        : placement;
    return normalizePins({
      ...page,
      rows: page.rows.map((row) => ({
        ...row,
        placement: audience(
          row.placement,
          saved?.rows.find((base) => base.id === row.id)?.placement,
        ),
      })),
      variants: page.variants?.map((variant) => ({
        ...variant,
        rows: variant.rows.map((override) => {
          const base = saved?.rows.find((row) => row.id === override.row);
          return override.placement
            ? {
                ...override,
                placement: audience(
                  override.placement,
                  base && effectiveRow(saved!, base, variant.viewer).placement,
                ),
              }
            : override;
        }),
      })),
    });
  }, [draft, pendingShown, incompleteAudience, saved, editingFor]);

  // ---- the live preview -------------------------------------------------------
  const [previewResult, setPreviewResult] = useState<{ context: string; data: PagePreview } | null>(
    null,
  );
  const [previewFailure, setPreviewFailure] = useState<{ sig: string; error: unknown } | null>(
    null,
  );
  const [previewing, setPreviewing] = useState(false);
  const atIso = (at ?? null)?.toISOString() ?? null;
  const previewSig =
    previewReady && previewPage
      ? JSON.stringify({
          p: dirty || pendingShown ? previewPage : null,
          k: previewPage.key,
          r: previewPage.revision,
          v: previewAs,
          editingFor,
          refresh: previewRefresh,
          device,
          atIso,
        })
      : null;
  const contextKey = JSON.stringify([pageKey, editingFor, previewAs, device, atIso]);
  const preview = previewReady && previewResult?.context === contextKey ? previewResult.data : null;
  const previewError = previewFailure?.sig === previewSig ? previewFailure?.error : null;
  const previewContext = useMemo(
    () => ({
      viewer: previewAs ?? undefined,
      device,
      at: atIso ?? new Date().toISOString(),
      // Use the same instant for the page and the Content tab, including when set to Now.
    }),
    [previewAs, device, atIso, previewSig],
  );
  useEffect(() => {
    if (!previewSig || !previewPage) return;
    const ctl = new AbortController();
    setPreviewing(true);
    const timer = window.setTimeout(() => {
      api
        .previewPage(
          previewPage.key,
          {
            page: dirty || pendingShown ? previewPage : undefined,
            ...previewContext,
          },
          ctl.signal,
        )
        .then((p) => {
          if (ctl.signal.aborted) return;
          setPreviewResult({ context: contextKey, data: p });
          setPreviewFailure(null);
        })
        .catch((e) => {
          if (!ctl.signal.aborted && !isAbort(e)) setPreviewFailure({ sig: previewSig, error: e });
        })
        .finally(() => {
          if (!ctl.signal.aborted) setPreviewing(false);
        });
    }, 250);
    return () => {
      window.clearTimeout(timer);
      ctl.abort();
    };
    // previewSig captures every input.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [previewSig, contextKey]);

  // ---- derived ----------------------------------------------------------------------
  const viewerById = useMemo(() => new Map((viewers ?? []).map((v) => [v.id, v])), [viewers]);
  const editingViewer = editingFor != null ? (viewerById.get(editingFor) ?? null) : null;
  const previewViewer = previewAs != null ? (viewerById.get(previewAs) ?? null) : null;
  const summary = pages.data?.find((p) => p.key === pageKey);
  const pageLibrary = doc.data?.library ?? null;
  const libraries = useMemo(
    () => doc.data?.libraries ?? sources.data?.libraries ?? (pageLibrary ? [pageLibrary] : []),
    [doc.data, sources.data, pageLibrary],
  );

  const isLibraryPage = Boolean(pageLibrary) || (pageKey ?? "").startsWith("library:");
  const collectionSpecs = useAsync(
    () => (pageKey ? api.collections() : Promise.resolve([])),
    [pageKey],
  );
  const collectionById = useMemo(
    () => new Map(collectionSpecs.data?.map((spec) => [spec.id, spec])),
    [collectionSpecs.data],
  );
  const pageSources = useMemo(
    () =>
      sources.data?.sources.map((source) => ({
        ...source,
        title: t(source.title),
        description: t(source.description),
        params: source.params?.map((param) => ({
          ...param,
          label: t(param.label),
          choices: param.choices?.map((choice) => ({ ...choice, label: t(choice.label) })),
        })),
      })),
    [sources.data, locale],
  );
  const sourceByKind = useMemo(
    () => new Map((pageSources ?? []).map((source) => [source.kind, source])),
    [pageSources],
  );
  const savedIds = useMemo(() => new Set(saved?.rows.map((r) => r.id) ?? []), [saved]);
  const libraryName = (id?: number) => libraries.find((l) => l.id === id)?.name;

  const nameOf = (row?: PageRow) => {
    if (!row) return t("Row");
    const source = sourceByKind.get(row.source.kind);
    const collection = row.source.collectionId ?? row.source.params?.collection;
    return (
      row.name ||
      (collection &&
        (collectionById.get(collection)?.name ??
          source?.collectionNames?.[collection] ??
          source?.refs?.find((ref) => ref.value === collection)?.label)) ||
      source?.title ||
      row.source.kind
    );
  };
  const display: DisplayRow[] = useMemo(() => {
    const rank = new Map(
      (previewPage?.rows ?? [])
        .filter((row) => row.source.kind !== FEATURED_BANNER)
        .map((row, i) => [row.id, i]),
    );
    const stored = (previewPage?.rows ?? []).filter((row) => row.source.kind !== FEATURED_BANNER);
    const byKind = new Map<string, (typeof stored)[number][]>();
    for (const row of stored)
      byKind.set(row.source.kind, [...(byKind.get(row.source.kind) ?? []), row]);
    const visibleKeys = new Set(
      (preview?.rows ?? [])
        .filter((row) => row.rowId && !row.ghost && !row.pageFull && !row.emptyReason)
        .map((row) => `${row.rowId}:${row.library ?? ""}`),
    );
    const rows = (preview?.rows ?? []).flatMap((row) => {
      if (row.ghost && visibleKeys.has(`${row.rowId}:${row.library ?? ""}`)) return [];
      if (row.rowId && rank.has(row.rowId)) return [row];
      const matches = byKind.get(row.kind);
      if (!row.rowId && matches?.length === 1) return [{ ...row, rowId: matches[0]!.id }];
      return [];
    });
    // The editor owns the list. A viewer's preview can omit even a fixed row.
    for (const row of stored) {
      if (rows.some((r) => r.rowId === row.id)) continue;
      rows.push({
        hubId: row.id,
        rowId: row.id,
        mode: row.placement.mode,
        ghost: true,
        look: row.look,
        personal: false,
        present: {},
        kind: row.source.kind,
        title: nameOf(row),
        items: [],
      });
    }
    rows.sort((a, b) => rank.get(a.rowId!)! - rank.get(b.rowId!)!);
    return rows.map((row, index) => {
      const storedRow = stored.find((entry) => entry.id === row.rowId);
      const placement =
        storedRow && previewPage
          ? effectiveRow(previewPage, storedRow, editingFor).placement
          : undefined;
      return { row, index, position: placement?.position ?? rank.get(row.rowId!)! + 1 };
    });
  }, [preview, previewPage, sourceByKind, collectionById, editingFor]);

  // ---- edits --------------------------------------------------------------------------
  /**
   * Every edit goes through here, and pins stay unique: the row that just
   * got a position (`prefer`) keeps it, rows it lands on move down one.
   */
  const update = (fn: (p: RowPage) => RowPage, prefer?: string) =>
    setDraft((d) => (d ? normalizePins(fn(d), prefer) : d));
  /** Applies a Look/Placement change for whoever is being edited for. */
  const updateRow = (row: PageRow) => {
    if (!draft) return;
    if (pending && pending.row.id === row.id) {
      setPending({ ...pending, row });
      return;
    }
    if (editingFor != null) {
      update(
        (p) => setOverride(p, editingFor, row.id, { look: row.look, placement: row.placement }),
        row.id,
      );
    } else {
      update((p) => {
        if (row.placement.mode !== "pinned") return replaceRow(p, row);
        const others = p.rows.filter(
          (other) => other.id !== row.id && other.source.kind !== FEATURED_BANNER,
        );
        const beforeId = others[(row.placement.position ?? 1) - 1]?.id ?? null;
        return pinRowsInListOrder(insertRow(p, row, beforeId));
      });
    }
  };
  const rowOf = (id: string | undefined) =>
    id && draft ? draft.rows.find((r) => r.id === id) : undefined;
  const effective = (id: string | undefined) => {
    const r = rowOf(id);
    return r && draft ? effectiveRow(draft, r, editingFor) : undefined;
  };

  /** The page row displayed at or after a position, to insert or move before it. */
  const rowIdAtOrAfter = (index: number, skip?: string): string | null => {
    for (let i = index; i < display.length; i++) {
      const id = display[i]!.row.rowId;
      if (id && id !== skip && rowOf(id)) return id;
    }
    return null;
  };

  const openAdd = (at: number, beforeIndex?: number) => {
    setPending(null);
    setDrawer({ kind: "add", at, picking: true, beforeIndex });
  };
  const openRow = (d: DisplayRow) => {
    const id = d.row.rowId;
    if (!id || pending?.row.id === id || !rowOf(id)) return;
    setPending(null);
    setDrawer({ kind: "edit", rowId: id });
  };
  const pickSource = (source: PageSource, params: Record<string, string>) => {
    if (!draft || drawer?.kind !== "add") return;
    const index = drawer.beforeIndex ?? display.findIndex((d) => d.position === drawer.at);
    const beforeId = index < 0 ? null : rowIdAtOrAfter(index);
    const keep = pending?.row;
    const collectionCards = source.kind === "collection-cards";
    const row = rowForSource(source, params, {
      page: draft,
      editingFor,
      libraries: collectionCards ? undefined : keep?.scope.libraries,
      perLibrary: collectionCards ? undefined : keep?.scope.perLibrary,
    });
    const existing =
      !keep && source.kind !== FEATURED_BANNER
        ? draft.rows.find(
            (candidate) =>
              sourceIdentity(candidate, source) === sourceIdentity(row, source) &&
              editorAudienceAllows(effectiveRow(draft, candidate, editingFor), editingFor),
          )
        : undefined;
    setPending({
      duplicate: existing ? row : undefined,
      row: existing
        ? {
            ...effectiveRow(draft, existing, editingFor),
            placement: withMode(
              effectiveRow(draft, existing, editingFor).placement,
              "pinned",
              Math.min(
                drawer.at,
                draft.rows.filter((row) => row.source.kind !== FEATURED_BANNER).length,
              ),
            ),
          }
        : keep
          ? {
              ...row,
              id: keep.id,
              collectionPage: collectionCards ? keep.collectionPage : undefined,
              look: collectionCards && keep.source.kind !== source.kind ? {} : keep.look,
              placement:
                source.kind === FEATURED_BANNER ? withMode(keep.placement, "auto") : keep.placement,
            }
          : {
              ...row,
              placement: withMode(
                row.placement,
                source.kind === FEATURED_BANNER ? "auto" : "pinned",
                drawer.at,
              ),
            },
      beforeId,
      at: drawer.at,
    });
    setDrawer({ ...drawer, picking: false });
  };
  const changeSource = () => {
    if (!drawer) return;
    if (drawer.kind === "add") return setDrawer({ ...drawer, picking: true });
    // Editing: the same drawer becomes the picker; the row keeps its look and placement.
    const row = rowOf(drawer.rowId);
    if (!row || !draft) return;
    const at = (display.find((d) => d.row.rowId === row.id)?.position ?? draft.rows.length) || 1;
    const beforeId = draft.rows[draft.rows.findIndex((r) => r.id === row.id) + 1]?.id ?? null;
    setPending({ row, beforeId, at });
    setDrawer({ kind: "add", at, picking: true });
  };
  const closeDrawer = () => {
    setPending(null);
    setDrawer(null);
    if (params.get("row") || params.get("add")) setQuery({ row: null, add: null });
  };
  function insertPending(page: RowPage, entry: Pending) {
    if (editingFor != null) {
      const existing = page.rows.some((row) => row.id === entry.row.id);
      if (entry.row.placement.mode !== "pinned") {
        return existing
          ? setOverride(page, editingFor, entry.row.id, {
              placement: entry.row.placement,
              look: entry.row.look,
            })
          : insertRow(page, entry.row, entry.beforeId);
      }
      const base = { ...entry.row, placement: withMode(entry.row.placement, "auto") };
      let next = existing ? page : insertRow(page, base, null);
      let occupied = entry.row.placement.position ?? entry.at;
      const fixed = page.rows
        .map((row) => effectiveRow(page, row, editingFor))
        .filter(
          (row) =>
            row.id !== entry.row.id &&
            row.placement.mode === "pinned" &&
            editorAudienceAllows(row, editingFor),
        )
        .sort((a, b) => (a.placement.position ?? 0) - (b.placement.position ?? 0));
      for (const row of fixed) {
        const position = row.placement.position ?? 0;
        if (position === occupied) {
          next = setOverride(next, editingFor, row.id, {
            placement: withMode(row.placement, "pinned", ++occupied),
          });
        }
      }
      return setOverride(next, editingFor, base.id, {
        placement: entry.row.placement,
        look: entry.row.look,
      });
    }
    const beforeId =
      entry.row.placement.mode === "pinned"
        ? (page.rows.filter(
            (row) => row.source.kind !== FEATURED_BANNER && row.id !== entry.row.id,
          )[(entry.row.placement.position ?? entry.at) - 1]?.id ?? null)
        : entry.beforeId;
    return pinRowsInListOrder(insertRow(page, entry.row, beforeId));
  }
  const commitAdd = () => {
    if (!pending || !pendingComplete) return;
    update((p) => insertPending(p, pending), pending.row.id);
    closeDrawer();
  };
  const removeStoredRow = (rowId: string) => {
    const row = effective(rowId);
    if (!row) return;
    if (editingFor == null) update((p) => pinRowsInListOrder(removeRow(p, rowId)));
    else
      update((p) => {
        const base = p.rows.find((candidate) => candidate.id === rowId);
        if (!base) return p;
        const current = effectiveRow(p, base, editingFor);
        if (row.placement.mode !== "hide")
          return setOverride(p, editingFor, rowId, {
            placement: withMode(current.placement, "hide"),
          });
        if (base.placement.mode === "hide")
          return setOverride(p, editingFor, rowId, {
            placement: withMode(current.placement, "auto"),
          });
        return equalValue(current.look, base.look)
          ? clearOverride(p, editingFor, rowId)
          : setOverride(p, editingFor, rowId, { placement: undefined });
      });
  };
  const removeOpen = () => {
    if (drawer?.kind !== "edit") return;
    removeStoredRow(drawer.rowId);
    closeDrawer();
  };
  const firstFreePin = (id?: string) => {
    const positions = new Set(
      draft?.rows
        .filter((row) => row.id !== id && row.source.kind !== FEATURED_BANNER)
        .map((row) => effectiveRow(draft, row, editingFor).placement)
        .filter((placement) => placement.mode === "pinned")
        .map((placement) => placement.position),
    );
    let position = 1;
    while (positions.has(position)) position++;
    return position;
  };
  const pinRow = (d: DisplayRow) => {
    const row = effective(d.row.rowId);
    if (!row) return;
    const pinned = row.placement.mode === "pinned";
    updateRow({
      ...row,
      placement: withMode(row.placement, pinned ? "auto" : "pinned", firstFreePin(row.id)),
    });
  };

  const rowKey = (row: PageRow) => {
    const defaults = new Map(
      sourceByKind.get(row.source.kind)?.params?.map((p) => [p.key, p.default]),
    );
    const params = Object.entries(row.source.params ?? {})
      .filter(([key, value]) => key !== "count" && value && value !== defaults.get(key))
      .sort();
    return JSON.stringify([row.source.kind, params]);
  };
  const missingDefaults = (page: RowPage, template: RowPage): PageRow[] => {
    const have = new Set(page.rows.map(rowKey));
    const ids = new Set(page.rows.map((row) => row.id));
    const pins = new Set(
      page.rows.filter((r) => r.placement.mode === "pinned").map((r) => r.placement.position),
    );
    const missing: PageRow[] = [];
    for (const row of template.rows) {
      const key = rowKey(row);
      if (have.has(key)) continue;
      const id = ids.has(row.id) ? newRowId(ids) : row.id;
      const placement =
        row.placement.mode === "pinned" && pins.has(row.placement.position)
          ? withMode(row.placement, "auto")
          : row.placement;
      missing.push({ ...row, id, placement });
      have.add(key);
      ids.add(id);
    }
    return missing;
  };
  // Drag and drop: the dropped order stays put until the next preview arrives.
  const dragging = useRef<string | null>(null);
  const dropBefore = (targetIndex: number | null) => {
    const hub = dragging.current;
    dragging.current = null;
    if (!hub || !draft) return;
    const dragged = display.find((d) => d.row.hubId === hub)?.row;
    if (!dragged) return;
    const rowId = dragged.rowId;
    if (!rowId) return;
    const block = display.filter((d) => d.row.rowId === rowId).map((d) => d.row.hubId);
    const targetHub = targetIndex == null ? null : display[targetIndex]?.row.hubId;
    if (targetHub && block.includes(targetHub)) {
      // Inside a one-row-per-library block: the drop reorders its libraries.
      const pr = rowOf(rowId);
      const from = dragged?.library;
      const to = display[targetIndex!]?.row.library;
      if (!pr || !from || !to || from === to || editingFor != null) return;
      const supported = sourceByKind.get(pr.source.kind)?.libraries;
      const base = pr.scope.libraries?.length
        ? [...pr.scope.libraries]
        : (supported ?? display.filter((d) => d.row.rowId === rowId).map((d) => d.row.library!));
      const order = base.filter((id) => id !== from);
      const at = order.indexOf(to);
      order.splice(at < 0 ? order.length : at, 0, from);
      update((p) => replaceRow(p, { ...pr, scope: { ...pr.scope, libraries: order } }));
      return;
    }
    const row = effective(rowId);
    if (!row) return;
    const beforeId = targetIndex == null ? null : rowIdAtOrAfter(targetIndex, rowId);
    const pinned = row.placement.mode === "pinned";
    if (editingFor != null && !pinned) return;
    if (editingFor != null) {
      updateRow({
        ...row,
        placement: withMode(
          row.placement,
          "pinned",
          (targetIndex == null ? undefined : display[targetIndex]?.position) ?? draft.rows.length,
        ),
      });
      return;
    }
    update((p) => pinRowsInListOrder(moveRow(p, rowId, beforeId)));
  };

  // Touch screens have no HTML drag and drop: the row's handle follows the
  // finger, the row or gap under it lights up, and lifting drops there.
  const [touchOver, setTouchOver] = useState<number | null>(null);
  const touchDrag = (e: ReactPointerEvent, hub: string) => {
    if (e.pointerType === "mouse") return;
    e.preventDefault();
    dragging.current = hub;
    const scroller =
      (e.currentTarget as HTMLElement).closest<HTMLElement>("[data-workspace-scroll]") ??
      (document.scrollingElement as HTMLElement | null);
    let over: number | null = null;
    const move = (ev: PointerEvent) => {
      ev.preventDefault();
      const el = document.elementFromPoint(ev.clientX, ev.clientY)?.closest("[data-drop-index]");
      over = el ? Number(el.getAttribute("data-drop-index")) : null;
      setTouchOver(over);
      if (!scroller) return;
      const r = scroller.getBoundingClientRect();
      if (ev.clientY < r.top + 120) scroller.scrollBy(0, -18);
      else if (ev.clientY > Math.min(r.bottom, window.innerHeight) - 80) scroller.scrollBy(0, 18);
    };
    const end = (ev: PointerEvent) => {
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", end);
      window.removeEventListener("pointercancel", end);
      setTouchOver(null);
      if (ev.type === "pointerup" && over != null) dropBefore(over < 0 ? null : over);
      else dragging.current = null;
    };
    window.addEventListener("pointermove", move, { passive: false });
    window.addEventListener("pointerup", end);
    window.addEventListener("pointercancel", end);
  };

  // ---- page settings (Everyone, or the viewer's variant) ----------------------------
  const length: PageLength = draft ? effectiveLength(draft, editingFor) : {};
  const setLength = (l: PageLength) => {
    const clean: PageLength = {};
    if (l.rows) clean.rows = l.rows;
    const byDevice = Object.fromEntries(Object.entries(l.byDevice ?? {}).filter(([, v]) => v));
    if (Object.keys(byDevice).length) clean.byDevice = byDevice;
    if (editingFor != null) {
      update((p) => {
        const variants = [...(p.variants ?? [])];
        const i = variants.findIndex((v) => v.viewer === editingFor);
        const base = i >= 0 ? variants[i]! : { viewer: editingFor, rows: [] };
        const next = { ...base, length: clean };
        if (i >= 0) variants[i] = next;
        else variants.push(next);
        return { ...p, variants };
      });
    } else update((p) => ({ ...p, length: clean }));
  };
  const [previewOpen, setPreviewOpen] = useState(false);
  const [perDevice, setPerDevice] = useState(false);

  // ---- save / discard / reset ----------------------------------------------------------
  const save = async () => {
    if (!draft || !saved || !dirty || incompleteAudience) return;
    setSaving(true);
    try {
      const scope = saveScope(saved, draft);
      let submitted = normalizePins(draft);
      const addedShared = (page: RowPage) =>
        page.rows.some(
          (row) =>
            !saved.rows.some((old) => old.id === row.id) &&
            (row.placement.audience?.mode ?? "everyone") === "everyone",
        );
      const loadImpact = (page: RowPage) =>
        editingFor == null && addedShared(page)
          ? api.pageImpact(page.key, page).catch(() => null)
          : Promise.resolve(null);
      let impact = await loadImpact(submitted);
      let next: PageDoc;
      try {
        next = await api.putPage(submitted, scope);
      } catch (error) {
        if (!(error instanceof ApiError) || ![409, 412].includes(error.status)) throw error;
        const latest = await api.page(draft.key);
        const rebased = rebasePage(saved, draft, latest.page);
        if (!rebased) throw error;
        submitted = normalizePins(rebased);
        impact = await loadImpact(submitted);
        next = await api.putPage(submitted, scope);
      }
      const inherited = impact?.sharedRowViewers;
      if (live.current.pageKey !== draft.key) return;
      const newest = live.current.draft;
      const queued = newest && newest !== draft ? rebasePage(draft, newest, next.page) : null;
      if (newest && newest !== draft && !queued) {
        setRecovery({ page: newest, base: draft });
        storeDraft(newest, saved.key, saved.revision);
        try {
          localStorage.setItem(draftBaseKey(draft), JSON.stringify(draft));
        } catch {
          /* Keep recovery in memory if storage is unavailable. */
        }
      } else {
        storeDraft(null, saved.key, saved.revision);
      }
      if (queued) storeDraft(queued, next.page.key, next.page.revision);
      setOriginalBase(null);
      doc.setData(next);
      void pages.reload();
      setConflict(false);
      const added = next.page.rows.filter(
        (row) =>
          !saved.rows.some((old) => old.id === row.id) &&
          (row.placement.audience?.mode ?? "everyone") === "everyone",
      );
      const shared =
        editingFor == null
          ? (next.page.variants ?? []).flatMap((variant) =>
              added
                .filter((row) => {
                  const placement = effectiveRow(next.page, row, variant.viewer).placement;
                  return (
                    placement.mode !== "hide" &&
                    (placement.mode === "pinned" || !(variant.onlyFixed ?? next.page.onlyFixed))
                  );
                })
                .map((row) => ({ viewer: variant.viewer, row: row.id })),
            )
          : [];
      setSaveSummary({
        message: editingViewer
          ? t("Saved · {viewer}’s {page} updated", {
              viewer: viewerName(editingViewer),
              page: pageName,
            })
          : t("Saved · {page} updated", { page: pageName }),
        shared: inherited
          ? Object.entries(inherited).flatMap(([row, people]) =>
              people.map((person) => ({ viewer: person.id, row })),
            )
          : shared,
      });
      toast.success(
        affected.length === 1 && affected[0]
          ? t("Saved. Only {viewer}’s version of {page} changed.", {
              viewer: viewerName(affected[0]),
              page: pageName,
            })
          : affected.length > 0
            ? t("Saved. Affects {count} viewers.", { count: affected.length })
            : t("Page saved"),
        {
          description: t("Apps pick it up the next time they load it."),
        },
      );
    } catch (e) {
      if (e instanceof ApiError && (e.status === 409 || e.status === 412)) {
        setConflict(true);
        toast.error(t("Someone else saved this page"), {
          description: t("Your draft is still here."),
        });
      } else toast.error(t("Couldn't save the page"), { description: errorMessage(e) });
    } finally {
      setSaving(false);
    }
  };
  const hideShared = async (viewer: number, id: string) => {
    if (!saved || dirty || saving) return;
    setSaving(true);
    try {
      const latest = await api.page(saved.key);
      const inherited = latest.page.rows.find((entry) => entry.id === id);
      const next = inherited
        ? await api.putPage(
            setOverride(latest.page, viewer, id, {
              placement: withMode(effectiveRow(latest.page, inherited, viewer).placement, "hide"),
            }),
            viewer,
          )
        : latest;
      doc.setData(next);
      setSaveSummary(
        (current) =>
          current && {
            ...current,
            shared: current.shared.filter((item) => item.viewer !== viewer || item.row !== id),
          },
      );
    } catch (error) {
      toast.error(errorMessage(error));
    } finally {
      setSaving(false);
    }
  };
  const discard = async () => {
    if (!saved || !draft) return;
    if (
      !(await confirmDialog({
        title: t("Discard page changes?"),
        message: tn(
          changes,
          "You’ll lose {count} unsaved change.",
          "You’ll lose {count} unsaved changes.",
        ),
        confirmLabel: t("Discard"),
        tone: "danger",
      }))
    )
      return;
    if (live.current.draft !== draft) return;
    storeDraft(null, saved.key, saved.revision);
    setOriginalBase(null);
    setDraft(doc.data?.page ?? saved);
    setPending(null);
    setDrawer(null);
  };
  const loadTheirs = async () => {
    if (!draft || !saved) return;
    const accepted = await confirmDialog({
      title: t("Open the latest version?"),
      message: (
        <ul className="list-disc space-y-1 ps-5">
          {changeList.map((change, index) => (
            <li key={index}>{change}</li>
          ))}
        </ul>
      ),
      confirmLabel: t("Keep my draft and open latest"),
    });
    if (!accepted || live.current.draft !== draft) return;
    try {
      const latest = await api.page(draft.key);
      if (live.current.draft !== draft) return;
      setRecovery({ page: draft, base: saved });
      setOriginalBase(null);
      setConflict(false);
      doc.setData(latest);
      setDraft(latest.page);
    } catch (error) {
      toast.error(errorMessage(error));
    }
  };
  const recover = () => {
    if (!recovery || recovery.page.key !== pageKey) return;
    setOriginalBase(recovery.base ?? null);
    setDraft(recovery.page);
    setConflict(true);
  };
  const [confirmReset, setConfirmReset] = useState(false);
  /** Puts the page's default rows in the draft: Save keeps them, Discard drops them. */
  // The default rows load from the server. While they do, the buttons that
  // ask for them wait, and the answer is used only if the draft is still the
  // one it was asked for: a page change, an edit or Edit for a viewer drops it.
  const [loadingTemplate, setLoadingTemplate] = useState(false);
  const templateRequest = useRef(0);
  const live = useRef({ draft, pageKey, editingFor });
  useEffect(() => {
    live.current = { draft, pageKey, editingFor };
  });
  /** Drops a pending request for the default rows: its answer won't be used. */
  const dropTemplateRequest = () => {
    templateRequest.current++;
    setLoadingTemplate(false);
  };
  useEffect(dropTemplateRequest, [pageKey]);
  useEffect(() => () => void templateRequest.current++, []);
  const withTemplate = async (apply: (p: RowPage, tpl: RowPage) => RowPage) => {
    if (!draft || !pageKey || editingFor != null || loadingTemplate) return false;
    const asked = { draft, pageKey };
    const id = ++templateRequest.current;
    setLoadingTemplate(true);
    let tpl: RowPage;
    try {
      tpl = await api.pageTemplate(pageKey);
    } catch (e) {
      if (id === templateRequest.current) {
        setLoadingTemplate(false);
        toast.error(t("Couldn't load the default rows"), { description: errorMessage(e) });
      }
      return false;
    }
    if (id !== templateRequest.current) return false;
    setLoadingTemplate(false);
    const now = live.current;
    if (now.pageKey !== asked.pageKey || now.editingFor != null || now.draft !== asked.draft) {
      toast.error(t("The page changed while the default rows loaded: try again"));
      return false;
    }
    setDraft(normalizePins(apply(asked.draft, tpl)));
    return true;
  };
  const resetPage = async () => {
    const done = await withTemplate((p, tpl) => ({ ...tpl, key: p.key, revision: p.revision }));
    if (!done) return;
    setConfirmReset(false);
    toast.success(t("Default rows are in the draft: save the page to keep them"));
  };

  // ---- pickers -----------------------------------------------------------------------
  // The picker counts the draft where there is one: this page's from the
  // designer, other pages' from their kept drafts. This page also shows
  // what its preview shows, so the two never disagree.
  const pageOptions = useMemo(
    () =>
      (pages.data ?? []).map((p) => {
        const current = p.key === pageKey;
        const kept = current ? draft : peekDraft(p.key);
        const edited = current ? dirty : Boolean(kept);
        const count = kept?.rows.length ?? p.rowCount;
        return {
          value: p.key,
          label: edited ? `${p.name} •` : p.name,
          group: p.key === PAGE_HOME ? t("Everywhere") : experienceLabel(p.experience),
          icon: p.key === PAGE_HOME ? <Sparkles size={14} /> : <Library size={14} />,
          hint: [
            tn(count, "{count} row on the page", "{count} rows on the page"),
            edited ? t("unsaved changes") : null,
          ]
            .filter(Boolean)
            .join(" · "),
        };
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [pages.data, locale, pageKey, draft, dirty],
  );
  /** A viewer's name, with their age limit when they have one ("Luca · up to PG"). */
  const viewerLabel = (v: Viewer) =>
    v.ageLimit
      ? t("{viewer} · up to {limit}", { viewer: viewerName(v), limit: v.ageLimit })
      : viewerName(v);
  // ---- layout ------------------------------------------------------------------------
  const pageName = summary?.name ?? (pageKey === PAGE_HOME ? t("Home") : t("This page"));

  const changeList: string[] = [];
  if (draft && saved) {
    for (const edit of rowEdits(saved, draft)) {
      const row = nameOf(edit.row ?? edit.old);
      changeList.push(
        !edit.old
          ? edit.row?.placement.position
            ? t("Added {row} at #{position}", { row, position: edit.row.placement.position })
            : t("Added {row}", { row })
          : !edit.row
            ? t("Removed {row}", { row })
            : edit.moved
              ? t("Moved {row}", { row })
              : t("Changed {row}", { row }),
      );
    }
    for (const edit of variantEdits(saved, draft)) {
      const viewer = viewerById.get(edit.viewer);
      const name = viewer ? viewerName(viewer) : String(edit.viewer);
      for (const item of edit.rows) {
        const row = nameOf(draft.rows.find((row) => row.id === item.id));
        changeList.push(
          item.row?.placement?.mode === "hide"
            ? t("Hid {row} for {viewer}", { row, viewer: name })
            : t("Changed {row} for {viewer}", { row, viewer: name }),
        );
      }
      if (edit.length) changeList.push(t("Changed page length for {viewer}", { viewer: name }));
      if (edit.onlyFixed)
        changeList.push(t("Changed row suggestions for {viewer}", { viewer: name }));
    }
    for (const key of pageSettingKeys) {
      if (!equalValue(saved[key], draft[key])) {
        changeList.push(
          {
            length: t("Changed page length"),
            tuning: t("Changed page tuning"),
            skipHome: t("Changed whether to skip titles already on Home"),
            onlyFixed: t("Changed row suggestions"),
          }[key],
        );
      }
    }
  }
  const changes = changeList.length;
  const affected = useMemo(
    () =>
      draft && saved && dirty && !incompleteAudience
        ? (viewers ?? []).filter(
            (viewer) =>
              !equalValue(pageForViewer(saved, viewer.id), pageForViewer(draft, viewer.id)),
          )
        : [],
    [draft, saved, dirty, incompleteAudience, viewers],
  );
  const affectedLabel =
    affected.length === 1 && affected[0]
      ? t("Affects only {viewer}", { viewer: viewerName(affected[0]) })
      : affected.length > 0
        ? t("Affects {viewers} viewers", { viewers: affected.length })
        : null;
  const audienceHint = t(
    "“Who sees it” controls one row on the shared page. Edit just for a viewer to change their own version of the page.",
  );
  const onlyFixed = draft
    ? (variantFor(draft, editingFor)?.onlyFixed ?? draft.onlyFixed ?? false)
    : false;
  const setOnlyFixed = (value: boolean) => {
    if (editingFor == null) return;
    update((page) => withOnlyFixed(page, editingFor, value));
  };
  const configuredRating =
    previewViewer &&
    (limits[previewViewer.id] ??
      (preview?.access?.viewer === previewViewer.id
        ? preview.access.ageLimit
        : previewViewer.ageLimit));
  const hasNoRatingLimit =
    previewViewer && !configuredRating && !dismissedLimits.includes(previewViewer.id);
  const visiblePreview = (preview?.rows ?? []).filter(
    (row) => !row.ghost && row.mode !== "hide" && !row.pageFull && !row.emptyReason,
  );
  const previewPositions = new Map<string, number>();
  let shelf = 0;
  for (const row of visiblePreview) {
    if (row.kind === FEATURED_BANNER) continue;
    shelf++;
    const stored = previewPage?.rows.find((entry) => entry.id === row.rowId);
    const placement =
      stored && previewPage ? effectiveRow(previewPage, stored, previewAs).placement : undefined;
    previewPositions.set(
      row.hubId,
      placement?.mode === "pinned" ? (placement.position ?? shelf) : (row.slot ?? shelf),
    );
  }
  const pageRows =
    draft?.rows
      .filter((row) => row.source.kind !== FEATURED_BANNER)
      .map((row) => effectiveRow(draft, row, previewAs)) ?? [];
  const pinned = pageRows.filter((row) => row.placement.mode === "pinned").length;
  const unpinned = pageRows.filter((row) => row.placement.mode === "auto").length;
  const previewLength = draft ? effectiveLength(draft, previewAs) : {};
  const previewLimit =
    previewLength.byDevice?.[device] ?? previewLength.rows ?? doc.data?.defaultLength ?? 20;
  const previewOnlyFixed =
    previewPage && (variantFor(previewPage, previewAs)?.onlyFixed ?? previewPage.onlyFixed);
  const maxSuggested = previewOnlyFixed ? 0 : Math.max(0, previewLimit - pinned);
  const picked = Math.min(unpinned, maxSuggested);

  const actions = (
    <div className="flex flex-wrap items-center gap-2">
      {dirty ? (
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant="warning">{t("Unsaved changes · kept if you leave")}</Badge>
          <Button
            variant="ghost"
            size="sm"
            aria-expanded={changeDetails}
            onClick={() => setChangeDetails(!changeDetails)}
          >
            {tn(changes, "{count} change", "{count} changes")}
          </Button>
        </div>
      ) : null}
      {dirty && affectedLabel ? (
        <span className="text-xs text-fg-muted">{affectedLabel}</span>
      ) : null}
      {dirty && incompleteAudience ? (
        <span className="text-xs text-fg-muted">
          {t("Choose at least one viewer for this row.")}
        </span>
      ) : null}
      <Button
        variant="outline"
        size="sm"
        onClick={() => void discard()}
        disabled={!dirty || saving}
      >
        <Undo2 size={14} /> {t("Discard")}
      </Button>
      <Button
        size="sm"
        onClick={() => void save()}
        disabled={!dirty || saving || Boolean(incompleteAudience)}
      >
        <Save size={14} /> {saving ? t("Saving…") : t("Save page")}
      </Button>
    </div>
  );

  const drawerRow: PageRow | null =
    drawer?.kind === "add"
      ? (pending?.row ?? null)
      : drawer?.kind === "edit"
        ? (effective(drawer.rowId) ?? null)
        : null;
  const drawerSource = drawerRow ? sourceByKind.get(drawerRow.source.kind) : undefined;
  const editingRowId = drawer?.kind === "edit" ? drawer.rowId : pending?.row.id;

  if (!pageKey) {
    const needsSpecFilter = Boolean(
      addParam?.startsWith("collection:") || addParam?.startsWith("collections:"),
    );
    const waitingForSpecs = needsSpecFilter && addCollections.loading;
    const originViewer = params.get("fromViewer") ?? params.get("editing");
    const selectedViewer = params.get("editing") ?? originViewer ?? "everyone";
    const originName = originViewer ? viewerById.get(Number(originViewer)) : undefined;
    const waitingForViewer = Boolean(originViewer && !viewers && !viewersError);
    const choosePage = (page: string) => {
      setQuery({
        page,
        editing: selectedViewer === "everyone" ? null : selectedViewer,
        fromViewer: null,
        position: page === params.get("fromPage") ? params.get("position") : null,
        fromPage: null,
      });
    };
    const compatiblePages = waitingForSpecs
      ? []
      : (pages.data ?? []).filter(
          (p) =>
            !addCollections.data?.length ||
            addCollections.data.every((c) => pageFitsCollection(p, c)),
        );
    return (
      <Workspace
        title={t("Recommendations")}
        subtitle={
          addParam?.startsWith("collections:")
            ? t("Which page should the collections go on?")
            : t("Which page should the row go on?")
        }
      >
        <div className="mx-auto max-w-lg space-y-2 p-6">
          {originViewer && originViewer !== "everyone" && !waitingForViewer ? (
            <label className="flex items-center justify-between gap-3 rounded-lg border border-border p-3 text-sm">
              {t("Who sees this row?")}
              <Select
                aria-label={t("Who sees this row?")}
                value={selectedViewer}
                onChange={(e) =>
                  setQuery({ editing: e.currentTarget.value, fromViewer: originViewer })
                }
              >
                <option value={originViewer}>
                  {t("Just for {viewer}", {
                    viewer: originName ? viewerName(originName) : originViewer,
                  })}
                </option>
                <option value="everyone">{t("Everyone")}</option>
              </Select>
            </label>
          ) : null}
          {compatiblePages.map((p) => (
            <button
              key={p.key}
              type="button"
              onClick={() => choosePage(p.key)}
              disabled={selectedViewer !== "everyone" && !originName}
              className="flex w-full items-center justify-between rounded-xl border border-border bg-surface px-4 py-3 text-left hover:border-primary disabled:opacity-50"
            >
              <span className="font-medium text-fg">{p.name}</span>
              <ChevronRight size={16} className="text-fg-subtle" />
            </button>
          ))}
          {viewersError ? <ErrorPanel error={viewersError} /> : null}
          {pages.loading || waitingForSpecs || waitingForViewer ? <Spinner size={18} /> : null}
        </div>
      </Workspace>
    );
  }

  // ---- page settings drawer ---------------------------------------------------------
  const tuningBody = draft ? (
    <div className="space-y-4">
      <TuningPanel
        tuning={editingFor != null ? undefined : draft.tuning}
        inherited={editingFor != null ? draft.tuning : undefined}
        onChange={(tuning) => editingFor == null && update((p) => ({ ...p, tuning }))}
        pageName={pageName}
        viewerName={editingViewer ? viewerName(editingViewer) : null}
        dials={editingFor == null}
      />
    </div>
  ) : null;
  const settingsBody = draft ? (
    <div className="space-y-5">
      {editingFor == null ? (
        <div className="space-y-2">
          <Button
            variant="outline"
            size="sm"
            disabled={!pageRows.length}
            onClick={() => {
              const allPinned = draft.rows.every(
                (r) => r.source.kind === FEATURED_BANNER || r.placement.mode === "pinned",
              );
              update((p) =>
                pinRowsInListOrder({
                  ...p,
                  rows: p.rows.map((row) =>
                    row.source.kind === FEATURED_BANNER
                      ? row
                      : {
                          ...row,
                          placement: withMode(row.placement, allPinned ? "auto" : "pinned"),
                        },
                  ),
                }),
              );
            }}
          >
            {pageRows.length &&
            draft.rows.every(
              (r) => r.source.kind === FEATURED_BANNER || r.placement.mode === "pinned",
            )
              ? t("Unpin every row")
              : t("Pin every row in its current order")}
          </Button>
          <p className="text-xs text-fg-muted">
            {t(
              "Use pins to give everyone the order you see here. Rows still need titles and follow the limits you set for when and for whom they show.",
            )}
          </p>
        </div>
      ) : null}
      <Section title={t("Length")}>
        <Line
          label={t("Up to")}
          hint={t(
            "This is the total for pinned and picked rows. Pinned rows with titles get their spots first, then Ether picks rows to fill the gaps.",
          )}
        >
          <span className="flex items-center gap-2">
            <LengthInput
              label={t("Up to how many rows")}
              value={length.rows}
              placeholder={doc.data?.defaultLength}
              onChange={(n) => setLength({ ...length, rows: n })}
            />
            {t("rows")}
          </span>
        </Line>
        <button
          type="button"
          aria-expanded={perDevice || Boolean(length.byDevice)}
          onClick={() => setPerDevice(!perDevice)}
          className="flex w-full items-center justify-between border-t border-border-subtle pt-3 text-left text-fg-muted"
        >
          {t("Different length per device")}
          {perDevice || length.byDevice ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
        </button>
        {perDevice || length.byDevice
          ? DEVICES.map((d) => (
              <Line key={d} label={deviceLabel(d)}>
                <LengthInput
                  label={t("Rows on {device}", { device: deviceLabel(d) })}
                  value={length.byDevice?.[d]}
                  placeholder={length.rows || doc.data?.defaultLength}
                  onChange={(n) =>
                    setLength({ ...length, byDevice: { ...length.byDevice, [d]: n } })
                  }
                />
              </Line>
            ))
          : null}
      </Section>
      {isLibraryPage ? (
        <Section title={t("This library")}>
          <Line
            label={t("Skip titles Home already shows")}
            hint={t(
              "Titles the viewer's Home leads with stay off this page, so switching tabs always shows something new.",
            )}
          >
            <Switch
              aria-label={t("Skip titles Home already shows")}
              checked={draft.skipHome ?? true}
              disabled={editingFor != null}
              onChange={(e) => {
                const skipHome = e.currentTarget.checked;
                update((p) => ({ ...p, skipHome: skipHome ? undefined : false }));
              }}
            />
          </Line>
        </Section>
      ) : null}
    </div>
  ) : (
    <div className="grid place-items-center p-6">
      <Spinner size={22} label={t("Loading the page")} />
    </div>
  );
  const resetControls =
    editingFor == null ? (
      <div className="flex flex-wrap items-center gap-2">
        {confirmReset ? (
          <>
            <span className="text-sm text-fg-muted">
              {t("Replace this page with its default rows?")}
            </span>
            <Button
              size="sm"
              variant="destructive"
              disabled={loadingTemplate}
              onClick={() => void resetPage()}
            >
              {t("Reset page")}
            </Button>
            <Button
              size="sm"
              variant="ghost"
              onClick={() => {
                dropTemplateRequest();
                setConfirmReset(false);
              }}
            >
              {t("Cancel")}
            </Button>
          </>
        ) : (
          <Button size="sm" variant="ghost" onClick={() => setConfirmReset(true)}>
            <RotateCcw size={13} /> {t("Reset to default")}
          </Button>
        )}
      </div>
    ) : (
      <span />
    );
  const openSettings = () => {
    setPending(null);
    setDrawer(null);
    setSettingsTab("settings");
    setSettingsOpen(true);
  };

  // ---- the toolbar ---------------------------------------------------------------------
  const toolbar = (
    <div className="sticky top-0 z-20 border-b border-border bg-bg/95 px-3 py-2 backdrop-blur sm:px-6">
      <div className="flex flex-wrap items-center gap-2">
        <ToolbarPicker
          ariaLabel={t("Page")}
          value={pageKey}
          onChange={(v) => {
            setPending(null);
            setDrawer(null);
            setQuery({ page: v, as: null, row: null, add: null });
          }}
          searchable
          className="order-1 min-w-0 max-w-[60vw] justify-start text-left font-semibold sm:max-w-xs"
          trigger={
            <span className="inline-flex min-w-0 items-center gap-1.5">
              {pageKey === PAGE_HOME ? (
                <Sparkles size={13} className="shrink-0 text-primary" />
              ) : (
                <Library size={13} className="shrink-0 text-primary" />
              )}
              <span className="truncate">{dirty ? `${pageName} •` : pageName}</span>
            </span>
          }
          options={[
            ...(pageOptions.length
              ? pageOptions
              : [{ value: pageKey, label: pageName, group: "", icon: null, hint: "" }]),
          ]}
        />
        <label className="order-1 inline-flex items-center gap-2 whitespace-nowrap text-xs font-medium text-fg-muted">
          {t("Edit for")}
          <SearchSelect
            ariaLabel={t("Edit for")}
            className="h-8 max-w-56"
            value={String(editingFor ?? "everyone")}
            searchPlaceholder={t("Search viewers by name")}
            searchable
            onChange={(viewer) => {
              closeDrawer();
              setQuery({
                editing: viewer === "everyone" ? null : viewer,
                as: null,
                row: null,
                add: null,
              });
            }}
            options={[
              { value: "everyone", label: t("Everyone") },
              ...[...(viewers ?? [])]
                .sort((a, b) => viewerSortPriority(b) - viewerSortPriority(a))
                .map((viewer) => ({
                  value: String(viewer.id),
                  label: t("Just for {viewer}", { viewer: viewerName(viewer) }),
                })),
            ]}
          />
        </label>
        <Popover
          open={previewOpen}
          onOpenChange={setPreviewOpen}
          align="start"
          className="w-80 space-y-3 p-3"
          trigger={
            <Button
              variant="outline"
              size="sm"
              className="order-2 gap-1.5"
              onClick={() => setPreviewOpen(!previewOpen)}
              aria-haspopup="dialog"
              aria-expanded={previewOpen}
            >
              <Eye size={13} /> {t("Preview as…")} ·{" "}
              {previewViewer ? viewerName(previewViewer) : t("Typical viewer")} ·{" "}
              {deviceLabel(device)} · {at ? formatPreviewAt(at) : t("Now")}{" "}
              <ChevronDown size={13} />
            </Button>
          }
        >
          <Line label={t("Preview as")}>
            <Select
              aria-label={t("Preview as")}
              value={previewAs ?? "typical"}
              disabled={editingFor != null}
              onChange={(e) => setQuery({ as: e.currentTarget.value })}
            >
              <option value="typical">{t("Typical viewer")}</option>
              {(viewers ?? []).map((v) => (
                <option key={v.id} value={v.id}>
                  {viewerLabel(v)}
                </option>
              ))}
            </Select>
          </Line>
          <Line label={t("Device")}>
            <Select
              aria-label={t("Device")}
              value={device}
              onChange={(e) => setDevice(e.currentTarget.value as Device)}
            >
              {DEVICES.map((d) => (
                <option key={d} value={d}>
                  {deviceLabel(d)}
                </option>
              ))}
            </Select>
          </Line>
          <label className="inline-flex shrink-0 items-center gap-1.5 text-sm">
            <span className="sr-only">{t("At")}</span>
            <Input
              aria-label={t("Preview at")}
              type="datetime-local"
              className="h-8 w-44 sm:w-48"
              value={toLocalInput(at ?? new Date())}
              onChange={(e) => {
                const v = e.currentTarget.value;
                setAt(v ? new Date(v) : null);
              }}
            />
            {at ? (
              <Button
                variant="ghost"
                size="sm"
                className="h-7 px-2 text-xs"
                onClick={() => setAt(null)}
              >
                {t("Now")}
              </Button>
            ) : null}
          </label>
        </Popover>
        {editingFor == null && previewAs != null ? (
          <Button
            variant="ghost"
            size="sm"
            className="order-2"
            onClick={() => setQuery({ as: "typical" })}
          >
            {t("Typical viewer")}
          </Button>
        ) : null}
        <span className="order-2 ml-auto flex items-center gap-2 sm:order-3">
          {previewing ? <Spinner size={12} label={t("Building the page")} /> : null}
          <Button variant="outline" size="sm" className="h-8 gap-1.5" onClick={openSettings}>
            <Settings2 size={14} />
            {t("Page settings")}
          </Button>
          {dirty ? null : actions}
        </span>
      </div>
      <p className="mt-2 text-xs text-fg-muted">
        {appsLine(summary?.apps, pageName, pageKey === PAGE_HOME, pageLibrary?.name, locale)}
      </p>
      {saveSummary && !dirty ? (
        <div className="mt-2 rounded-lg border border-success/40 bg-success-subtle px-3 py-2 text-sm">
          <p role="status" className="font-medium">
            {saveSummary.message}
          </p>
          {saveSummary.shared.map(({ viewer, row }) => {
            const person = viewerById.get(viewer);
            const name = person ? viewerName(person) : String(viewer);
            return (
              <div key={`${viewer}:${row}`} className="flex flex-wrap items-center gap-2">
                <span>
                  {t("{row} also appears for {viewer}", { row: nameOf(rowOf(row)), viewer: name })}
                </span>
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={saving}
                  onClick={() => void hideShared(viewer, row)}
                >
                  {t("Hide for {viewer}", { viewer: name })}
                </Button>
              </div>
            );
          })}
        </div>
      ) : null}
      {dirty ? (
        <div className="mt-2 rounded-lg border border-warning/40 bg-warning-subtle px-3 py-2 text-sm">
          {actions}
          {changeDetails && (
            <ul className="max-h-40 list-disc overflow-auto ps-5 text-xs">
              {changeList.map((change, index) => (
                <li key={index}>{change}</li>
              ))}
            </ul>
          )}
        </div>
      ) : null}
    </div>
  );

  const groups: { rowId?: string; label?: string; fan: boolean; items: DisplayRow[] }[] = [];
  for (const d of display) {
    const last = groups.at(-1);
    const pr =
      rowOf(d.row.rowId) ?? (pending && pending.row.id === d.row.rowId ? pending.row : undefined);
    const fan = Boolean(pr?.scope.perLibrary);
    const grouped = fan || (pr && rotatingSources.has(pr.source.kind));
    if (grouped && last && last.rowId === d.row.rowId) last.items.push(d);
    else
      groups.push({
        rowId: grouped ? d.row.rowId : undefined,
        fan,
        label:
          grouped && pr ? (sourceByKind.get(pr.source.kind)?.title ?? pr.source.kind) : undefined,
        items: [d],
      });
  }
  // The bracket names the row and its libraries in their order.
  for (const g of groups) {
    if (!g.fan || !g.label) continue;
    g.label = t("{source} · one row per library: {libraries}", {
      source: g.label,
      libraries: g.items
        .map((d) => libraryName(d.row.library))
        .filter(Boolean)
        .join(" → "),
    });
  }

  const fixedGroup = (group: (typeof groups)[number]) => {
    const id = group.items[0]?.row.rowId;
    return (
      (effective(id) ?? (pending?.row.id === id ? pending?.row : undefined))?.placement.mode ===
      "pinned"
    );
  };
  const fixedGroups = groups
    .filter(fixedGroup)
    .sort((a, b) => (a.items[0]?.position ?? 0) - (b.items[0]?.position ?? 0));
  const poolGroups = groups.filter((group) => !fixedGroup(group));
  const sections = [
    { groups: fixedGroups, title: t("Fixed rows") },
    { groups: poolGroups, title: t("Rows Ether can show") },
  ];

  const previewNames = new Map(preview?.rows?.map((row) => [row.hubId, row.title]));
  const renderRow = (d: DisplayRow, j: number) => {
    const pr =
      rowOf(d.row.rowId) ?? (pending && pending.row.id === d.row.rowId ? pending.row : undefined);
    const previewRow = previewPage?.rows.find((row) => row.id === d.row.rowId) ?? pr;
    const eff =
      previewRow && previewPage ? effectiveRow(previewPage, previewRow, editingFor) : previewRow;
    const source = pr ? sourceByKind.get(pr.source.kind) : sourceByKind.get(d.row.kind);
    const fresh = Boolean(d.row.rowId && !savedIds.has(d.row.rowId));
    const duplicate = d.row.duplicateOf
      ? (previewPage?.rows
          .filter((row) => row.source.kind !== FEATURED_BANNER)
          .findIndex((row) => row.id === d.row.duplicateOf) ?? -1)
      : -1;
    const emptyHint =
      previewCountReason(d.row) ??
      (["only_fixed", "watched", "restricted", "no_in_progress"].includes(d.row.hiddenCode ?? "") ||
      (d.row.hiddenCode === "duplicate" && d.row.kind === "up-next")
        ? previewHiddenReason(d.row)
        : undefined) ??
      (d.row.emptyReason === "no-history" && previewAs == null
        ? t("Typical viewer has no watch history. Pick a real viewer in Preview to see theirs.")
        : d.row.emptyReason === "duplicate"
          ? duplicate >= 0
            ? t(
                "The titles in this row already show elsewhere on the page, starting at row #{n}. Ether shows each title only once.",
                { n: duplicate + 1 },
              )
            : t(
                "The titles in this row already show elsewhere on the page. Ether shows each title only once.",
              )
          : undefined);
    return (
      <PageRowView
        key={d.row.hubId}
        item={d}
        title={previewRowName(d.row, eff?.name ? undefined : source?.title)}
        emptySurface={
          (d.row.present.surface != null || d.row.kind.startsWith("surface:")) &&
          d.row.emptyReason === "no-titles"
        }
        previewNames={previewNames}
        onSkippedSetting={(reason) => {
          if (reason === "restriction" && previewViewer) {
            navigate(`/viewers/${previewViewer.id}/limits`);
          } else if (reason === "home_overlap") openSettings();
          else if (d.row.rowId && rowOf(d.row.rowId)) {
            setPending(null);
            setDrawer({ kind: "edit", rowId: d.row.rowId, focusLook: true });
          }
        }}
        pageRow={eff}

        compact={compact}
        emptyHint={emptyHint}
        showRating={Boolean(preview?.access)}
        collection={(source?.kind ?? d.row.kind) === "collection"}
        selected={Boolean(editingRowId && d.row.rowId === editingRowId)}
        fresh={fresh}
        justViewer={
          editingFor != null && d.row.rowId && draft && hasOverride(draft, editingFor, d.row.rowId)
            ? editingViewer
              ? viewerName(editingViewer)
              : ""
            : null
        }
        sourceTitle={source?.title ?? ""}
        pluginName={source?.plugin}
        libraryName={d.row.library ? libraryName(d.row.library) : undefined}
        viewers={viewers ?? []}
        onEdit={() => openRow(d)}
        onPreviewAs={(v) => setQuery({ editing: null, as: String(v) })}
        onPreviewAt={(value) => setAt(new Date(value))}
        onPin={() => pinRow(d)}
        onHide={() => d.row.rowId && removeStoredRow(d.row.rowId)}
        hideFor={editingFor != null ? (editingViewer ? viewerName(editingViewer) : "") : undefined}
        onReset={() =>
          d.row.rowId &&
          editingFor != null &&
          update((p) => clearOverride(p, editingFor, d.row.rowId!))
        }
        onDragStart={() => (dragging.current = d.row.hubId)}
        onDragEnd={() => (dragging.current = null)}
        onDropBefore={() => dropBefore(d.index)}
        onTouchDrag={(e) => touchDrag(e, d.row.hubId)}
        dropTarget={touchOver === d.index}
        continued={j > 0}
      />
    );
  };

  const pageView = (
    <div>
      <div className="mb-3 flex flex-wrap items-start justify-between gap-2">
        <div className="space-y-1 text-sm text-fg-muted">
          <p>{t("Choose where a row goes, or let Ether choose what fits each viewer.")}</p>
        </div>
        <Button
          variant="outline"
          size="sm"
          aria-pressed={compact}
          onClick={() => setCompact(!compact)}
        >
          {t("Compact view")}
        </Button>
      </div>
      {editingViewer ? (
        <div className="mb-3 flex flex-wrap items-center gap-2 rounded-lg bg-primary-subtle/40 px-3 py-1 text-sm text-primary">
          {t("Changing {page} just for {viewer}", {
            page: pageName,
            viewer: viewerName(editingViewer),
          })}
          <span aria-hidden>·</span>
          <Button
            variant="ghost"
            size="sm"
            onClick={() => {
              closeDrawer();
              setQuery({ editing: null, as: null, row: null, add: null });
            }}
          >
            {t("Back to everyone")}
          </Button>
          {!editingViewer.isOwner ? (
            <Button variant="outline" size="sm" onClick={() => setChildSetup(true)}>
              {t("Set up {viewer} as a child", { viewer: viewerName(editingViewer) })}
            </Button>
          ) : null}
        </div>
      ) : null}
      {conflict ? (
        <div className="mb-3 flex flex-wrap items-center gap-3 rounded-xl border border-warning/40 bg-warning-subtle px-4 py-3 text-sm">
          <AlertTriangle size={16} className="text-warning" />
          <span className="flex-1">
            {t("Someone else saved this page while you were editing. Your draft is still here.")}
          </span>
          <Button size="sm" variant="outline" onClick={() => void loadTheirs()}>
            {t("Load their version")}
          </Button>
        </div>
      ) : null}
      {recovery?.page.key === pageKey ? (
        <Button variant="outline" size="sm" className="mb-3" onClick={recover}>
          {t("Recover draft")}
        </Button>
      ) : null}
      <p className="mb-3 text-xs text-fg-muted">{audienceHint}</p>
      {editingViewer ? (
        <div className="mb-3 rounded-lg border border-border px-3 py-2 text-sm">
          <div className="flex items-center justify-between gap-2">
            <div className="inline-flex items-center gap-2">
              <Switch
                id="recommendations-allow-suggestions"
                checked={!onlyFixed}
                onChange={(event) => setOnlyFixed(!event.currentTarget.checked)}
              />
              <label htmlFor="recommendations-allow-suggestions">{t("Let Ether add rows")}</label>
            </div>
            <span>
              {t("Content rating limit")} · {configuredRating || t("Unrestricted")}
            </span>
          </div>
          {onlyFixed && preview ? (
            <p className="mt-2 text-fg-muted">
              {t("{viewer} will only see: {rows}", {
                viewer: viewerName(editingViewer),
                rows:
                  new Intl.ListFormat(locale).format(
                    visiblePreview
                      .filter((row) => row.kind !== FEATURED_BANNER)
                      .map((row) => row.title),
                  ) || t("No rows"),
              })}
            </p>
          ) : null}
        </div>
      ) : null}
      {(hasNoRatingLimit || (editingViewer && !configuredRating && !editingViewer.isOwner)) &&
      previewViewer ? (
        <div
          className={cn(
            "mb-3 flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border px-3 py-2 text-xs text-fg-muted",
            editingViewer ? "border-warning/40 bg-warning-subtle" : "border-border",
          )}
        >
          <span>
            {editingViewer && !editingViewer.isOwner
              ? t("{viewer} can still browse everything, including R-rated titles.", {
                  viewer: viewerName(editingViewer),
                })
              : t("Rows on {page} don’t limit what {viewer} can browse.", {
                  page: pageName,
                  viewer: viewerName(previewViewer),
                })}
          </span>
          <Link
            to={`/viewers/${previewViewer.id}/limits`}
            className="font-medium text-primary hover:underline"
          >
            {t("Set Parental controls →")}
          </Link>
          {editingViewer && !editingViewer.isOwner ? (
            <div className="w-full">
              <RatingLimitRow
                value={ratingDraft?.viewer === editingViewer.id ? ratingDraft.value : ""}
                onChange={(value) => setRatingDraft({ viewer: editingViewer.id, value })}
              />
              <Button
                size="sm"
                disabled={
                  savingRating || !ratingDraft?.value || ratingDraft.viewer !== editingViewer.id
                }
                onClick={async () => {
                  if (!ratingDraft || ratingDraft.viewer !== editingViewer.id) return;
                  setSavingRating(true);
                  try {
                    const updated = await api.updateUser(editingViewer.id, {
                      maxContentRating: ratingDraft.value,
                    });
                    setLimits((current) => ({
                      ...current,
                      [editingViewer.id]: updated?.maxContentRating ?? ratingDraft.value,
                    }));
                    setPreviewRefresh((revision) => revision + 1);
                    toast.success(t("Rating limit saved"));
                  } catch (error) {
                    toast.error(errorMessage(error));
                  } finally {
                    setSavingRating(false);
                  }
                }}
              >
                {t("Set a content rating limit")}
              </Button>
            </div>
          ) : null}
          <Button
            variant="ghost"
            size="sm"
            className="ml-auto h-6 px-1"
            aria-label={t("Dismiss")}
            onClick={() => setDismissedLimits([...dismissedLimits, previewViewer.id])}
          >
            <X size={13} />
          </Button>
        </div>
      ) : null}
      {preview?.access ? (
        <div
          className="mb-4 flex flex-wrap items-center gap-x-4 gap-y-2 rounded-xl border border-primary/30 bg-primary-subtle/40 px-4 py-3 text-sm"
          aria-label={t("Viewer access")}
        >
          <span className="inline-flex items-center gap-1.5 font-semibold text-fg">
            <ShieldCheck size={16} className="text-primary" />
            {preview.access.ageLimit
              ? t("{viewer} · age limit {limit}", {
                  viewer: preview.access.name,
                  limit: preview.access.ageLimit,
                })
              : preview.access.name}
          </span>
          <span className="text-fg-muted">
            {preview.access.unrated === "hidden"
              ? t("Unrated titles hidden")
              : t("Unrated titles shown")}
          </span>
          <span className="text-fg-muted">
            {preview.access.hiddenLibraries?.length
              ? t("Sees {seen} of {total} libraries (not {hidden})", {
                  seen: preview.access.librariesSeen,
                  total: preview.access.librariesTotal,
                  hidden: preview.access.hiddenLibraries.join(", "),
                })
              : t("Sees all {total} libraries", { total: preview.access.librariesTotal })}
          </span>
          <Link
            to={`/viewers/${preview.access.viewer}`}
            className="ml-auto text-sm font-medium text-primary hover:underline"
          >
            {t("Change in Viewers ›")}
          </Link>
        </div>
      ) : null}
      <div className={cn(compact && "lg:grid lg:grid-cols-[minmax(0,1fr)_18rem] lg:gap-4")}>
        {preview && !previewError ? (
          <details
            open={posterPreviewOpen}
            onToggle={(e) => setPosterPreviewOpen(e.currentTarget.open)}
            className={cn(
              "mb-4 self-start rounded-lg border border-border bg-surface px-4 py-3",
              compact && "lg:col-start-2 lg:row-start-1",
            )}
          >
            <summary className="cursor-pointer text-sm font-medium">
              {t("What {viewer} sees", {
                viewer: previewViewer ? viewerName(previewViewer) : t("Typical viewer"),
              })}
            </summary>
            <div
              className={cn(
                "mt-3 rounded-xl bg-bg p-3",
                compact ? "space-y-1" : "space-y-4 border-4 border-border",
              )}
            >
              <p className="text-xs font-medium text-fg-muted">
                {deviceLabel(device)} · {pageName}
              </p>
              <p className="text-xs text-fg-muted">
                {previewing
                  ? t("Building the page")
                  : dirty || pendingShown
                    ? t("Page draft")
                    : t("Saved page")}
              </p>
              {visiblePreview.map((row) => (
                <section key={row.hubId} className="min-w-0">
                  <h3 className="mb-1 text-sm font-semibold">
                    <span className="me-2 text-fg-muted">
                      {row.kind === FEATURED_BANNER
                        ? t("Top banner")
                        : `#${previewPositions.get(row.hubId)}`}
                    </span>
                    {previewRowName(row, sourceByKind.get(row.kind)?.title)}
                  </h3>
                  {!compact ? <RowBody row={row} showRating={Boolean(preview.access)} /> : null}
                </section>
              ))}
            </div>
          </details>
        ) : null}
        {previewError ? (
          <ErrorPanel error={previewError} />
        ) : !preview ? (
          <div className="grid place-items-center p-10">
            <Spinner size={22} label={t("Building the page")} />
          </div>
        ) : (
          <div className="min-w-0 lg:col-start-1 lg:row-start-1">
            {(preview.rows ?? [])
              .filter(
                (row) =>
                  row.kind === FEATURED_BANNER &&
                  row.rowId &&
                  previewPage?.rows.some((stored) => stored.id === row.rowId),
              )
              .map((row) => renderRow({ row, index: -1 }, 0))}
            <InsertGap
              at={1}
              onAdd={(at) => openAdd(at, 0)}
              active={
                drawer?.kind === "add" &&
                drawer.at === 1 &&
                drawer.picking &&
                drawer.beforeIndex === 0
              }
              onDrop={() => dropBefore(0)}
              dropIndex={0}
              dropTarget={touchOver === 0}
            />
            {display.length === 0 ? (
              <EmptyState
                icon={<Sparkles />}
                title={t("Nothing on this page yet")}
                description={t("Use + to add the first row.")}
              />
            ) : null}
            {sections
              .filter((section) => section.groups.length)
              .map((section) => (
                <section
                  key={section.title}
                  aria-label={section.title}
                  className="border-t border-border pt-3"
                >
                  <h2 className="px-2 pb-1 text-sm font-semibold text-fg">{section.title}</h2>
                  {section.title === t("Rows Ether can show") ? (
                    <p className="px-2 pb-2 text-xs text-fg-muted">
                      {t(
                        "Ether picks up to {count} rows per viewer using their watch history and your Tuning. Most suggested rows need {minimum} matching titles. Ether skips titles already shown above.",
                        { count: maxSuggested, minimum: 12 },
                      )}
                    </p>
                  ) : null}
                  {section.groups.map((g) => {
                    const body = g.items.map(renderRow);
                    const last = g.items[g.items.length - 1]!;
                    const gapIndex = last.index + 1;
                    const gapAt =
                      (last.position ??
                        display.slice(0, gapIndex).filter((d) => !d.row.ghost).length) + 1;
                    return (
                      <div key={g.rowId ?? g.items[0]!.row.hubId}>
                        {g.label && g.items.length > 1 ? (
                          <Block label={g.label}>{body}</Block>
                        ) : (
                          body
                        )}
                        <InsertGap
                          at={gapAt}
                          onAdd={(at) => openAdd(at, gapIndex)}
                          active={
                            drawer?.kind === "add" &&
                            drawer.picking &&
                            drawer.beforeIndex === gapIndex
                          }
                          onDrop={() =>
                            dropBefore(last.index + 1 < display.length ? last.index + 1 : null)
                          }
                          dropIndex={last.index + 1 < display.length ? last.index + 1 : -1}
                          dropTarget={
                            touchOver === (last.index + 1 < display.length ? last.index + 1 : -1)
                          }
                        />
                      </div>
                    );
                  })}
                </section>
              ))}
            <p className="mt-3 text-sm font-medium text-fg">
              {t("Viewers get {fixed}, plus up to {suggested} that Ether picks from {available}.", {
                fixed: tn(
                  pinned,
                  "{count} fixed row with titles",
                  "{count} fixed rows with titles",
                ),
                suggested: tn(picked, "{count} row", "{count} rows"),
                available: tn(unpinned, "{count} other row", "{count} other rows"),
              })}
            </p>
            <div className="mt-3 flex flex-wrap items-center justify-between gap-3 border-t border-border pt-3">
              <label className="flex flex-wrap items-center gap-2 text-sm text-fg-muted">
                {t("Viewers see up to")}
                <LengthInput
                  label={t("Up to how many rows")}
                  value={length.rows}
                  placeholder={doc.data?.defaultLength}
                  onChange={(n) => setLength({ ...length, rows: n })}
                />
                {t(
                  "rows. Ether fills the slots between your pinned rows with the best fits for each viewer.",
                )}
              </label>
              {editingFor == null ? (
                <Button
                  variant="outline"
                  size="sm"
                  disabled={loadingTemplate}
                  onClick={() =>
                    void withTemplate((p, template) => ({
                      ...p,
                      rows: [...p.rows, ...missingDefaults(p, template)],
                    }))
                  }
                >
                  {t("Add suggested rows")}
                </Button>
              ) : null}
            </div>
          </div>
        )}
      </div>
    </div>
  );

  const state = viewersError ? (
    <div className="p-6">
      <ErrorPanel error={viewersError} />
    </div>
  ) : doc.error ? (
    <div className="p-6">
      <ErrorPanel error={doc.error} onRetry={() => void doc.reload()} />
    </div>
  ) : null;

  return (
    <>
      <Workspace
        title={t("Recommendations")}
        subtitle={t("What viewers see first on Home and each library")}
      >
        {state ?? (
          <div
            data-workspace-scroll=""
            className="app-scroll min-h-0 flex-1 overflow-y-auto overflow-x-hidden bg-bg"
          >
            {toolbar}
            <main aria-label={t("The page: edit rows right here")} className="p-3 sm:px-6 sm:py-4">
              {draft ? (
                pageView
              ) : (
                <div className="grid place-items-center p-10">
                  <Spinner size={22} label={t("Loading the page")} />
                </div>
              )}
            </main>
          </div>
        )}
      </Workspace>
      <Drawer
        open={settingsOpen}
        onClose={() => {
          setSettingsOpen(false);
          setConfirmReset(false);
        }}
        title={t("Page settings")}
        size="md"
        footer={
          <div className="flex w-full flex-wrap items-center justify-between gap-2">
            {resetControls}
            <Button onClick={() => setSettingsOpen(false)}>{t("Done")}</Button>
          </div>
        }
      >
        <div className="space-y-4">
          <SubtabNav
            ariaLabel={t("Page settings")}
            active={settingsTab}
            onSelect={(k) => setSettingsTab(k as "settings" | "tuning")}
            tabs={[
              { key: "settings", label: t("Settings") },
              { key: "tuning", label: t("Tuning") },
            ]}
          />
          {settingsTab === "tuning" ? tuningBody : settingsBody}
        </div>
      </Drawer>
      {childSetup && editingViewer && !editingViewer.isOwner && saved ? (
        <ChildSetup
          key={`child-${editingViewer.id}`}
          viewer={editingViewer}
          pageName={pageName}
          onClose={() => setChildSetup(false)}
          onSavePage={async (rating) => {
            setLimits((current) => ({ ...current, [editingViewer.id]: rating }));
            setPreviewRefresh((revision) => revision + 1);
            const latest = await api.page(saved.key);
            const next = await api.putPage(
              withOnlyFixed(latest.page, editingViewer.id, true),
              editingViewer.id,
            );
            const current = live.current.draft;
            if (current && dirty) {
              const rebased = rebasePage(
                saved,
                withOnlyFixed(current, editingViewer.id, true),
                next.page,
              );
              if (rebased) storeDraft(rebased, next.page.key, next.page.revision);
            }
            doc.setData(next);
            setSaveSummary({
              message: t("Saved · {viewer}’s {page} updated", {
                viewer: viewerName(editingViewer),
                page: pageName,
              }),
              shared: [],
            });
          }}
        />
      ) : null}
      <RowDrawer
        key={`row-${editingFor ?? "everyone"}`}
        state={drawer}
        row={drawerRow}
        source={drawerSource}
        isNew={drawer?.kind === "add"}
        ctx={{
          pageKey,
          pageName,
          library: pageLibrary,
          libraries,
          sources: pageSources ?? null,
          collections: sources.data?.collections,
          collectionSpecs: collectionById,
          rowPreviews: preview?.rows?.filter((row) => row.rowId === drawerRow?.id),
          previewPositions,
          sourcesError: sources.error,
          viewers: viewers ?? [],
          editingFor: editingViewer,
          rows: draft?.rows
            .map((row) => effectiveRow(draft, row, editingFor))
            .filter((row) => editorAudienceAllows(row, editingFor)),
          position: drawer?.kind === "add" ? drawer.at : firstFreePin(editingRowId),
          preview: { ...previewContext, page: previewPage ?? undefined },
        }}
        onClose={closeDrawer}
        onPick={pickSource}
        onChange={updateRow}
        onAdd={commitAdd}
        movingExisting={Boolean(pending?.duplicate)}
        onAddCopy={
          pending?.duplicate
            ? () =>
                setPending({
                  ...pending,
                  row: {
                    ...pending.duplicate!,
                    placement: withMode(
                      pending.duplicate!.placement,
                      "pinned",
                      pending.row.placement.position ?? pending.at,
                    ),
                  },
                  duplicate: undefined,
                })
            : undefined
        }
        onRemove={removeOpen}
        onChangeSource={changeSource}
        onTab={(tab) => drawer && setDrawer({ ...drawer, tab })}
      />
    </>
  );
}

function appsLine(
  apps: string[] | undefined,
  page: string,
  home: boolean,
  library: string | undefined,
  locale: string,
): string {
  if (home) {
    return t(
      "What every app shows first: Vela, Silo, Jellyfin and Emby Home, and the rows Plex shows on its main screen for each of your libraries.",
    );
  }
  if (!apps?.length) return t("Inside {library} in each app.", { library: library ?? page });
  const names: Record<string, string[]> = {
    vela: ["Vela"],
    plex: ["Plex"],
    mediaBrowser: ["Jellyfin", "Emby"],
    silo: ["Silo"],
  };
  return t("Applies to {library} in {apps}. Home stays the same.", {
    library: library ?? page,
    apps: new Intl.ListFormat(locale).format(apps.flatMap((app) => names[app] ?? [app])),
  });
}

function draftBaseKey(page: RowPage): string {
  return `ether.recommendations.base:${page.key}@${page.revision}`;
}

function readDraftBase(page: RowPage): RowPage | undefined {
  try {
    return JSON.parse(localStorage.getItem(draftBaseKey(page)) ?? "null") ?? undefined;
  } catch {
    return undefined;
  }
}

function sourceIdentity(row: PageRow, source: PageSource): string {
  const { kind, collectionId, params } = row.source;
  const collection = collectionId ?? (kind === "collection" ? params?.collection : undefined);
  return collection
    ? `collection:${collection}`
    : JSON.stringify([
        kind,
        Object.entries(params ?? {})
          .filter(
            ([key, value]) =>
              key !== "count" &&
              value &&
              value !== source.params?.find((param) => param.key === key)?.default,
          )
          .sort(),
      ]);
}

const rotatingSources = new Set([
  "genre-showcase",
  "more-from-person",
  "more-from-studio",
  "more-from-network",
  "era-favourites",
  "world-cinema",
  "because-you-watched",
]);

function previewRowName(row: PreviewRow, sourceTitle?: string): string {
  if (!rotatingSources.has(row.kind) || !sourceTitle || sourceTitle === row.title) return row.title;
  return t("{template} · today: {pick}", { template: sourceTitle, pick: row.title });
}

function pageForViewer(page: RowPage, viewer: number): RowPage {
  const audienceAllows = (row: PageRow) => {
    const { mode, viewers } = row.placement.audience ?? {};
    return mode === "only"
      ? viewers?.includes(viewer)
      : mode !== "except" || !viewers?.includes(viewer);
  };
  const rows = page.rows
    .map((row) => effectiveRow(page, row, viewer))
    .filter((row) => row.placement.mode !== "hide" && audienceAllows(row))
    .map((row) => ({
      ...row,
      placement: { ...row.placement, audience: { mode: "everyone" as const } },
    }));
  return {
    ...pinRowsInListOrder({ ...page, rows }),
    length: variantFor(page, viewer)?.length ?? page.length,
    onlyFixed: variantFor(page, viewer)?.onlyFixed ?? page.onlyFixed,
    variants: undefined,
  };
}

function previewStorageKey(page: string): string {
  return `ether.recommendations.preview:${page}`;
}

function editorAudienceAllows(row: PageRow, viewer: number | null): boolean {
  const audience = row.placement.audience;
  if (audience?.mode === "only")
    return viewer != null && Boolean(audience.viewers?.includes(viewer));
  return audience?.mode !== "except" || viewer == null || !audience.viewers?.includes(viewer);
}

function collectionPosition(page: RowPage, viewer: number | null, requested: number): number {
  const shelves = page.rows.filter((row) => row.source.kind !== FEATURED_BANNER);
  if (Number.isInteger(requested) && requested > 0) return Math.min(requested, shelves.length + 1);
  const progress = shelves
    .map((row) => effectiveRow(page, row, viewer))
    .filter(
      (row) =>
        ["continue", "up-next"].includes(row.source.kind) &&
        row.placement.mode !== "hide" &&
        editorAudienceAllows(row, viewer),
    );
  return Math.min(
    shelves.length + 1,
    Math.max(progress.length, ...progress.map((row) => row.placement.position ?? 0)) + 1,
  );
}

function withOnlyFixed(page: RowPage, viewer: number, value: boolean): RowPage {
  const variants = [...(page.variants ?? [])];
  const index = variants.findIndex((variant) => variant.viewer === viewer);
  if (index < 0) variants.push({ viewer, rows: [], onlyFixed: value });
  else variants[index] = { ...variants[index]!, onlyFixed: value };
  return { ...page, variants };
}

function viewerSortPriority(viewer: Viewer): number {
  if (viewer.ageLimit) return 2;
  return /(?:kid|child|children|family)s?$/i.test(viewer.username) ||
    /(kids?|child|children|family)/i.test(viewer.title)
    ? 1
    : 0;
}
