import { Input, Select, SettingsSection, Switch, toast } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { SettingsRow } from "../../components/SettingsRow";
import { t, tn } from "../../i18n";
import { apiFetch, errorMessage } from "../../lib/api";
import { useAsync } from "../../lib/hooks";

type SkipMode = "button" | "automatic" | "off";

/** One viewer's app settings, as GET /api/viewers/{id}/app-settings answers. */
type AppSettings = {
  streamingQualityWifi: string;
  streamingQualityMobile: string;
  autoplayNext: boolean;
  stillWatching: number;
  skipIntro: SkipMode;
  skipCredits: SkipMode;
  skipRecap: SkipMode;
  hideSpoilers: { stills: boolean; summaries: boolean; names: boolean };
  brainRot: {
    show: string;
    corner: string;
    side: string;
    size: string;
    quality: string;
    delay: number;
    url: string;
  };
};

type Reply = { settings: AppSettings; stored: boolean; kid: boolean };

/** A change to any subset of the fields; brainRot and hideSpoilers may be partial too. */
type Change = Partial<Omit<AppSettings, "hideSpoilers" | "brainRot">> & {
  hideSpoilers?: Partial<AppSettings["hideSpoilers"]>;
  brainRot?: Partial<AppSettings["brainRot"]>;
};

const QUALITIES = ["original", "2160p", "1440p", "1080p", "720p", "480p", "360p", "240p", "144p"];
const CLIP_DELAYS = [0, 1, 2, 5, 10, 15, 20, 30, 45, 60];
const CLIP_QUALITIES = ["auto", "2160", "1440", "1080", "720", "480", "360", "240", "144"];

function qualityLabel(value: string): string {
  if (value === "original") return t("Original");
  if (value === "auto") return t("Auto");
  return value.endsWith("p") ? value : `${value}p`;
}

type Option = { value: string; label: string };

function Choice({
  label,
  value,
  options,
  disabled,
  onPick,
}: {
  label: string;
  value: string;
  options: Option[];
  disabled: boolean;
  onPick: (value: string) => void;
}) {
  return (
    <Select
      aria-label={label}
      value={value}
      disabled={disabled}
      onChange={(e) => onPick(e.target.value)}
    >
      {options.map((option) => (
        <option key={option.value} value={option.value}>
          {option.label}
        </option>
      ))}
    </Select>
  );
}

/**
 * The viewer's app settings: what Vela shows under Settings, kept on the
 * server so it follows them to every device. Jellyfin and Emby read the
 * ones they support. Each change saves at once, like the viewer's own
 * Settings screen.
 */
export function ViewerAppSettings({ id }: { id: number }) {
  const saved = useAsync(
    (signal) => apiFetch<Reply>(`/viewers/${id}/app-settings`, { signal }),
    [id],
  );
  const [reply, setReply] = useState<Reply | null>(null);
  const [link, setLink] = useState("");
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    if (saved.data) {
      setReply(saved.data);
      setLink(saved.data.settings.brainRot.url);
    }
  }, [saved.data]);
  if (saved.error) return <ErrorPanel error={saved.error} onRetry={() => void saved.reload()} />;
  if (!reply) return <LoadingRows rows={3} />;
  const s = reply.settings;

  const save = async (change: Change) => {
    setBusy(true);
    try {
      const next = await apiFetch<Reply>(`/viewers/${id}/app-settings`, {
        method: "PUT",
        body: JSON.stringify(change),
      });
      setReply(next);
      setLink(next.settings.brainRot.url);
    } catch (e) {
      toast.error(errorMessage(e));
      setLink(s.brainRot.url);
    } finally {
      setBusy(false);
    }
  };

  const off = { value: "off", label: t("Off") };
  const skipOptions: Option[] = [
    { value: "button", label: t("Show a button") },
    { value: "automatic", label: t("Skip automatically") },
    off,
  ];
  const skipRow = (key: "skipIntro" | "skipCredits" | "skipRecap", title: string) => (
    <SettingsRow
      title={title}
      control={
        <Choice
          label={title}
          value={s[key]}
          options={skipOptions}
          disabled={busy}
          onPick={(value) => {
            const change: Change = {};
            change[key] = value as SkipMode;
            void save(change);
          }}
        />
      }
    />
  );
  const spoilerRow = (key: "stills" | "summaries" | "names", title: string) => (
    <SettingsRow
      className="max-sm:flex-row max-sm:items-center"
      title={title}
      control={
        <Switch
          aria-label={title}
          checked={s.hideSpoilers[key]}
          disabled={busy}
          onChange={(e) => {
            const hideSpoilers: Change["hideSpoilers"] = {};
            hideSpoilers[key] = e.target.checked;
            void save({ hideSpoilers });
          }}
        />
      }
    />
  );
  const qualities = QUALITIES.map((value) => ({ value, label: qualityLabel(value) }));
  const brainRot = s.brainRot;

  return (
    <SettingsSection
      title={t("App settings")}
      description={t("Used by Vela, and by Jellyfin and Emby where they support it.")}
    >
      {!reply.stored ? (
        <p className="text-sm text-fg-muted">
          {t(
            "Vela sends this viewer's own choices the first time they open it, unless you change one here first.",
          )}
        </p>
      ) : null}
      <SettingsRow
        title={t("Streaming quality on Wi-Fi")}
        description={t("Jellyfin and Emby also hold this viewer's streams to it.")}
        control={
          <Choice
            label={t("Streaming quality on Wi-Fi")}
            value={s.streamingQualityWifi}
            options={qualities}
            disabled={busy}
            onPick={(value) => void save({ streamingQualityWifi: value })}
          />
        }
      />
      <SettingsRow
        title={t("Streaming quality on mobile data")}
        control={
          <Choice
            label={t("Streaming quality on mobile data")}
            value={s.streamingQualityMobile}
            options={qualities}
            disabled={busy}
            onPick={(value) => void save({ streamingQualityMobile: value })}
          />
        }
      />
      <SettingsRow
        className="max-sm:flex-row max-sm:items-center"
        title={t("Play the next episode automatically")}
        control={
          <Switch
            aria-label={t("Play the next episode automatically")}
            checked={s.autoplayNext}
            disabled={busy}
            onChange={(e) => void save({ autoplayNext: e.target.checked })}
          />
        }
      />
      <SettingsRow
        title={t("Ask if they're still watching")}
        control={
          <Choice
            label={t("Ask if they're still watching")}
            value={String(s.stillWatching)}
            options={[
              { value: "3", label: t("After 3 episodes") },
              { value: "5", label: t("After 5 episodes") },
              { value: "0", label: t("Never") },
            ]}
            disabled={busy}
            onPick={(value) => void save({ stillWatching: Number(value) })}
          />
        }
      />
      {skipRow("skipIntro", t("Skip intro"))}
      {skipRow("skipCredits", t("Skip credits"))}
      {skipRow("skipRecap", t("Skip recap"))}
      {spoilerRow("stills", t("Hide episode stills"))}
      {spoilerRow("summaries", t("Hide episode summaries"))}
      {spoilerRow("names", t("Hide episode names"))}
      <SettingsRow
        title={t("Brain rot mode")}
        description={reply.kid ? t("Not offered to Kids accounts.") : undefined}
        control={
          <Choice
            label={t("Brain rot mode")}
            value={brainRot.show}
            options={[
              off,
              { value: "corner", label: t("In a corner") },
              { value: "split", label: t("Split screen") },
            ]}
            disabled={busy || reply.kid}
            onPick={(value) => void save({ brainRot: { show: value } })}
          />
        }
      />
      {!reply.kid && brainRot.show === "corner" ? (
        <>
          <SettingsRow
            title={t("Corner")}
            control={
              <Choice
                label={t("Corner")}
                value={brainRot.corner}
                options={[
                  { value: "top-left", label: t("Top left") },
                  { value: "top-right", label: t("Top right") },
                  { value: "bottom-left", label: t("Bottom left") },
                  { value: "bottom-right", label: t("Bottom right") },
                ]}
                disabled={busy}
                onPick={(value) => void save({ brainRot: { corner: value } })}
              />
            }
          />
          <SettingsRow
            title={t("Size")}
            control={
              <Choice
                label={t("Size")}
                value={brainRot.size}
                options={[
                  { value: "small", label: t("Small") },
                  { value: "medium", label: t("Medium") },
                  { value: "large", label: t("Large") },
                ]}
                disabled={busy}
                onPick={(value) => void save({ brainRot: { size: value } })}
              />
            }
          />
        </>
      ) : null}
      {!reply.kid && brainRot.show === "split" ? (
        <SettingsRow
          title={t("Clip side")}
          control={
            <Choice
              label={t("Clip side")}
              value={brainRot.side}
              options={[
                { value: "left", label: t("Left") },
                { value: "right", label: t("Right") },
                { value: "top", label: t("Top") },
                { value: "bottom", label: t("Bottom") },
              ]}
              disabled={busy}
              onPick={(value) => void save({ brainRot: { side: value } })}
            />
          }
        />
      ) : null}
      {!reply.kid && brainRot.show !== "off" ? (
        <>
          <SettingsRow
            title={t("Attention span")}
            description={t("How long the viewer watches before the clip shows up.")}
            control={
              <Choice
                label={t("Attention span")}
                value={String(brainRot.delay ?? 0)}
                options={CLIP_DELAYS.map((minutes) => ({
                  value: String(minutes),
                  label: minutes === 0 ? t("Right away") : minutes === 60 ? t("1 hour") : tn(minutes, "{count} minute", "{count} minutes"),
                }))}
                disabled={busy}
                onPick={(value) => void save({ brainRot: { delay: Number(value) } })}
              />
            }
          />
          <SettingsRow
            title={t("Clip quality")}
            control={
              <Choice
                label={t("Clip quality")}
                value={brainRot.quality}
                options={CLIP_QUALITIES.map((value) => ({ value, label: qualityLabel(value) }))}
                disabled={busy}
                onPick={(value) => void save({ brainRot: { quality: value } })}
              />
            }
          />
          <SettingsRow
            stacked
            title={t("YouTube link")}
            description={t("A YouTube link. Empty uses Vela's default clip.")}
            control={
              <Input
                aria-label={t("YouTube link")}
                value={link}
                maxLength={300}
                disabled={busy}
                placeholder="https://www.youtube.com/watch?v=…"
                onChange={(e) => setLink(e.currentTarget.value)}
                onBlur={() => {
                  if (link.trim() !== brainRot.url) void save({ brainRot: { url: link.trim() } });
                }}
              />
            }
          />
        </>
      ) : null}
    </SettingsSection>
  );
}
