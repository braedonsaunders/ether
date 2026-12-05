import {
  Badge,
  Button,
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
  const start = useLocation().state as { name?: string; draftKey?: string } | null;
  const [describePrompt, setDescribePrompt] = useState<string | null>(null);
  const abandonStart = () => {
    if (start?.draftKey) clearDraft(start.draftKey);
  };
  const catalogue = useAsync(() => Promise.all([api.templates(), api.templateBundles()]), []);
  const [query, setQuery] = useState("");
  const [category, setCategory] = useState("all");
  const [mediaFilter, setMediaFilter] = useState<MediaFilter>("all");
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [bundlePreview, setBundlePreview] = useState<CollectionTemplateBundlePreview | null>(null);
  const [templates, bundles] = catalogue.data ?? [[], []];
  const needle = query.trim().toLocaleLowerCase();

  // Order categories in page-display order: bundled sections first (Movie
  // genres, TV genres, TV networks, Movie studios), then More templates
  // sections in catalogue order.
  const allById = new Map(templates.map((template) => [template.id, template]));
  const knownCategories = new Set(templates.map((template) => template.category));
  const orderedCategories = [
    ...new Set([
      ...bundles.map((bundle) => bundle.name).filter((name) => knownCategories.has(name)),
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
  const bundledIds = new Set(bundles.flatMap((bundle) => bundle.templateIds));
  const more = new Map<string, CollectionTemplate[]>();
  for (const template of matching) {
    if (bundledIds.has(template.id)) continue;
    const group = more.get(template.category) ?? [];
    group.push(template);
    more.set(template.category, group);
  }
  const selected = selectedId ? byId.get(selectedId) : undefined;

  const bundleAction = async (id: string, apply: boolean) => {
    if (busy) return;
    if (!apply && bundlePreview?.bundle.id === id) {
      setBundlePreview(null);
      return;
    }
    setBusy(true);
    try {
      const preview = await api.previewTemplateBundle(id);
      if (!apply) {
        setBundlePreview(preview);
        return;
      }
      if (
        !(await confirmDialog({
          title: t("Apply bundle"),
          message: `${t(preview.bundle.name)}\n${bundleSummary(preview)}`,
          confirmLabel: t("Apply bundle"),
        }))
      )
        return;
      const result = await api.applyTemplateBundle(id);
      toast.success(t("Template bundle applied"), {
        description: tn(
          result.createdCount,
          "Created {count} collection ({skipped} already present).",
          "Created {count} collections ({skipped} already present).",
          { skipped: result.skippedCount },
        ),
      });
      if (bundlePreview?.bundle.id === id) setBundlePreview(await api.previewTemplateBundle(id));
    } catch (error) {
      toast.error(t("That didn't work"), { description: errorMessage(error) });
    } finally {
      setBusy(false);
    }
  };

  return (
    <Workspace
      title={t("Templates")}
      leading={
        <Link
          to="/collections"
          className="inline-flex items-center gap-1 rounded text-sm font-medium text-fg-muted hover:text-fg focus-visible:outline-2 focus-visible:outline-ring"
        >
          <ChevronLeft className="size-4 rtl:rotate-180" aria-hidden /> {t("Collections")}
        </Link>
      }
    >
      <div className="app-scroll min-h-0 flex-1 overflow-y-auto">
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
                          disabled={busy}
                          onClick={() => void bundleAction(bundle.id, true)}
                        >
                          <Plus size={14} /> {t("Apply bundle")}
                        </Button>
                      </div>
                    </div>
                    {preview && (
                      <div className="space-y-2 rounded-lg border border-border bg-surface p-3 text-xs">
                        <p className="font-medium text-fg">{bundleSummary(preview)}</p>
                        <ul className="max-h-36 space-y-1 overflow-y-auto">
                          {preview.items
                            .filter((item) => byId.has(item.templateId))
                            .map((item) => (
                              <li
                                key={item.templateId}
                                className="flex justify-between gap-2 text-fg-muted"
                              >
                                <span>{t(item.name)}</span>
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
                    <TemplateGrid templates={cards} onSelect={setSelectedId} />
                  </section>
                );
              })}
              {more.size > 0 && (
                <section className="space-y-5">
                  <h2 className="text-lg font-semibold text-fg">{t("More templates")}</h2>
                  {[...more].map(([group, cards]) => (
                    <section key={group} className="space-y-3">
                      <h3 className="text-sm font-semibold text-fg-muted">{t(group)}</h3>
                      <TemplateGrid templates={cards} onSelect={setSelectedId} />
                    </section>
                  ))}
                </section>
              )}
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
                    abandonStart();
                    navigate(newCollectionHref({ template: selected.id }), {
                      state: { fromTemplates: true, name: start?.name },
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
          navigate(newCollectionHref(), {
            state: {
              spec: { ...spec, name: start?.name?.trim() || spec.name },
              fromTemplates: true,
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
}: {
  templates: CollectionTemplate[];
  onSelect: (id: string) => void;
}) {
  return (
    <ul className="grid grid-cols-2 gap-3 sm:grid-cols-3 md:grid-cols-4 xl:grid-cols-6">
      {templates.map((template) => (
        <li key={template.id} className="min-w-0">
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
