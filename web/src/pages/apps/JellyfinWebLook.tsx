import { SearchSelect, SettingsSection, Textarea } from "@braedonsaunders/appkit-ui";
import { SettingsRow } from "../../components/SettingsRow";
import { t } from "../../i18n";

// The Vela skins Jellyfin Web can wear, in Vela's order. The server keeps
// the colours (internal/frontends/mediabrowser/web_theme.go).
export const JELLYFIN_WEB_THEMES = [
  "cinematic-doc",
  "mochi",
  "marquee",
  "jellytwin",
  "index",
  "lounge",
  "latenight",
  "kids",
  "broadcast",
] as const;

export const MAX_CUSTOM_CSS = 64 * 1024;

function themeLabel(id: string): string {
  switch (id) {
    case "cinematic-doc":
      return t("Cinematic");
    case "mochi":
      return t("Mochi");
    case "marquee":
      return t("Marquee");
    case "jellytwin":
      return t("Jelly Twin");
    case "index":
      return t("Index");
    case "lounge":
      return t("Lounge");
    case "latenight":
      return t("Late Night");
    case "kids":
      return t("Kids");
    case "broadcast":
      return t("Broadcast");
    default:
      return id;
  }
}

export function JellyfinWebLook({
  theme,
  customCss,
  onThemeChange,
  onCustomCssChange,
}: {
  theme: string;
  customCss: string;
  onThemeChange: (next: string) => void;
  onCustomCssChange: (next: string) => void;
}) {
  const tooLong = new TextEncoder().encode(customCss).length > MAX_CUSTOM_CSS;
  return (
    <SettingsSection title={t("Jellyfin Web look")}>
      <SettingsRow
        title={t("Theme")}
        description={t(
          "Gives Jellyfin Web the colours of a Vela skin for every viewer. Native Jellyfin apps keep their own look.",
        )}
        control={
          <SearchSelect
            ariaLabel={t("Theme")}
            className="w-full sm:w-80"
            searchable={false}
            value={theme}
            onChange={onThemeChange}
            options={[
              { value: "", label: t("Jellyfin default") },
              ...JELLYFIN_WEB_THEMES.map((id) => ({ value: id, label: themeLabel(id) })),
            ]}
          />
        }
      />
      <SettingsRow
        stacked
        title={t("Custom CSS")}
        description={t(
          "Added after the theme, so your rules win. Every viewer's browser loads it; up to 64 KB.",
        )}
        control={
          <div className="w-full space-y-1">
            <Textarea
              className="w-full font-mono text-xs"
              rows={6}
              spellCheck={false}
              aria-label={t("Custom CSS")}
              aria-invalid={tooLong || undefined}
              placeholder=".skinHeader { backdrop-filter: blur(8px); }"
              value={customCss}
              onChange={(e) => onCustomCssChange(e.currentTarget.value)}
            />
            {tooLong ? (
              <p role="alert" className="text-sm text-danger">
                {t("Custom CSS is over 64 KB.")}
              </p>
            ) : null}
          </div>
        }
      />
    </SettingsSection>
  );
}
