import { Button, Input, Switch } from "@braedonsaunders/appkit-ui";
import { ArrowLeft, Link2, Upload } from "lucide-react";
import { useEffect, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { MutationError } from "../../components/feedback";
import { Field } from "../../components/fields";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";
import { InstallReview, usePluginInstall } from "./InstallReview";

export function InstallDrawer({
  open,
  initialUrl = "",
  mode = "link",
  onClose,
  onInstalled,
}: {
  open: boolean;
  /** "file" installs a plugin package from this computer; "link" from an address. */
  mode?: "link" | "file";
  /** Prefills the address, for entries picked in a plugin directory. */
  initialUrl?: string;
  onClose: () => void;
  onInstalled: (pluginId: string) => void;
}) {
  const [url, setUrl] = useState(initialUrl);
  useEffect(() => {
    if (open && initialUrl) setUrl(initialUrl);
  }, [open, initialUrl]);
  const [lanAddress, setLanAddress] = useState("");
  const [pkgFile, setPkgFile] = useState<{ name: string; bytes: ArrayBuffer } | null>(null);
  const lan = Boolean(url.trim() && lanAddress === url.trim());
  const install = usePluginInstall({
    url: url.trim(),
    lan,
    pkgFile,
    onInstalled: (id) => {
      clear();
      onInstalled(id);
    },
  });
  const { preview, busy, error } = install;

  const clear = () => {
    setUrl("");
    setLanAddress("");
    setPkgFile(null);
  };

  const handleClose = () => {
    clear();
    install.reset();
    onClose();
  };

  const canPreview = Boolean(pkgFile || url.trim().length > 0);
  return (
    <Drawer
      open={open}
      onClose={handleClose}
      title={mode === "file" ? t("Upload a plugin") : t("Install from a link")}
      size="lg"
      footer={
        <div className="flex w-full items-center justify-between gap-2">
          <div>
            {preview ? (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                disabled={busy}
                onClick={install.back}
              >
                <ArrowLeft size={14} /> {t("Back")}
              </Button>
            ) : null}
          </div>
          <div className="flex items-center gap-2">
            <Button type="button" variant="ghost" disabled={busy} onClick={handleClose}>
              {t("Cancel")}
            </Button>
            {preview ? (
              <Button type="button" disabled={busy} onClick={() => void install.install()}>
                {busy ? t("Installing…") : t("Install")}
              </Button>
            ) : (
              <Button
                type="button"
                disabled={busy || !canPreview}
                onClick={() => void install.review()}
              >
                {busy ? t("Checking…") : t("Review permissions")}
              </Button>
            )}
          </div>
        </div>
      }
    >
      <div className="space-y-5">
        <MutationError error={error} />

        {!preview ? (
          <div className="space-y-5">
            {mode === "link" ? (
              <>
                <Field
                  label={t("Plugin address")}
                  hint={t("Paste a manifest.json URL, a Stremio link, or a GitHub repository URL.")}
                  htmlFor="plugin-install-url"
                >
                  <div className="relative">
                    <Link2
                      size={15}
                      className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-fg-subtle"
                      aria-hidden
                    />
                    <Input
                      id="plugin-install-url"
                      aria-label={t("Plugin address")}
                      value={url}
                      onChange={(e) => {
                        setUrl(e.currentTarget.value);
                        setLanAddress("");
                        if (e.currentTarget.value.trim()) setPkgFile(null);
                      }}
                      placeholder={t(
                        "https://github.com/example/plugin or https://…/manifest.json",
                      )}
                      className="pl-9 font-mono text-xs"
                      spellCheck={false}
                      onKeyDown={(e) => {
                        if (e.key === "Enter" && canPreview && !busy) {
                          e.preventDefault();
                          void install.review();
                        }
                      }}
                    />
                  </div>
                </Field>

                <div className="rounded-lg border border-border bg-bg-subtle px-4 py-3">
                  <SettingsRow
                    setting="plugin-install-allow-lan"
                    title={
                      <label htmlFor="plugin-install-lan">{t("Allow local network address")}</label>
                    }
                    description={t(
                      "Confirm that this plugin runs on a device you trust on your LAN.",
                    )}
                    control={
                      <Switch
                        id="plugin-install-lan"
                        checked={lan}
                        disabled={!url.trim() || busy}
                        onChange={(e) => setLanAddress(e.currentTarget.checked ? url.trim() : "")}
                        aria-label={t("Allow local network address")}
                      />
                    }
                  />
                </div>
              </>
            ) : (
              <div className="rounded-xl border border-dashed border-border bg-bg-subtle p-4">
                <div className="flex flex-wrap items-center justify-between gap-3">
                  <div className="min-w-0">
                    <p className="text-sm font-medium text-fg">{t("Plugin package")}</p>
                    <p className="text-xs text-fg-muted">
                      {pkgFile
                        ? t("Selected {name}", { name: pkgFile.name })
                        : t("A .etherpkg or .zip plugin package from your computer.")}
                    </p>
                  </div>
                  <label className="inline-flex cursor-pointer items-center gap-1.5 rounded-md border border-border bg-surface px-3 py-1.5 text-xs font-medium text-fg shadow-xs hover:bg-surface-hover">
                    <Upload size={14} aria-hidden />
                    <span>{pkgFile ? t("Change file") : t("Choose a file")}</span>
                    <input
                      type="file"
                      accept=".etherpkg,.zip,application/octet-stream,application/zip"
                      aria-label={t("Upload .etherpkg")}
                      className="sr-only"
                      onChange={(e) => {
                        const file = e.currentTarget.files?.[0];
                        if (!file) return;
                        void file.arrayBuffer().then((bytes) => {
                          setPkgFile({ name: file.name, bytes });
                          setUrl("");
                          setLanAddress("");
                        });
                      }}
                    />
                  </label>
                </div>
              </div>
            )}
          </div>
        ) : (
          <InstallReview install={install} />
        )}
      </div>
    </Drawer>
  );
}
