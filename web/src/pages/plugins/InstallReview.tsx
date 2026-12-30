import { Badge, Switch, toast } from "@braedonsaunders/appkit-ui";
import { AlertTriangle } from "lucide-react";
import { useState, type ReactNode } from "react";
import { Artwork } from "../../components/Artwork";
import { Disclosure } from "../../components/Disclosure";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";
import { invalidateRegistry } from "../../lib/extend";
import { PermissionSheet, RuntimeLimitsCard } from "./PermissionSheet";
import { confirmLibraryRebuild } from "./rebuildLibrary";
import { kindIcon, kindLabel, type InstallPreview, type PluginSummary } from "./types";

/** Fetches a plugin for review, then installs it with what the owner granted. */
export function usePluginInstall({
  url,
  lan = false,
  listed,
  pkgFile,
  onInstalled,
}: {
  url?: string;
  lan?: boolean;
  /** A plugin in a marketplace, in place of `url`. */
  listed?: { id: string; marketplaceId: string };
  /** A package from this computer, in place of `url`. */
  pkgFile?: { name: string; bytes: ArrayBuffer } | null;
  onInstalled: (pluginId: string) => void | Promise<void>;
}) {
  const [preview, setPreview] = useState<InstallPreview | null>(null);
  const [viewers, setViewers] = useState<number[]>([]);
  const [folders, setFolders] = useState<string[]>([]);
  const [liveTVSources, setLiveTVSources] = useState<string[]>([]);
  const [liveTVIncludeAdult, setLiveTVIncludeAdult] = useState(false);
  const [operatorHosts, setOperatorHosts] = useState<string[]>([]);
  const [shadow, setShadow] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const source = listed ? { kind: "catalogue", ...listed } : { url, lan: lan || undefined };

  const reset = () => {
    setPreview(null);
    setViewers([]);
    setFolders([]);
    setLiveTVSources([]);
    setLiveTVIncludeAdult(false);
    setOperatorHosts([]);
    setShadow(false);
    setBusy(false);
    setError(null);
  };

  const review = async () => {
    setBusy(true);
    setError(null);
    try {
      let res: InstallPreview;
      if (pkgFile) {
        res = await apiFetch<InstallPreview>("/plugins/install/preview", {
          method: "POST",
          headers: { "Content-Type": "application/octet-stream" },
          body: pkgFile.bytes,
        });
      } else {
        res = await apiFetch<InstallPreview>("/plugins/install/preview", {
          method: "POST",
          body: JSON.stringify(source),
        });
      }
      setOperatorHosts([]);
      setPreview(res);
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };

  const install = async (rebuildConfirmation?: string) => {
    if (!preview) return;
    setBusy(true);
    setError(null);
    try {
      let installed: PluginSummary;
      if (pkgFile) {
        const form = new FormData();
        form.append("package", new Blob([pkgFile.bytes]), pkgFile.name);
        form.append(
          "options",
          JSON.stringify({
            reviewFingerprint: preview.reviewFingerprint,
            grants: {
              viewers,
              folders,
              livetvSources: preview.needsLiveTVSources ? liveTVSources : undefined,
              livetvIncludeAdult: preview.needsLiveTVSources ? liveTVIncludeAdult : undefined,
              operatorHosts: preview.needsOperatorHosts ? operatorHosts : undefined,
            },
            shadow,
            acceptAddedPermissions: !!preview.addedPermissions?.length,
            replaceLibraries: rebuildConfirmation ? true : undefined,
            rebuildConfirmation,
          }),
        );
        installed = await apiFetch<PluginSummary>("/plugins/install", {
          method: "POST",
          body: form,
        });
      } else {
        installed = await apiFetch<PluginSummary>("/plugins/install", {
          method: "POST",
          body: JSON.stringify({
            ...source,
            reviewFingerprint: preview.reviewFingerprint,
            grants: {
              viewers: preview.needsViewers ? viewers : undefined,
              folders: preview.needsFolders ? folders : undefined,
              livetvSources: preview.needsLiveTVSources ? liveTVSources : undefined,
              livetvIncludeAdult: preview.needsLiveTVSources ? liveTVIncludeAdult : undefined,
              operatorHosts: preview.needsOperatorHosts ? operatorHosts : undefined,
              lan: lan || undefined,
            },
            shadow,
            acceptAddedPermissions:
              preview.addedPermissions && preview.addedPermissions.length > 0 ? true : undefined,
            replaceLibraries: rebuildConfirmation ? true : undefined,
            rebuildConfirmation,
          }),
        });
      }
      invalidateRegistry();
      toast.success(t("Installed {name}", { name: installed.name }));
      reset();
      await onInstalled(installed.id);
    } catch (e) {
      if (!rebuildConfirmation) {
        const confirmation = await confirmLibraryRebuild(e);
        if (confirmation) return install(confirmation);
      }
      setError(e);
    } finally {
      setBusy(false);
    }
  };

  return {
    preview,
    viewers,
    setViewers,
    folders,
    setFolders,
    liveTVSources,
    setLiveTVSources,
    liveTVIncludeAdult,
    setLiveTVIncludeAdult,
    operatorHosts,
    setOperatorHosts,
    shadow,
    setShadow,
    busy,
    error,
    review,
    install,
    reset,
    /** Back to the address, keeping what was granted. */
    back: () => {
      setPreview(null);
      setError(null);
    },
  };
}

/** A plugin's icon, name and summary, before it is installed. */
export function PluginCard({
  icon,
  kind,
  name,
  badges,
  unverified,
  summary,
  children,
}: {
  icon?: string;
  kind?: Parameters<typeof kindIcon>[0];
  name: string;
  badges?: ReactNode;
  unverified: boolean;
  summary?: string;
  children?: ReactNode;
}) {
  return (
    <div className="flex items-start gap-3.5 rounded-xl border border-border bg-surface p-4">
      {icon ? (
        <Artwork
          src={icon}
          alt={name}
          title=""
          icon={kindIcon(kind, 18)}
          className="size-10 shrink-0 rounded-lg bg-bg-subtle"
          imgClassName="object-contain"
        />
      ) : (
        <span
          aria-hidden
          className="flex size-10 shrink-0 items-center justify-center rounded-lg bg-primary/10 text-primary"
        >
          {kindIcon(kind, 20)}
        </span>
      )}
      <div className="min-w-0 flex-1 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-base font-semibold text-fg">{name}</h3>
          {badges}
          {unverified ? (
            <Badge variant="warning">
              <AlertTriangle size={12} aria-hidden /> {t("Unverified")}
            </Badge>
          ) : null}
        </div>
        {summary ? <p className="text-sm text-fg-muted">{summary}</p> : null}
        {children}
      </div>
    </div>
  );
}

/** What a fetched plugin is, and what it may do once installed. */
export function InstallReview({
  install,
  compact = false,
}: {
  install: ReturnType<typeof usePluginInstall>;
  /** Folds the limits and shadow mode away. */
  compact?: boolean;
}) {
  const { preview } = install;
  if (!preview) return null;
  const summary =
    preview.summary ||
    preview.manifest.ether?.summary ||
    preview.manifest.description ||
    t("No description provided.");
  const kind = preview.manifest.ether?.kind;
  const rawPreviewIcon = preview.icon ?? preview.manifest.ether?.icon ?? preview.manifest.logo;
  const previewIcon =
    rawPreviewIcon && /^(https?:|data:|\/)/.test(rawPreviewIcon) ? rawPreviewIcon : undefined;

  const limits = (
    <RuntimeLimitsCard
      limits={preview.runtimeLimits}
      requested={preview.manifest.ether?.runtime?.limits}
      listItems={preview.listItems}
    />
  );
  const shadowMode = (
    <div className="rounded-xl border border-border bg-surface px-4 py-2">
      <SettingsRow
        setting="plugin-install-shadow-mode"
        title={<label htmlFor="install-shadow-mode">{t("Shadow mode")}</label>}
        description={t(
          "Run this plugin in shadow mode first so its changes are recorded without touching your collections or watch state.",
        )}
        control={
          <Switch
            id="install-shadow-mode"
            checked={install.shadow}
            onChange={(e) => install.setShadow(e.currentTarget.checked)}
            aria-label={t("Shadow mode")}
          />
        }
      />
    </div>
  );
  return (
    <div className="space-y-5">
      <PluginCard
        icon={previewIcon}
        kind={kind}
        name={preview.manifest.name}
        badges={
          <>
            <Badge variant="secondary">{kindLabel(kind, preview.stremioOnly)}</Badge>
            <span className="font-mono text-xs text-fg-muted">v{preview.manifest.version}</span>
          </>
        }
        unverified={!preview.verified}
        summary={summary}
      >
        {preview.manifest.ether?.author?.name ? (
          <p className="text-xs text-fg-subtle">
            {t("By {author}", { author: preview.manifest.ether.author.name })}
          </p>
        ) : null}
      </PluginCard>
      {compact ? null : limits}
      <PermissionSheet
        permissions={preview.permissions}
        durableQuota={preview.durableQuota}
        verified={preview.verified}
        needsViewers={preview.needsViewers}
        needsFolders={preview.needsFolders}
        needsLiveTVSources={preview.needsLiveTVSources}
        needsOperatorHosts={preview.needsOperatorHosts}
        viewers={install.viewers}
        onChangeViewers={install.setViewers}
        folders={install.folders}
        onChangeFolders={install.setFolders}
        liveTVSources={install.liveTVSources}
        onChangeLiveTVSources={install.setLiveTVSources}
        liveTVIncludeAdult={install.liveTVIncludeAdult}
        onChangeLiveTVIncludeAdult={install.setLiveTVIncludeAdult}
        operatorHosts={install.operatorHosts}
        pendingOperatorHosts={preview.pendingOperatorHosts}
        onChangeOperatorHosts={install.setOperatorHosts}
        addedPermissions={preview.addedPermissions}
        listItems={preview.listItems}
      />
      {compact ? (
        <Disclosure label={t("More options")} flush>
          {limits}
          {shadowMode}
        </Disclosure>
      ) : (
        shadowMode
      )}
    </div>
  );
}
