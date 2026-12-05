import {
  Badge,
  Button,
  Checkbox,
  EmptyState,
  Input,
  Spinner,
  confirmDialog,
  toast,
} from "@braedonsaunders/appkit-ui";
import { Check, ChevronLeft, LayoutTemplate, Plus, Search } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel } from "../../components/feedback";
import { Segmented } from "../../components/fields";
import { ToolbarPicker } from "../../components/ToolbarPicker";
import { Workspace } from "../../components/workspace";
import { t, tn } from "../../i18n";
import { api, errorMessage } from "../../lib/api";
import type {
  CollectionTemplate,
  CollectionTemplateBundlePreview,
  TitleCard,
} from "../../lib/contract";
import { useAsync } from "../../lib/hooks";
import { normalizeSpec, previewableSpec } from "../../lib/rules";
import { CollectionDetail } from "./CollectionDetail";
import { ArtworkPreview } from "./SettingsPanels";
import { newCollectionHref } from "./links";
import { DescribeDialog } from "./DescribeDialog";
import { clearDraft } from "../../lib/history";

type MediaFilter = "all" | "movie" | "show";

function matchesTemplateMedia(mediaType: string | undefined, filter: MediaFilter): boolean {
  if (filter === "all") return true;
  if (filter === "movie") return !mediaType || mediaType === "movie" || mediaType === "mixed";
  return mediaType === "show" || mediaType === "mixed";
}

function bundleSummary({ willCreate, willSkip }: CollectionTemplateBundlePreview) {
  return tn(
    willCreate,
    "{count} to create ({skipped} already present)",
    "{count} to create ({skipped} already present)",
    { skipped: willSkip },
  );
}

export default function CollectionTemplates({ active = true }: { active?: boolean }) {
  const navigate = useNavigate();
  const location = useLocation();
  const start = (active ? location.state : location.state?.templateStart) as {
    name?: string;
    draftKey?: string;
    returnTo?: string;
    fromLibrary?: string;
    mediaType?: string;
  } | null;
  const templateContext: Record<string, string> = {};
  if (start?.returnTo) templateContext.returnTo = start.returnTo;
  if (start?.fromLibrary) templateContext.fromLibrary = start.fromLibrary;
  const origin = new URLSearchParams(start?.returnTo?.split("?")[1]);
  const viewerContext = Boolean(origin.get("editing"));
  const galleryParams = new URLSearchParams(origin);
  if (start?.fromLibrary) galleryParams.set("fromLibrary", start.fromLibrary);
  const [describePrompt, setDescribePrompt] = useState<string | null>(null);
  const abandonStart = () => {
    if (start?.draftKey) clearDraft(start.draftKey);
  };
  const catalogue = useAsync(() => Promise.all([api.templates(), api.templateBundles()]), []);
  const [query, setQuery] = useState("");
  const [category, setCategory] = useState("all");
  const [mediaFilter, setMediaFilter] = useState<MediaFilter>(
    start?.mediaType === "show" || start?.mediaType === "movie" ? start.mediaType : "all",
  );
  const [checked, setChecked] = useState<string[]>([]);
  const scroller = useRef<HTMLDivElement>(null);
  const scrollTop = useRef<number | null>(null);
  useEffect(() => {
    if (active && scrollTop.current !== null && scroller.current) {
      scroller.current.scrollTop = scrollTop.current;
      scrollTop.current = null;
    }
  }, [active]);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [bundlePreview, setBundlePreview] = useState<CollectionTemplateBundlePreview | null>(null);
  const [selectedTemplates, setSelectedTemplates] = useState<string[]>([]);
  const [templates, rawBundles] = catalogue.data ?? [[], []];
  const bundles = [...rawBundles].sort(
    (a, b) => Number(a.category === "Library") - Number(b.category === "Library"),
  );
  const bundledIds = new Set(bundles.flatMap((bundle) => bundle.templateIds));
  const needle = query.trim().toLocaleLowerCase();

  // Editorial sections and bundles come before the genre, network and studio bundles.
  const allById = new Map(templates.map((template) => [template.id, template]));
  const orderedCategories = [
    ...new Set([
      ...templates
        .filter((template) => !bundledIds.has(template.id))
        .map((template) => template.category),
      ...bundles.flatMap((bundle) =>
        bundle.templateIds
          .map((id) => allById.get(id)?.category)
          .filter((c): c is string => Boolean(c)),
      ),
      ...templates.map((template) => template.category),
    ]),
  ];
  const mediaTemplates = templates.filter((template) =>
    matchesTemplateMedia(template.spec.mediaType, mediaFilter),
  );
  const categoryCounts = new Map<string, number>();
  for (const template of mediaTemplates) {
    categoryCounts.set(template.category, (categoryCounts.get(template.category) ?? 0) + 1);
  }
  const categories = orderedCategories.filter((value) => (categoryCounts.get(value) ?? 0) > 0);
  const activeCategory = category !== "all" && !categoryCounts.has(category) ? "all" : category;

  const matching = mediaTemplates.filter(
    (template) =>
      (activeCategory === "all" || template.category === activeCategory) &&
      [template.name, template.description, template.category, ...(template.tags ?? [])].some(
        (text) =>
          t(text).toLocaleLowerCase().includes(needle) || text.toLocaleLowerCase().includes(needle),
      ),
  );
  const byId = new Map(matching.map((template) => [template.id, template]));
  const more = new Map<string, CollectionTemplate[]>();
  for (const template of matching) {
    if (bundledIds.has(template.id)) continue;
    const group = more.get(template.category) ?? [];
    group.push(template);
    more.set(template.category, group);
  }
  const selected = selectedId ? byId.get(selectedId) : undefined;

  const scopedBundle = (preview: CollectionTemplateBundlePreview) => {
    const items = preview.items.filter((item) =>
      mediaTemplates.some((template) => template.id === item.templateId),
    );
    const willCreate = items.filter((item) => item.action === "create").length;
    return { ...preview, items, willCreate, willSkip: items.length - willCreate };
  };

  const addTemplates = async (ids: string[]) => {
    let created = 0;
    let skipped = 0;
    const pending = new Set(ids);
    if (!viewerContext) {
      for (const bundle of bundles) {
        const selection = bundle.templateIds.filter((id) => pending.has(id));
        if (!selection.length) continue;
        const result = await api.applyTemplateBundle(bundle.id, selection);
        created += result.createdCount;
        skipped += result.skippedCount;
        selection.forEach((id) => pending.delete(id));
      }
    }
    if (pending.size) {
      const existing = await api.collections();
      for (const id of pending) {
        const template = allById.get(id);
        if (!template) continue;
        const name = t(template.spec.name || template.name);
        const matches = (name: string) => name.trim().toLocaleLowerCase();
        if (
          existing.some((item) => item.templateId === id || matches(item.name) === matches(name))
        ) {
          skipped++;
          continue;
        }
        existing.push(
          await api.createCollection(
            normalizeSpec({
              ...template.spec,
              name,
              description: t(template.spec.description ?? template.description),
              templateId: id,
              browseInApps: viewerContext ? false : template.spec.browseInApps,
            }),
          ),
        );
        created++;
      }
    }
    return { created, skipped };
  };

  const notifyCreated = (created: number, skipped: number) => {
    toast.success(
      tn(
        created,
        "Created {count} collection ({skipped} already present).",
        "Created {count} collections ({skipped} already present).",
        { skipped },
      ),
    );
  };

  const applyChecked = async () => {
    if (busy) return;
    const selection = checked.filter((id) => byId.has(id));
    if (!selection.length) return;
    setBusy(true);
    try {
      const result = await addTemplates(selection);
      notifyCreated(result.created, result.skipped);
      setChecked((previous) => previous.filter((id) => !selection.includes(id)));
      setBundlePreview(null);
    } catch (error) {
      toast.error(t("That didn't work"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  };

  const bundleAction = async (id: string, apply: boolean, selection?: string[]) => {
    if (busy) return;
    if (!apply && bundlePreview?.bundle.id === id) {
      setBundlePreview(null);
      return;
    }
    setBusy(true);
    try {
      const preview = scopedBundle(await api.previewTemplateBundle(id));
      if (!apply) {
        setBundlePreview(preview);
        setSelectedTemplates(
          preview.items.filter((item) => item.action === "create").map((item) => item.templateId),
        );
        return;
      }
      const items = preview.items.filter(
        (item) => !selection || selection.includes(item.templateId),
      );
      const ids = items.map((item) => item.templateId);
      if (!ids.length) return;
      const willCreate = items.filter((item) => item.action === "create").length;
      if (
        !(await confirmDialog({
          title: t("Apply bundle"),
          message: `${t(preview.bundle.name)}\n${bundleSummary({ ...preview, willCreate, willSkip: items.length - willCreate })}`,
          confirmLabel: t("Apply bundle"),
        }))
      )
        return;
      if (viewerContext) {
        const result = await addTemplates(ids);
        notifyCreated(result.created, result.skipped);
      } else {
        const result = await api.applyTemplateBundle(
          id,
          mediaFilter === "all" && !selection ? undefined : ids,
        );
        notifyCreated(result.createdCount, result.skippedCount);
      }
      if (bundlePreview?.bundle.id === id) {
        const updated = scopedBundle(await api.previewTemplateBundle(id));
        setBundlePreview(updated);
        setSelectedTemplates((previous) =>
          previous.filter((templateId) =>
            updated.items.some(
              (item) => item.templateId === templateId && item.action === "create",
            ),
          ),
        );
      }
    } catch (error) {
      toast.error(t("That didn't work"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  };

  const selection = {
    checked,
    busy,
    toggle: (id: string) =>
      setChecked((previous) =>
        previous.includes(id) ? previous.filter((value) => value !== id) : [...previous, id],
      ),
  };
  const checkedCount = checked.filter((id) => byId.has(id)).length;

  return (
    <Workspace
      title={t("Templates")}
      leading={
        <Link
          to={galleryParams.size ? `/collections?${galleryParams}` : "/collections"}
          className="inline-flex items-center gap-1 rounded text-sm font-medium text-fg-muted hover:text-fg focus-visible:outline-2 focus-visible:outline-ring"
        >
          <ChevronLeft className="size-4 rtl:rotate-180" aria-hidden /> {t("Collections")}
        </Link>
      }
    >
      <div ref={scroller} className="app-scroll min-h-0 flex-1 overflow-y-auto">
        <div className="sticky top-0 z-20 border-b border-border bg-surface px-4 py-3 sm:px-6">
          <div className="mx-auto flex max-w-7xl flex-wrap items-center gap-2">
            <div className="relative min-w-0 flex-1 basis-40 sm:max-w-sm">
              <Search
                className="pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2 text-fg-subtle"
                aria-hidden
              />
              <Input
                type="search"
                value={query}
                onChange={(event) => setQuery(event.currentTarget.value)}
                placeholder={t("Find a template…")}
                aria-label={t("Find a template…")}
                className="ps-9"
              />
            </div>
            <Segmented
              size="sm"
              ariaLabel={t("Media type")}
              value={mediaFilter}
              onChange={(next) => {
                if (busy) return;
                setBundlePreview(null);
                setSelectedTemplates([]);
                setMediaFilter(next);
                if (
                  category !== "all" &&
                  !templates.some(
                    (tmpl) =>
                      tmpl.category === category && matchesTemplateMedia(tmpl.spec.mediaType, next),
                  )
                ) {
                  setCategory("all");
                }
              }}
              options={[
                { value: "all", label: t("All") },
                { value: "movie", label: t("Movies") },
                { value: "show", label: t("TV shows") },
              ]}
            />
            {checkedCount > 0 && (
              <Button size="sm" disabled={busy} onClick={() => void applyChecked()}>
                {t("Add selected templates")} <Badge variant="secondary">{checkedCount}</Badge>
              </Button>
            )}
            <ToolbarPicker
              ariaLabel={t("Template category")}
              value={activeCategory}
              onChange={setCategory}
              maxHeight={680}
              options={[
                {
                  value: "all",
                  label: t("All categories"),
                  meta: (
                    <span className="text-xs tabular-nums text-fg-subtle">
                      {mediaTemplates.length}
                    </span>
                  ),
                },
                ...categories.map((value) => ({
                  value,
                  label: t(value),
                  meta: (
                    <span className="text-xs tabular-nums text-fg-subtle">
                      {categoryCounts.get(value) ?? 0}
                    </span>
                  ),
                })),
              ]}
            />
          </div>
        </div>
        <main className="mx-auto max-w-7xl space-y-8 p-4 sm:p-6">
          {catalogue.error ? (
            <ErrorPanel error={catalogue.error} onRetry={() => void catalogue.reload()} />
          ) : !catalogue.data ? (
            <div className="grid place-items-center py-16">
              <Spinner label={t("Loading")} />
            </div>
          ) : !matching.length ? (
            <EmptyState
              icon={<LayoutTemplate />}
              title={t("No templates match")}
              action={
                needle ? (
                  <Button onClick={() => setDescribePrompt(query.trim())}>
                    {t("Describe it instead")}
                  </Button>
                ) : undefined
              }
              className="py-16"
            />
          ) : (
            <>
              {more.size > 0 && (
                <section className="space-y-5">
                  {[...more].map(([group, cards]) => (
                    <section key={group} className="space-y-3">
                      <h2 className="text-lg font-semibold text-fg">{t(group)}</h2>
                      <TemplateGrid
                        templates={cards}
                        onSelect={setSelectedId}
                        selection={selection}
                      />
                    </section>
                  ))}
                </section>
              )}
              {bundles.map((bundle) => {
                const cards = bundle.templateIds.flatMap((id) => byId.get(id) ?? []);
                if (!cards.length) return null;
                const preview = bundlePreview?.bundle.id === bundle.id ? bundlePreview : null;
                return (
                  <section key={bundle.id} className="space-y-4 border-b border-border pb-6">
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="min-w-0 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <h2 className="text-lg font-semibold text-fg">{t(bundle.name)}</h2>
                          <Badge variant="secondary">
                            {tn(cards.length, "{count} template", "{count} templates")}
                          </Badge>
                        </div>
                        <p className="text-sm text-fg-muted">{t(bundle.description)}</p>
                      </div>
                      <div className="flex flex-wrap gap-2">
                        <Button
                          variant="outline"
                          size="sm"
                          disabled={busy}
                          aria-expanded={Boolean(preview)}
                          onClick={() => void bundleAction(bundle.id, false)}
                        >
                          {preview ? t("Hide preview") : t("Preview bundle")}
                        </Button>
                        <Button
                          size="sm"
                          disabled={busy || (Boolean(preview) && selectedTemplates.length === 0)}
                          onClick={() =>
                            void bundleAction(
                              bundle.id,
                              true,
                              preview ? selectedTemplates : undefined,
                            )
                          }
                        >
                          <Plus size={14} />{" "}
                          {preview ? t("Add selected templates") : t("Apply bundle")}
                        </Button>
                      </div>
                    </div>
                    {preview && (
                      <div className="space-y-2 rounded-lg border border-border bg-surface p-3 text-xs">
                        <p className="font-medium text-fg">{bundleSummary(preview)}</p>
                        {mediaFilter !== "all" && (
                          <p className="text-fg-muted">
                            {mediaFilter === "show"
                              ? t("Showing TV templates in this bundle")
                              : t("Showing movie templates in this bundle")}
                          </p>
                        )}
                        <ul className="max-h-36 space-y-1 overflow-y-auto">
                          {preview.items.map((item) => (
                            <li
                              key={item.templateId}
                              className="flex justify-between gap-2 text-fg-muted"
                            >
                              <label className="flex items-center gap-2">
                                <input
                                  type="checkbox"
                                  className="accent-primary"
                                  disabled={busy || item.action === "skip_existing"}
                                  checked={selectedTemplates.includes(item.templateId)}
                                  onChange={(event) => {
                                    const checked = event.currentTarget.checked;
                                    setSelectedTemplates((previous) =>
                                      checked
                                        ? [...previous, item.templateId]
                                        : previous.filter((id) => id !== item.templateId),
                                    );
                                  }}
                                />
                                {t(item.name)}
                              </label>
                              {item.action === "skip_existing" ? (
                                <span className="inline-flex shrink-0 items-center gap-1 text-success">
                                  <Check size={11} /> {t("Added")}
                                </span>
                              ) : (
                                <span className="shrink-0">{t("Will create")}</span>
                              )}
                            </li>
                          ))}
                        </ul>
                      </div>
                    )}
                    <TemplateGrid
                      templates={cards}
                      onSelect={setSelectedId}
                      selection={selection}
                    />
                  </section>
                );
              })}
            </>
          )}
        </main>
      </div>
      {active && (
        <Drawer
          open={Boolean(selected)}
          title={t("Collection preview")}
          onClose={() => setSelectedId(null)}
          size="2xl"
          bodyClassName="overflow-y-auto p-0"
        >
          {selected && (
            <CollectionDetail
              key={selected.id}
              spec={normalizeSpec({
                ...selected.spec,
                name: t(selected.name),
                description: t(selected.description),
              })}
              template={selected}
              actions={
                <Button
                  size="sm"
                  aria-label={t("Use template {name}", { name: t(selected.name) })}
                  onClick={() => {
                    setSelectedId(null);
                    scrollTop.current = scroller.current?.scrollTop ?? 0;
                    abandonStart();
                    navigate(newCollectionHref({ ...templateContext, template: selected.id }), {
                      state: {
                        fromTemplates: true,
                        name: start?.name,
                        templateStart: start
                          ? { ...start, name: undefined, draftKey: undefined }
                          : null,
                      },
                    });
                  }}
                >
                  <Plus size={14} /> {t("Use template")}
                </Button>
              }
            />
          )}
        </Drawer>
      )}
      <DescribeDialog
        open={describePrompt !== null}
        initialPrompt={describePrompt ?? undefined}
        onClose={() => setDescribePrompt(null)}
        onApply={(spec) => {
          abandonStart();
          navigate(newCollectionHref(templateContext), {
            state: {
              spec: { ...spec, name: start?.name?.trim() || spec.name },
              fromTemplates: true,
              templateStart: start ? { ...start, name: undefined, draftKey: undefined } : null,
            },
          });
        }}
      />
    </Workspace>
  );
}

function TemplateGrid({
  templates,
  onSelect,
  selection,
}: {
  templates: CollectionTemplate[];
  onSelect: (id: string) => void;
  selection: { checked: string[]; busy: boolean; toggle: (id: string) => void };
}) {
  return (
    <ul className="grid grid-cols-2 gap-3 sm:grid-cols-3 md:grid-cols-4 xl:grid-cols-6">
      {templates.map((template) => (
        <li key={template.id} className="relative min-w-0">
          <Checkbox
            className="absolute end-2 top-2 z-10 bg-surface"
            aria-label={t("Select {name}", { name: t(template.name) })}
            checked={selection.checked.includes(template.id)}
            disabled={selection.busy}
            onChange={() => selection.toggle(template.id)}
          />
          <TemplateCard template={template} onSelect={onSelect} />
        </li>
      ))}
    </ul>
  );
}

function TemplateCard({
  template,
  onSelect,
}: {
  template: CollectionTemplate;
  onSelect: (id: string) => void;
}) {
  const card = useRef<HTMLButtonElement>(null);
  const [items, setItems] = useState<TitleCard[]>([]);
  useEffect(() => {
    const node = card.current;
    if (!node) return;
    const controller = new AbortController();
    const load = () => {
      void api
        .previewCollection(previewableSpec(normalizeSpec(template.spec)), controller.signal, 6)
        .then((preview) => setItems(preview.items ?? []))
        .catch(() => {}); // The artwork preview already handles empty results.
    };
    if (typeof IntersectionObserver === "undefined") {
      load();
      return () => controller.abort();
    }
    const observer = new IntersectionObserver(([entry]) => {
      if (entry?.isIntersecting) {
        observer.disconnect();
        load();
      }
    });
    observer.observe(node);
    return () => {
      observer.disconnect();
      controller.abort();
    };
  }, [template]);

  const name = t(template.name);
  return (
    <button
      ref={card}
      type="button"
      aria-label={t("Preview template {name}", { name })}
      onClick={() => onSelect(template.id)}
      className="group block w-full rounded-lg text-start focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
    >
      <div aria-hidden="true">
        <ArtworkPreview
          spec={normalizeSpec({ ...template.spec, name })}
          items={items}
          size="sm"
          showTitle={false}
          className="aspect-[4/3] transition group-hover:ring-primary/60"
        />
      </div>
      <span className="mt-2 block truncate text-sm font-medium text-fg" title={name}>
        {name}
      </span>
      <span className="block truncate text-xs text-fg-muted" title={t(template.description)}>
        {t(template.description)}
      </span>
    </button>
  );
}
