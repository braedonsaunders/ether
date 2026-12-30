import { ConsoleAvatar } from "../../components/ConsoleImage";
import { hasContact } from "../../lib/contact";
import { useMediaQuery } from "../../lib/hooks";
import { pollPlexLink } from "./plex-link";
import { t } from "../../i18n";
import { SeasonLayer } from "../../components/SeasonLayer";
import { SkinPortalArt } from "../../components/SkinPortalArt";
import { useEffect, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { Loader2 } from "lucide-react";
import { useLocation, useNavigate } from "react-router-dom";
import { HeaderTabs } from "../../components/PageHeader";
import {
  Alert,
  AlertDescription,
  Button,
  Card,
  Input,
  Label,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { PasswordInput, Segmented } from "../../components/fields";
import { EtherLogo } from "../../components/brand";
import {
  ContactLinks,
  ContactOwnerHint,
  ServerOwnerCard,
  useOwnerContact,
} from "../../components/ContactLinks";
import type { Bootstrap } from "../../lib/types";
import { useRouteDocumentTitle } from "../../lib/document-title";
import { signInAdmissionMessage } from "../../lib/sign-in-error";
import { useVelaSkinTheme } from "../../lib/vela-skin-theme";
import { ConnectApps } from "./ConnectApps";
import { ReportProblem } from "./ReportProblem";
import { WatchTogether } from "./WatchTogether";
import { MIN_LOCAL_PASSWORD } from "./SignInMethods";
import { Account, viewerDisplayName, type Viewer } from "./Account";
import { PortalError, request } from "./portal-request";

const SESSION_KEY = "ether.viewerPortal";
const CODE_LENGTH = 6;
const STARTUP_POLL_MS = 3000;

/**
 * False while Ether is still starting or can't be reached. A starting Ether
 * answers ready: false itself, and a proxy without Ether behind it answers 5xx.
 * Any other refusal comes from something in between, and waiting won't end it.
 */
async function etherReady(): Promise<boolean> {
  let res: Response;
  try {
    res = await fetch("/ether/api/startup-status", {
      cache: "no-store",
      headers: { Accept: "application/json" },
    });
  } catch {
    return false;
  }
  if (res.status >= 500) return false;
  if (!res.ok) return true;
  const status = (await res.json().catch(() => null)) as { ready?: boolean } | null;
  return status?.ready !== false;
}

function portalTabs() {
  return [
    { key: "apps", label: t("TV & apps") },
    { key: "account", label: t("Account") },
    { key: "help", label: t("Help") },
  ];
}

function moveTabFocus(event: KeyboardEvent<HTMLDivElement>) {
  if (!(event.target instanceof HTMLButtonElement) || event.target.role !== "tab") return;
  const tabs = Array.from(event.currentTarget.querySelectorAll<HTMLButtonElement>('[role="tab"]'));
  const index = tabs.indexOf(event.target);
  const next = {
    ArrowLeft: (index + tabs.length - 1) % tabs.length,
    ArrowRight: (index + 1) % tabs.length,
    Home: 0,
    End: tabs.length - 1,
  }[event.key];
  if (next === undefined) return;
  event.preventDefault();
  tabs[next]?.focus();
}

type Method = "plex" | "local";
type Approval = { ok: boolean; device?: string; app?: string };

const APP_NAMES: Record<string, string> = {
  plex: "Plex",
  jellyfin: "Jellyfin",
  emby: "Emby",
  silo: "Silo",
  stremio: "Stremio",
};

function normalizeCode(raw: string): string {
  return raw
    .toUpperCase()
    .replace(/[^A-Z0-9]/g, "")
    .slice(0, CODE_LENGTH);
}

function approvalDetail(device: string, app: string): string {
  const known = APP_NAMES[app.toLowerCase()];
  const name = known || app;
  if (name && device && name.toLowerCase() !== device.toLowerCase())
    return t("{app} on {device}", { app: name, device });
  return device || name;
}

/** A short rising chime. Browsers that block autoplay leave it silent. */
function playApprovalSound() {
  const Ctx =
    window.AudioContext ??
    (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext;
  if (!Ctx) return;
  try {
    const ctx = new Ctx();
    const start = ctx.currentTime;
    [523.25, 659.25, 783.99].forEach((freq, i) => {
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      const at = start + i * 0.11;
      osc.type = "sine";
      osc.frequency.value = freq;
      gain.gain.setValueAtTime(0.0001, at);
      gain.gain.exponentialRampToValueAtTime(0.07, at + 0.02);
      gain.gain.exponentialRampToValueAtTime(0.0001, at + 0.28);
      osc.connect(gain).connect(ctx.destination);
      osc.start(at);
      osc.stop(at + 0.3);
    });
    void ctx.resume().catch(() => undefined);
    window.setTimeout(() => void ctx.close().catch(() => undefined), 900);
  } catch {
    // Autoplay was blocked, or this browser has no audio engine.
  }
}

export default function Me() {
  const location = useLocation();
  const navigate = useNavigate();
  const tabs = portalTabs();
  // /me/<tab>/<screen>
  const [, , tabKey, screen] = location.pathname.split("/");
  const activeTab = tabs.find(({ key }) => key === tabKey) ?? tabs[0]!;
  const phone = useMediaQuery("(max-width: 639px)");
  const [token, setToken] = useState(() => sessionStorage.getItem(SESSION_KEY) ?? "");
  const [starting, setStarting] = useState(false);
  const [loadFailed, setLoadFailed] = useState(false);
  const [loadAttempt, setLoadAttempt] = useState(0);
  const [viewerStarting, setViewerStarting] = useState(false);
  const [viewerAttempt, setViewerAttempt] = useState(0);
  const [viewer, setViewer] = useState<Viewer | null>(null);
  const [methods, setMethods] = useState<Method[] | null>(null);
  const [method, setMethod] = useState<Method>("plex");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [code, setCode] = useState(() =>
    normalizeCode(new URLSearchParams(location.search).get("code") ?? ""),
  );
  const [message, setMessage] = useState("");
  const [approved, setApproved] = useState<Approval | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [pinURL, setPinURL] = useState("");
  const [inviteSecret, setInviteSecret] = useState("");
  const [inviteUnavailable, setInviteUnavailable] = useState(false);
  const cancelled = useRef(false);
  const codeRef = useRef<HTMLInputElement>(null);
  const submitted = useRef("");
  // The portal wears the viewer's Vela skin, so the two look the same.
  const skinArtBase = useVelaSkinTheme(viewer?.id);
  const ownerContact = useOwnerContact();

  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
    };
  }, []);

  useEffect(() => {
    const params = new URLSearchParams(window.location.hash.slice(1));
    const secret = params.get("invite");
    if (secret) {
      setInviteSecret(secret);
      window.history.replaceState(
        window.history.state,
        "",
        window.location.pathname + window.location.search,
      );
    }
  }, []);

  // While Ether starts, bootstrap fails or is not ready yet: wait and ask
  // again instead of saying there is no way to sign in. When it keeps failing
  // although Ether is ready, waiting won't help: show the error.
  useEffect(() => {
    let stop = false;
    let timer: number | undefined;
    async function load(again = false) {
      let boot: Bootstrap | null = null;
      try {
        const res = await fetch("/ether/api/bootstrap", {
          headers: { Accept: "application/json", "X-Requested-With": "XMLHttpRequest" },
        });
        if (res.ok) boot = (await res.json()) as Bootstrap;
      } catch {
        boot = null;
      }
      if (stop) return;
      const offered = (boot?.viewerSignInMethods ?? boot?.signInMethods ?? []).filter(
        (item): item is Method => item === "local" || item === "plex",
      );
      if (!boot || offered.length === 0) {
        const ready = await etherReady();
        if (stop) return;
        if (!ready) {
          setStarting(true);
          timer = window.setTimeout(() => void load(), STARTUP_POLL_MS);
          return;
        }
        if (!boot) {
          // Ether may have become ready just after bootstrap failed.
          if (!again) return load(true);
          setStarting(false);
          setLoadFailed(true);
          return;
        }
      }
      setStarting(false);
      setMethods(offered);
      setMethod(offered.includes("plex") ? "plex" : "local");
    }
    void load();
    return () => {
      stop = true;
      window.clearTimeout(timer);
    };
  }, [loadAttempt]);

  useEffect(() => {
    if (!token) {
      setViewer(null);
      return;
    }
    let stop = false;
    let timer: number | undefined;
    request<Viewer>("", token)
      .then((v) => {
        if (stop) return;
        setViewerStarting(false);
        setViewer(v);
      })
      .catch(async (err) => {
        if (stop) return;
        if (err instanceof PortalError && err.code === "unauthorized") {
          sessionStorage.removeItem(SESSION_KEY);
          setToken("");
          setError(t("Your session has expired. Sign in again."));
          return;
        }
        const ready = await etherReady();
        if (stop) return;
        if (!ready) {
          setViewerStarting(true);
          timer = window.setTimeout(() => setViewerAttempt((n) => n + 1), STARTUP_POLL_MS);
          return;
        }
        setViewerStarting(false);
        setError(t("The request could not be completed. Try again."));
      });
    return () => {
      stop = true;
      window.clearTimeout(timer);
    };
  }, [token, viewerAttempt]);

  useEffect(() => {
    if (viewer && !approved) codeRef.current?.focus();
  }, [viewer, approved]);

  function retryLoad() {
    setLoadFailed(false);
    setLoadAttempt((n) => n + 1);
  }

  async function redeemInvite() {
    setBusy(true);
    setError("");
    try {
      const result = await request<{ token: string }>("/invite/redeem", "", {
        secret: inviteSecret,
      });
      sessionStorage.setItem(SESSION_KEY, result.token);
      setViewer(null);
      setApproved(null);
      setToken(result.token);
      setInviteSecret("");
      setMessage("");
      setCode("");
      submitted.current = "";
    } catch (err) {
      if (err instanceof PortalError && err.code === "invite_unavailable")
        setInviteUnavailable(true);
      setError(
        err instanceof PortalError && err.code === "invite_unavailable"
          ? err.message
          : t("The request could not be completed. Try again."),
      );
    } finally {
      setBusy(false);
    }
  }

  async function login(e: FormEvent) {
    e.preventDefault();
    setError("");
    setBusy(true);
    try {
      const result = await request<{ token: string }>("/login", "", { username, password });
      sessionStorage.setItem(SESSION_KEY, result.token);
      setToken(result.token);
      setPassword("");
    } catch (err) {
      setError(err instanceof Error ? err.message : t("Sign-in failed."));
    } finally {
      setBusy(false);
    }
  }

  async function plexSignIn() {
    setError("");
    setBusy(true);
    const popup = window.open("", "plex-viewer-sign-in", "width=560,height=720");
    try {
      const pin = await request<{ handle: string; authUrl: string }>("/pin", "", {});
      if (cancelled.current) return;
      setPinURL(pin.authUrl);
      if (popup) {
        popup.opener = null;
        popup.location.href = pin.authUrl;
      }
      const deadline = Date.now() + 10 * 60 * 1000;
      while (!cancelled.current && Date.now() < deadline) {
        await new Promise((resolve) => setTimeout(resolve, 2000));
        if (cancelled.current) return;
        const result = await request<{ done: boolean; token?: string }>(
          `/pin/${encodeURIComponent(pin.handle)}`,
          "",
          {},
        );
        if (result.done && result.token) {
          sessionStorage.setItem(SESSION_KEY, result.token);
          setToken(result.token);
          return;
        }
      }
      if (!cancelled.current) setError(t("Sign-in timed out. Try again."));
    } catch (err) {
      if (!cancelled.current) {
        const admissionMessage =
          err instanceof PortalError ? signInAdmissionMessage(err.code) : undefined;
        setError(admissionMessage ?? t("Sign-in failed. Try again."));
      }
    } finally {
      popup?.close();
      if (!cancelled.current) {
        setBusy(false);
        setPinURL("");
      }
    }
  }

  async function approve(value: string) {
    if (value.length !== CODE_LENGTH || submitted.current === value) return;
    submitted.current = value;
    setError("");
    setMessage("");
    setBusy(true);
    try {
      const result = await request<Approval>("/quickconnect", token, { code: value });
      setApproved(result);
      setCode("");
      playApprovalSound();
    } catch (err) {
      submitted.current = "";
      setError(err instanceof Error ? err.message : t("The request could not be completed."));
    } finally {
      setBusy(false);
    }
  }

  function onCode(raw: string) {
    const next = normalizeCode(raw);
    setCode(next);
    if (next.length === CODE_LENGTH) void approve(next);
  }

  const localOn = methods?.includes("local") ?? false;
  const plexOn = methods?.includes("plex") ?? false;
  const inviting = Boolean(inviteSecret);
  const settingUp = !inviting && Boolean(token && viewer?.needsSignInSetup);
  const signedIn = !inviting && !settingUp && Boolean(token && viewer);
  const detail = approved ? approvalDetail(approved.device ?? "", approved.app ?? "") : "";
  const heading = inviting
    ? inviteUnavailable
      ? t("Invite link")
      : t("You're invited")
    : settingUp
      ? t("Choose your password")
      : code
        ? t("Approve a TV")
        : t("Sign in to Ether");
  const subheading = inviting
    ? inviteUnavailable
      ? ""
      : t("You were invited to watch on this server. Accept to create your account.")
    : settingUp
      ? t("You'll use it to sign in here and in the Jellyfin and Emby apps.")
      : code
        ? t("Sign in to approve the TV showing {code}.", { code })
        : t("Your viewer page: settings, devices and watch history.");
  const pageTitle = inviting || settingUp || code ? heading : t("Sign in");

  function signOut() {
    sessionStorage.removeItem(SESSION_KEY);
    setToken("");
    setViewer(null);
    setApproved(null);
    setMessage("");
    setError("");
    setCode("");
    submitted.current = "";
  }

  useRouteDocumentTitle({
    matched: true,
    parts: signedIn ? [activeTab.label, t("Viewer portal")] : [pageTitle],
  });

  if (signedIn && viewer) {
    const name = viewerDisplayName(viewer);
    const go = (key: string) => void navigate({ pathname: `/me/${key}`, search: location.search });
    const tabStrip = (
      <HeaderTabs
        set={{
          tabs,
          active: activeTab.key,
          ariaLabel: t("Viewer portal"),
          onSelect: (key) => {
            // The open tab leads from one of its screens back to its list.
            if (key !== activeTab.key || screen) go(key);
          },
        }}
      />
    );
    return (
      <main className="min-h-screen bg-bg-subtle">
        {skinArtBase ? <SkinPortalArt key={skinArtBase} base={skinArtBase} /> : null}
        {viewer.hasSeasons ? <SeasonLayer portalToken={token} /> : null}
        <header className="relative z-10 border-b border-border bg-surface">
          <div className="mx-auto w-full max-w-4xl px-4" onKeyDown={moveTabFocus}>
            <div className="flex min-h-12 items-center gap-x-3 py-2.5 max-sm:justify-between max-sm:pb-0 sm:min-h-14 sm:gap-x-4 sm:py-3">
              <EtherLogo className="w-20 shrink-0" />
              {phone ? null : tabStrip}
              <h1 className="min-w-0 text-sm font-medium text-fg sm:ms-auto">
                <button
                  type="button"
                  onClick={() => go("account")}
                  className="flex items-center gap-2 rounded-full text-end [overflow-wrap:anywhere] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-primary"
                >
                  <span className="min-w-0">{name}</span>
                  <span aria-hidden className="flex shrink-0">
                    <ConsoleAvatar name={name} size={28} />
                  </span>
                </button>
              </h1>
            </div>
            {phone ? <div className="flex min-h-11 py-2.5">{tabStrip}</div> : null}
          </div>
        </header>
        <div className="relative z-10 mx-auto w-full max-w-4xl px-4">
          <section
            role="tabpanel"
            aria-label={activeTab.label}
            className="space-y-4 py-4 sm:py-6 max-sm:[&_.px-5]:px-4 [&_label:has(>[role=switch])]:align-middle"
          >
            {message ? (
              <p role="status" className="text-sm text-fg">
                {message}
              </p>
            ) : null}
            {activeTab.key === "apps" ? (
              <div className="grid items-start gap-4 md:grid-cols-2 md:grid-rows-[auto_1fr]">
                <SettingsSection title={t("Approve a TV")}>
                  <div className="space-y-4 px-5 py-4">
                    {error ? (
                      <Alert variant="destructive" role="alert">
                        <AlertDescription>{error}</AlertDescription>
                      </Alert>
                    ) : null}
                    {approved ? (
                      <div role="status" className="space-y-5 text-center">
                        <div className="ether-approve text-primary" aria-hidden="true">
                          <span className="ether-approve-ring" />
                          <span className="ether-approve-burst">
                            {Array.from({ length: 8 }, (_, i) => (
                              <span
                                key={i}
                                style={{ ["--ether-burst" as string]: `${i * 45}deg` }}
                              />
                            ))}
                          </span>
                          <svg viewBox="0 0 160 160" className="ether-approve-pop h-40 w-40">
                            <circle
                              cx="80"
                              cy="80"
                              r="68"
                              className="ether-approve-glow fill-primary/15"
                            />
                            <path
                              d="M46 84 L72 110 L116 54"
                              className="ether-approve-check fill-none stroke-current"
                              strokeWidth="10"
                              strokeLinecap="round"
                              strokeLinejoin="round"
                            />
                          </svg>
                        </div>
                        <div className="space-y-2">
                          <h2 className="text-4xl font-semibold tracking-tight text-fg">
                            {t("Device approved")}
                          </h2>
                          {detail ? <p className="text-lg text-fg">{detail}</p> : null}
                        </div>
                        <Button
                          type="button"
                          variant="outline"
                          className="w-full"
                          onClick={() => {
                            submitted.current = "";
                            setApproved(null);
                            setCode("");
                          }}
                        >
                          {t("Approve another device")}
                        </Button>
                      </div>
                    ) : (
                      <form
                        className="space-y-2"
                        onSubmit={(e) => {
                          e.preventDefault();
                          void approve(code);
                        }}
                      >
                        <Label htmlFor="me-code" className="block">
                          {t("Enter the code shown on your TV")}
                        </Label>
                        <div className="flex flex-wrap gap-2">
                          <Input
                            ref={codeRef}
                            id="me-code"
                            value={code}
                            onChange={(e) => onCode(e.currentTarget.value)}
                            autoComplete="one-time-code"
                            autoCapitalize="characters"
                            spellCheck={false}
                            inputMode="text"
                            className="h-12 min-w-0 flex-[999_1_12rem] text-center font-mono text-xl tracking-[0.25em] uppercase"
                          />
                          <Button
                            type="submit"
                            className="h-12 flex-auto"
                            aria-label={t("Approve device")}
                            disabled={busy || code.length !== CODE_LENGTH}
                          >
                            {t("Approve")}
                          </Button>
                        </div>
                      </form>
                    )}
                  </div>
                </SettingsSection>
                <div className="min-w-0 md:col-start-2 md:row-span-2 md:row-start-1">
                  <ConnectApps base="/me" token={token} />
                </div>
                <WatchTogether key={`watch-together:${token}`} token={token} />
              </div>
            ) : activeTab.key === "account" ? (
              <Account
                key={token}
                token={token}
                viewer={viewer}
                open={screen}
                onRenamed={(title) => setViewer({ ...viewer, title })}
                onSignOut={signOut}
              />
            ) : (
              <>
                <ServerOwnerCard contact={ownerContact} />
                <ReportProblem token={token} />
              </>
            )}
          </section>
        </div>
      </main>
    );
  }

  return (
    <main className="grid min-h-screen grid-cols-[minmax(0,1fr)] place-items-center bg-bg-subtle p-4">
      {skinArtBase ? <SkinPortalArt key={skinArtBase} base={skinArtBase} /> : null}
      <div className="relative z-10 w-full max-w-2xl space-y-6">
        <Card className="mx-auto w-full max-w-md space-y-6 p-5 shadow-lg sm:p-7">
          <EtherLogo className="mx-auto w-40 max-w-full" />
          <div className="space-y-1 text-center">
            <h1 className="text-xl font-semibold text-fg">{heading}</h1>
            {subheading ? <p className="text-sm text-fg-muted">{subheading}</p> : null}
          </div>
          {error ? (
            <Alert variant="destructive" role="alert">
              <AlertDescription>{error}</AlertDescription>
            </Alert>
          ) : null}
          {message ? (
            <p role="status" className="text-sm text-fg">
              {message}
            </p>
          ) : null}
          {inviting && inviteUnavailable ? <ServerOwnerCard contact={ownerContact} /> : null}
          {inviting ? (
            <div className="space-y-4">
              {!inviteUnavailable ? (
                <Button
                  type="button"
                  className="w-full"
                  disabled={busy}
                  onClick={() => void redeemInvite()}
                >
                  {busy ? t("Accepting…") : t("Accept invite")}
                </Button>
              ) : null}
              <p className="text-center text-sm text-fg-muted">
                <button
                  type="button"
                  className="underline underline-offset-2 hover:text-fg max-md:inline-flex max-md:min-h-10 max-md:items-center max-md:px-2"
                  disabled={busy}
                  onClick={() => {
                    setInviteSecret("");
                    setError("");
                  }}
                >
                  {t("Already have an account? Sign in")}
                </button>
              </p>
            </div>
          ) : settingUp && viewer ? (
            methods === null ? (
              loadFailed ? (
                <LoadFailed onRetry={retryLoad} />
              ) : starting ? (
                <StartingNotice />
              ) : (
                <p role="status">{t("Loading…")}</p>
              )
            ) : !localOn && !plexOn ? (
              <ContactOwnerHint
                text={t("No sign-in method is available. Contact the server owner.")}
                contact={ownerContact}
              />
            ) : (
              <FirstPassword
                token={token}
                viewer={viewer}
                localOn={localOn}
                plexOn={plexOn}
                onDone={(text) => {
                  setViewer({ ...viewer, needsSignInSetup: false });
                  setMessage(text);
                }}
              />
            )
          ) : !token ? (
            methods == null ? (
              loadFailed ? (
                <LoadFailed onRetry={retryLoad} />
              ) : starting ? (
                <StartingNotice />
              ) : (
                <p role="status" className="text-center text-sm text-fg-muted">
                  {t("Loading…")}
                </p>
              )
            ) : !localOn && !plexOn ? (
              <ContactOwnerHint
                text={t("No sign-in method is available. Contact the server owner.")}
                contact={ownerContact}
              />
            ) : (
              <div className="space-y-5">
                {localOn && plexOn ? (
                  <Segmented
                    ariaLabel={t("Sign-in method")}
                    className="flex w-full [&>button]:min-w-0 [&>button]:flex-1"
                    value={method}
                    onChange={setMethod}
                    options={[
                      { value: "plex", label: t("Sign in with Plex") },
                      { value: "local", label: t("Username & password") },
                    ]}
                  />
                ) : null}
                {method === "local" && localOn ? (
                  <form className="space-y-4" onSubmit={(e) => void login(e)}>
                    <div className="space-y-2">
                      <Label htmlFor="me-username">{t("Username")}</Label>
                      <Input
                        id="me-username"
                        autoComplete="username"
                        value={username}
                        onChange={(e) => setUsername(e.currentTarget.value)}
                        required
                      />
                    </div>
                    <div className="space-y-2">
                      <Label htmlFor="me-password">{t("Password")}</Label>
                      <PasswordInput
                        id="me-password"
                        autoComplete="current-password"
                        value={password}
                        onChange={(e) => setPassword(e.currentTarget.value)}
                        required
                      />
                    </div>
                    <Button type="submit" className="w-full" disabled={busy}>
                      {t("Sign in")}
                    </Button>
                    <p className="text-center text-xs text-fg-muted">
                      {t("Use the same username and password as your Jellyfin or Emby apps.")}
                    </p>
                  </form>
                ) : null}
                {method === "plex" && plexOn ? (
                  <div className="space-y-3">
                    <Button
                      type="button"
                      className="w-full"
                      disabled={busy}
                      onClick={() => void plexSignIn()}
                    >
                      {t("Sign in with Plex")}
                    </Button>
                    <p className="text-center text-xs text-fg-muted">
                      {t("Use the Plex account this server is shared with.")}
                    </p>
                    {pinURL ? (
                      <p className="text-center text-sm">
                        <a href={pinURL} target="_blank" rel="noreferrer">
                          {t("Open Plex sign-in")}
                        </a>
                      </p>
                    ) : null}
                  </div>
                ) : null}
              </div>
            )
          ) : error ? (
            <Button type="button" variant="outline" onClick={() => window.location.reload()}>
              {t("Try again")}
            </Button>
          ) : viewerStarting ? (
            <StartingNotice />
          ) : (
            <p role="status">{t("Loading…")}</p>
          )}
          {token && !inviting && !settingUp ? (
            <Button variant="ghost" type="button" className="w-full" onClick={signOut}>
              {t("Sign out")}
            </Button>
          ) : null}
          {!inviting && (localOn || plexOn) && hasContact(ownerContact) ? (
            <div className="space-y-3 border-t border-border pt-5">
              <h2 className="text-sm font-semibold text-fg">{t("Server owner")}</h2>
              <ContactLinks contact={ownerContact} />
            </div>
          ) : null}
        </Card>
      </div>
    </main>
  );
}

/**
 * The first step after an invite is accepted: choose a username and password
 * (or link Plex) so the viewer can sign in again once this tab is closed.
 * A viewer who already has a password skips it.
 */
function FirstPassword({
  token,
  viewer,
  localOn,
  plexOn,
  onDone,
}: {
  token: string;
  viewer: Viewer;
  localOn: boolean;
  plexOn: boolean;
  onDone: (message: string) => void;
}) {
  const [username, setUsername] = useState(() => suggestUsername(viewer));
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [pinURL, setPinURL] = useState("");
  const cancelled = useRef(false);
  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
    };
  }, []);

  const tooShort = password !== "" && password.length < MIN_LOCAL_PASSWORD;
  const mismatch = confirm !== "" && confirm !== password;

  async function save(e: FormEvent) {
    e.preventDefault();
    if (password.length < MIN_LOCAL_PASSWORD) {
      setError(t("Password must be at least 12 characters."));
      return;
    }
    if (password !== confirm) {
      setError(t("Passwords do not match."));
      return;
    }
    setBusy(true);
    setError("");
    try {
      await request("/password", token, { username: username.trim(), password });
      onDone(
        t("All set. Next time, sign in with {username} and your password.", {
          username: username.trim(),
        }),
      );
    } catch {
      setError(t("That password could not be saved. Try a different username."));
    } finally {
      setBusy(false);
    }
  }

  async function linkPlex() {
    setBusy(true);
    setError("");
    const popup = window.open("", "_blank", "width=560,height=720");
    try {
      const pin = await request<{ handle: string; authUrl: string }>("/link/plex", token, {});
      if (cancelled.current) return;
      setPinURL(pin.authUrl);
      if (popup) {
        popup.opener = null;
        popup.location.href = pin.authUrl;
      }
      const deadline = Date.now() + 10 * 60 * 1000;
      while (!cancelled.current && Date.now() < deadline) {
        await new Promise((resolve) => setTimeout(resolve, 2000));
        if (cancelled.current) return;
        const result = await pollPlexLink((path, body) => request(path, token, body), pin.handle);
        if (result.done) {
          onDone(t("All set. Next time, choose Sign in with Plex."));
          return;
        }
      }
      if (!cancelled.current) setError(t("Sign-in timed out. Try again."));
    } catch {
      if (!cancelled.current) setError(t("The Plex account could not be linked."));
    } finally {
      popup?.close();
      if (!cancelled.current) {
        setBusy(false);
        setPinURL("");
      }
    }
  }

  return (
    <div className="space-y-5">
      {error ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      ) : null}
      {localOn ? (
        <form className="space-y-4" onSubmit={(e) => void save(e)}>
          <div className="space-y-2">
            <Label htmlFor="setup-username">{t("Username")}</Label>
            <Input
              id="setup-username"
              autoComplete="username"
              value={username}
              readOnly={Boolean(viewer.username)}
              onChange={(e) => setUsername(e.currentTarget.value)}
              required
            />
          </div>
          <div className="space-y-2">
            <Label htmlFor="setup-password">{t("New password")}</Label>
            <PasswordInput
              id="setup-password"
              autoComplete="new-password"
              aria-invalid={tooShort || undefined}
              value={password}
              onChange={(e) => setPassword(e.currentTarget.value)}
              autoFocus
              required
            />
            <p className={tooShort ? "text-xs text-danger" : "text-xs text-fg-muted"}>
              {t("Use at least 12 characters.")}
            </p>
          </div>
          <div className="space-y-2">
            <Label htmlFor="setup-confirm">{t("Confirm new password")}</Label>
            <PasswordInput
              id="setup-confirm"
              autoComplete="new-password"
              aria-invalid={mismatch || undefined}
              value={confirm}
              onChange={(e) => setConfirm(e.currentTarget.value)}
              required
            />
            {mismatch ? (
              <p role="alert" className="text-xs text-danger">
                {t("Passwords do not match.")}
              </p>
            ) : null}
          </div>
          <Button
            type="submit"
            className="w-full"
            disabled={busy || !username.trim() || tooShort || !password || password !== confirm}
          >
            {t("Save and continue")}
          </Button>
        </form>
      ) : null}
      {plexOn ? (
        <div className="space-y-3">
          {localOn ? (
            <p className="text-center text-xs uppercase tracking-wide text-fg-muted">{t("or")}</p>
          ) : null}
          <Button
            type="button"
            variant={localOn ? "outline" : undefined}
            className="w-full"
            disabled={busy}
            onClick={() => void linkPlex()}
          >
            {t("Use my Plex account instead")}
          </Button>
          {pinURL ? (
            <p className="text-center text-sm">
              <a href={pinURL} target="_blank" rel="noreferrer">
                {t("Open Plex sign-in")}
              </a>
            </p>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

/** The sign-in choices couldn't be loaded, and waiting won't change that. */
function LoadFailed({ onRetry }: { onRetry: () => void }) {
  return (
    <div className="space-y-4">
      <Alert variant="destructive" role="alert">
        <AlertDescription>{t("The request could not be completed. Try again.")}</AlertDescription>
      </Alert>
      <Button type="button" variant="outline" className="w-full" onClick={onRetry}>
        {t("Try again")}
      </Button>
    </div>
  );
}

/** Ether is still starting; the page asks again by itself. */
function StartingNotice() {
  return (
    <p role="status" className="flex flex-col items-center gap-2 text-center text-sm text-fg-muted">
      <Loader2 size={16} aria-hidden="true" className="shrink-0 animate-spin" />
      {t("Ether is starting. This page continues by itself in a moment.")}
    </p>
  );
}

/** A starting username from the viewer's name: lower case, letters and digits. */
function suggestUsername(viewer: Viewer): string {
  if (viewer.username) return viewer.username;
  return (viewer.title ?? "")
    .toLowerCase()
    .normalize("NFKD")
    .replace(/[^a-z0-9._-]+/g, "")
    .slice(0, 32);
}
