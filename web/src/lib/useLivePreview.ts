import type { LoadPolicy, RetryConfig } from "hls.js";
import { useCallback, useEffect, useRef, useState } from "react";
import { t } from "../i18n";
import { ApiError, errorMessage, sessionXhrSetup } from "./api";
import { formatBitrate } from "./format";

type Phase = "tuning" | "playing" | "error";
type HlsLike = {
  loadSource: (u: string) => void;
  attachMedia: (v: HTMLMediaElement) => void;
  destroy: () => void;
  on: (e: string, fn: (...args: unknown[]) => void) => void;
  recoverMediaError: () => void;
  startLoad: (position: number) => void;
  latestLevelDetails?: { targetduration?: number } | null;
  levels?: { height?: number; bitrate?: number }[];
  currentLevel?: number;
};

// What hls.js reports, for good, when the browser's decoder refused the media. Other media
// errors, a codec it cannot play among them, stay as they are after another try.
const decoderErrors = ["bufferAppendError", "mediaSourceRequiresReset"];
// How often the decoder is started again without a picture in between.
const mediaRecoveries = 3;
const retuneWindow = 120_000;

function serverUnavailable(status: number) {
  return status === 0 || status === 502 || status === 503;
}

function playedSeconds(el: HTMLMediaElement) {
  let total = 0;
  for (let i = 0; i < (el.played?.length ?? 0); i++) total += el.played.end(i) - el.played.start(i);
  return total;
}

// Stop even when the tune finishes after unmount. Share the pending stop across
// channel changes, but let the next Live TV attempt retry a failed DELETE.
function releasePreview(
  tune: Promise<{ id: string }>,
  stopSession: (id: string) => Promise<unknown>,
  retryStop: boolean,
) {
  const release = async () => {
    const session = await tune.catch(() => undefined);
    if (session) await stopSession(session.id);
  };
  let pending: Promise<void> | undefined;
  const stop = () => {
    pending ??= release().catch((error) => {
      if (retryStop) {
        pending = undefined;
        throw error;
      }
    });
    return pending;
  };
  void stop().catch(() => {}); // There may be no mounted player to receive the result.
  return stop;
}

export function useLivePreview<S extends { id: string; playlist: string }>(
  play: (hevc: boolean, hevc10: boolean) => Promise<S>,
  stopSession: (id: string) => Promise<unknown>,
  initialLiveManifestSize: number,
  playlistPrefix = "",
  handleError?: (error: unknown, fail: (message: string) => void) => void,
  previewStop?: React.RefObject<(() => Promise<void>) | null>,
) {
  const video = useRef<HTMLVideoElement>(null);
  const localStop = useRef<(() => Promise<void>) | null>(null);
  const stopped = previewStop ?? localStop;
  const [phase, setPhase] = useState<Phase>("tuning");
  const [error, setError] = useState("");
  const [session, setSession] = useState<S | null>(null);
  const [muted, setMuted] = useState(false);
  const [quality, setQuality] = useState("");
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let hls: HlsLike | null = null;
    let tune: Promise<S> | undefined;
    let live = true;
    let played = false;
    let delay = 1000;
    let nextTry: ReturnType<typeof setTimeout> | undefined;
    let giveUp: ReturnType<typeof setTimeout> | undefined;
    setPhase("tuning");
    setError("");
    setQuality("");
    setSession(null);
    const el = video.current;
    const resetMedia = () => {
      if (!el) return;
      el.pause();
      el.removeAttribute("src");
      el.load();
    };
    const release = () => {
      const old = hls;
      hls = null;
      old?.destroy();
      resetMedia();
      if (!tune) return; // Still waiting for an earlier stop. Leave it in place.
      stopped.current = releasePreview(tune, stopSession, !!previewStop || played);
      tune = undefined;
    };
    const cancelRetune = () => {
      clearTimeout(nextTry);
      clearTimeout(giveUp);
      giveUp = undefined;
      delay = 1000;
    };
    const close = () => {
      live = false;
      cancelRetune();
      release();
    };
    const onPlaying = () => {
      if (!hls) return;
      played = true;
      cancelRetune();
      setPhase("playing");
    };
    const fail = (message: string) => {
      if (!live) return;
      close();
      setError(message);
      setPhase("error");
    };
    // A restart invalidates the playlist URL. Keep one deadline across stops,
    // tunes and replacement playlists until the video actually plays again.
    const retune = (message: string) => {
      giveUp ??= setTimeout(() => {
        fail(message); // Also closes a tune that returns its ID after the deadline.
        setSession(null);
      }, retuneWindow);
      release();
      setPhase("tuning");
      setSession(null);
      setQuality("");
      nextTry = setTimeout(start, delay);
      delay = Math.min(15_000, delay * 2);
    };
    const retryRequest = (error: unknown) =>
      played && error instanceof ApiError && serverUnavailable(error.status);

    async function start() {
      const previousStop = stopped.current?.();
      // An earlier POST may still be waiting for a session ID. Keep its cleanup
      // running after the visible wait expires, without opening a second line.
      let deadline: ReturnType<typeof setTimeout> | undefined;
      try {
        if (previewStop && previousStop && !played) {
          await Promise.race([
            previousStop,
            new Promise<never>((_, reject) => {
              deadline = setTimeout(reject, 10_000);
            }),
          ]);
        } else await previousStop;
      } catch (e) {
        if (!live) return;
        if (retryRequest(e)) return retune(errorMessage(e));
        fail(t("The request could not be completed. Try again."));
        return;
      } finally {
        clearTimeout(deadline);
      }
      if (!live) return;
      try {
        const hevc =
          typeof MediaSource !== "undefined" &&
          MediaSource.isTypeSupported('video/mp4; codecs="hvc1.1.6.L153.B0"');
        const hevc10 = hevc && MediaSource.isTypeSupported('video/mp4; codecs="hvc1.2.4.L153.B0"');
        tune = play(hevc, hevc10);
        const s = await tune;
        if (!live) return;
        setSession(s);
        const { default: Hls } = await import("hls.js");
        const el = video.current;
        if (!live || !el) return;
        if (!Hls.isSupported()) {
          fail(t("This browser can't play HLS through Media Source Extensions."));
          return;
        }
        const deadline = performance.now() + 30_000;
        let manifestLoaded = false;
        const retry: RetryConfig = {
          maxNumRetry: 8,
          retryDelayMs: 1000,
          maxRetryDelayMs: 4000,
          shouldRetry: (_config, count, timeout, response) =>
            count < (manifestLoaded ? 3 : 8) &&
            (manifestLoaded || performance.now() < deadline) &&
            (timeout || response?.code === 502 || response?.code === 503),
        };
        const loadPolicy: LoadPolicy = {
          default: {
            maxTimeToFirstByteMs: 10_000,
            maxLoadTimeMs: 10_000,
            timeoutRetry: retry,
            errorRetry: retry,
          },
        };
        const h = new Hls({
          manifestLoadPolicy: loadPolicy,
          playlistLoadPolicy: loadPolicy,
          // Three target durations behind the edge (12s for shared output).
          liveSyncDurationCount: 3,
          initialLiveManifestSize,
          maxBufferLength: 24,
          maxMaxBufferLength: 24,
          backBufferLength: 8,
          // Never hands the session to a channel's own (cross-origin) media host.
          xhrSetup: sessionXhrSetup,
        }) as unknown as HlsLike;
        hls = h;
        let recoveries = 0;
        let broke = 0; // where the first of them happened; the element reads 0 while it starts anew
        let sawOutage = false;
        h.on(Hls.Events.MANIFEST_PARSED, () => {
          manifestLoaded = true;
          sawOutage = false;
        });
        h.on(Hls.Events.LEVEL_LOADED, () => {
          sawOutage = false;
        });
        h.on(Hls.Events.ERROR, (...args: unknown[]) => {
          if (hls !== h) return;
          const data = args[1] as {
            fatal?: boolean;
            type?: string;
            details?: string;
            response?: { code?: number };
          };
          const status = data.response?.code;
          const unavailable =
            status !== undefined
              ? serverUnavailable(status)
              : data.type === "networkError" &&
                (!data.details || /Load(Error|TimeOut)$/i.test(data.details));
          // A restart may first cause a retryable outage, then a 404 when
          // the server comes back. Stop and line handoffs give a bare 404.
          if (!data.fatal) {
            if (unavailable) sawOutage = true;
            return;
          }
          if (decoderErrors.includes(data.details ?? "")) {
            // Recovering starts a new media element source, so "played" counts from there.
            if (playedSeconds(el) > 10) recoveries = 0;
            if (recoveries < mediaRecoveries) {
              if (recoveries === 0) broke = el.currentTime;
              recoveries++;
              h.recoverMediaError();
              // What broke the decoder is at this place: go on a piece further each try.
              h.startLoad(broke + recoveries * (h.latestLevelDetails?.targetduration || 4));
              el.play()?.catch(() => undefined);
              return;
            }
          }
          const code = status ?? 0;
          const message =
            code >= 400
              ? t("The stream returned HTTP {code}.", { code })
              : data.details
                ? t("Playback stopped ({details}).", { details: data.details })
                : t("Playback stopped (stream error).");
          if (played && (unavailable || (code === 404 && sawOutage))) retune(message);
          else fail(message);
        });
        h.on(Hls.Events.LEVEL_SWITCHED, () => {
          if (hls !== h) return;
          const l = h.levels?.[h.currentLevel ?? 0];
          if (l)
            setQuality(
              [l.height ? `${l.height}p` : "", l.bitrate ? formatBitrate(l.bitrate) : ""]
                .filter(Boolean)
                .join(" · "),
            );
        });
        h.attachMedia(el);
        h.loadSource(`${playlistPrefix}${s.playlist}`);
        el.play()?.catch(() => {
          if (hls !== h) return;
          // Autoplay with sound was refused; start muted instead.
          el.muted = true;
          setMuted(true);
          void el.play()?.catch(() => undefined);
        });
      } catch (e) {
        if (!live) return;
        if (retryRequest(e)) return retune(errorMessage(e));
        cancelRetune();
        if (handleError) handleError(e, fail);
        else fail(errorMessage(e));
        live = false; // A PIN prompt also requires the viewer to continue.
      }
    }

    let resume = false;
    const hide = () => {
      resume = live;
      close();
    };
    const show = (event: PageTransitionEvent) => {
      // Restoring from the back/forward cache does not remount the component.
      if (event.persisted && resume) setAttempt((n) => n + 1);
    };
    resetMedia();
    el?.addEventListener("playing", onPlaying);
    window.addEventListener("pagehide", hide);
    window.addEventListener("pageshow", show);
    void start();
    return () => {
      window.removeEventListener("pagehide", hide);
      window.removeEventListener("pageshow", show);
      el?.removeEventListener("playing", onPlaying);
      close();
    };
  }, [
    play,
    stopSession,
    initialLiveManifestSize,
    playlistPrefix,
    handleError,
    attempt,
    stopped,
    previewStop,
  ]);

  const toggleMute = useCallback(() => {
    const el = video.current;
    if (!el) return;
    el.muted = !el.muted;
    setMuted(el.muted);
  }, []);

  return { video, phase, error, session, muted, quality, setAttempt, toggleMute };
}
