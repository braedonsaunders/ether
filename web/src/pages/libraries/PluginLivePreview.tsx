import { useLivePreview } from "../../lib/useLivePreview";
import { cn } from "@braedonsaunders/appkit-ui";
import { Loader2, Maximize2, Radio, RotateCcw, Volume2, VolumeX, X } from "lucide-react";
import { useCallback } from "react";
import { t } from "../../i18n";
import { librariesApi, type LibraryLiveItem } from "./api";

/**
 * Floating mini player for a plugin library live item. Resolves and tunes the
 * stream through the server's HLS passthrough/relay pipeline and tears down the
 * ephemeral session immediately on close.
 */
export function PluginLivePreview({
  libraryId,
  tabKey,
  item,
  onClose,
}: {
  libraryId: number;
  tabKey: string;
  item: LibraryLiveItem;
  onClose: () => void;
}) {
  const play = useCallback(
    (hevc: boolean, hevc10: boolean) =>
      librariesApi.playLive(libraryId, item.id, tabKey, hevc, hevc10),
    [libraryId, item.id, tabKey],
  );
  const stop = useCallback((id: string) => librariesApi.stopLive(libraryId, id), [libraryId]);
  const { video, phase, setPhase, error, session, muted, quality, setAttempt, toggleMute } =
    useLivePreview(play, stop, 2);
  const title = session?.title || item.title;

  return (
    <div
      role="dialog"
      aria-label={t("Watching {stream}", { stream: title })}
      className="fixed bottom-3 right-3 z-50 w-[min(26rem,calc(100vw-1.5rem))] overflow-hidden rounded-2xl border border-white/10 bg-black shadow-2xl ring-1 ring-black/40 sm:bottom-5 sm:right-5 sm:w-[min(26rem,calc(100vw-2.5rem))]"
    >
      <div className="group relative aspect-video bg-black">
        <video
          ref={video}
          className="size-full bg-black object-contain"
          playsInline
          muted={muted}
          onPlaying={() => setPhase("playing")}
          aria-label={t("{stream} live", { stream: title })}
        />
        {phase !== "playing" ? (
          <div className="absolute inset-0 grid place-items-center bg-gradient-to-br from-zinc-900 via-black to-zinc-900">
            <div className="flex flex-col items-center gap-3 px-6 text-center">
              <span className="grid size-11 place-items-center rounded-full bg-white/10 text-white">
                <Radio size={20} aria-hidden />
              </span>
              {phase === "tuning" ? (
                <p className="flex items-center gap-2 text-sm text-white/80">
                  <Loader2 size={14} className="animate-spin" />{" "}
                  {t("Starting {stream}…", { stream: title })}
                </p>
              ) : (
                <>
                  <p className="text-sm text-white/90">
                    {error || t("Couldn't play this live stream.")}
                  </p>
                  <button
                    type="button"
                    onClick={() => setAttempt((a) => a + 1)}
                    className="inline-flex items-center gap-1.5 rounded-full bg-white/10 px-3 py-1 text-xs font-medium text-white hover:bg-white/20 max-md:min-h-10 max-md:px-4"
                  >
                    <RotateCcw size={12} /> {t("Try again")}
                  </button>
                </>
              )}
            </div>
          </div>
        ) : null}

        <div className="pointer-events-none absolute inset-x-0 top-0 flex items-center gap-2 bg-gradient-to-b from-black/80 to-transparent px-3 pb-6 pt-2.5">
          <span className="inline-flex items-center gap-1 rounded bg-danger px-1.5 py-0.5 text-[10px] font-bold uppercase tracking-wider text-white">
            <span className="size-1.5 animate-pulse rounded-full bg-white" /> {t("Live")}
          </span>
          <span className="min-w-0 truncate text-xs font-medium text-white">{title}</span>
          <div className="pointer-events-auto ml-auto flex items-center gap-1">
            <PreviewIconButton label={muted ? t("Unmute") : t("Mute")} onClick={toggleMute}>
              {muted ? <VolumeX size={14} /> : <Volume2 size={14} />}
            </PreviewIconButton>
            <PreviewIconButton
              label={t("Full screen")}
              onClick={() => void video.current?.requestFullscreen?.().catch(() => undefined)}
            >
              <Maximize2 size={14} />
            </PreviewIconButton>
            <PreviewIconButton label={t("Stop watching")} onClick={onClose}>
              <X size={15} />
            </PreviewIconButton>
          </div>
        </div>

        <div
          className={cn(
            "pointer-events-none absolute inset-x-0 bottom-0 flex items-end gap-2 bg-gradient-to-t from-black/85 to-transparent px-3 pb-2.5 pt-8 text-[11px] text-white/80 transition-opacity",
            phase === "playing" && "opacity-0 group-hover:opacity-100",
          )}
        >
          <span className="min-w-0 flex-1 truncate">
            {item.subtitle ? <span className="text-white/85">{item.subtitle}</span> : null}
          </span>
          {item.badge ? (
            <span className="shrink-0 rounded-full bg-white/15 px-2 py-0.5">{item.badge}</span>
          ) : null}
          {quality ? <span className="shrink-0 tabular-nums">{quality}</span> : null}
        </div>
      </div>
    </div>
  );
}

function PreviewIconButton({
  label,
  onClick,
  children,
}: {
  label: string;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      aria-label={label}
      title={label}
      onClick={onClick}
      className="grid size-7 place-items-center rounded-full text-white/85 transition-colors hover:bg-white/15 hover:text-white focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-white/60 max-md:size-10"
    >
      {children}
    </button>
  );
}
