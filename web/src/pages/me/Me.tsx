import { ViewerContactForm } from "../../components/ViewerContactForm";
import { hasContact, parseViewerContact } from "../../lib/contact";
import { useAsync } from "../../lib/hooks";
import { pollPlexLink } from "./plex-link";
import { t } from "../../i18n";
import { SeasonLayer } from "../../components/SeasonLayer";
import { SkinPortalArt } from "../../components/SkinPortalArt";
import {
  useEffect,
  useRef,
  useState,
  type FormEvent,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import { ChevronDown, Loader2 } from "lucide-react";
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
import { SettingsRow } from "../../components/SettingsRow";
import type { Bootstrap } from "../../lib/types";
import { useRouteDocumentTitle } from "../../lib/document-title";
import { useVelaSkinTheme } from "../../lib/vela-skin-theme";
import { ConnectApps } from "./ConnectApps";
import { ReportProblem } from "./ReportProblem";
import { ProfileEditor } from "../viewers/ProfileEditor";
import { MyKids } from "./MyKids";
import { PortalTrakt } from "./PortalTrakt";
import { SeasonalThemes } from "./SeasonalThemes";
import { WatchTogether } from "./WatchTogether";
import SignInMethods, { MIN_LOCAL_PASSWORD } from "./SignInMethods";

const SESSION_KEY = "ether.viewerPortal";
/** Set while this tab shows a viewer's page that the server owner opened. */
const OWNER_VIEW_KEY = "ether.viewerPortal.ownerView";
/** The owner's console session (lib/api.ts), only read to open a viewer page. */
const ADMIN_SESSION_KEY = "ether-admin-session";
const CODE_LENGTH = 6;
const STARTUP_POLL_MS = 3000;

type OwnerView = { id: number; name: string };

function readOwnerView(): OwnerView | null {
  try {
    const view = JSON.parse(sessionStorage.getItem(OWNER_VIEW_KEY) ?? "null") as OwnerView | null;
    return view && typeof view.id === "number" ? view : null;
  } catch {
    return null;
  }
}

function adminSession(): string {
  try {
    return localStorage.getItem(ADMIN_SESSION_KEY) ?? "";
  } catch {
    return "";
  }
}

function ownerViewRequest(id: number, method: "POST" | "DELETE", body: unknown) {
  return fetch(`/ether/api/viewers/${id}/me-session`, {
    method,
    headers: {
      "Content-Type": "application/json",
      "X-Ether-Request": "1",
      "X-Ether-Admin-Token": adminSession(),
    },
    body: JSON.stringify(body),
  });
}

/** False while Ether is still starting or can't be reached. */
async function etherReady(): Promise<boolean> {
  try {
    const res = await fetch("/ether/api/startup-status", {
      cache: "no-store",
      headers: { Accept: "application/json" },
    });
    if (!res.ok) return false;
    const status = (await res.json()) as { ready?: boolean } | null;
    return status?.ready !== false;
  } catch {
    return false;
  }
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
type Viewer = {
  id: number;
  isOwner?: boolean;
  username?: string;
  title?: string;
  needsSignInSetup: boolean;
  hasSeasons?: boolean;
};
type Approval = { ok: boolean; device?: string; app?: string };

const APP_NAMES: Record<string, string> = {
  plex: "Plex",
  jellyfin: "Jellyfin",
  emby: "Emby",
  silo: "Silo",
  stremio: "Stremio",
};

class PortalError extends Error {
  code: string;
  constructor(
    code: string,
    message: string,
    readonly fields?: { field: string }[],
  ) {
    super(message);
    this.code = code;
  }
}

async function request<T>(
  path: string,
  token: string,
  body?: unknown,
  method?: "POST" | "PUT" | "DELETE",
  signal?: AbortSignal,
): Promise<T> {
  const res = await fetch(`/ether/api/me${path}`, {
    signal,
    method: method ?? (body === undefined ? "GET" : "POST"),
    headers: {
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
      ...(body === undefined ? {} : { "Content-Type": "application/json", "X-Ether-Request": "1" }),
    },
    ...(body === undefined ? {} : { body: JSON.stringify(body) }),
  });
  const text = await res.text();
  const data = text
    ? (JSON.parse(text) as { error?: { code?: string; fields?: { field: string }[] } })
    : {};
  if (!res.ok) {
    throw new PortalError(
      data.error?.code ?? "",
      failureMessage(res.status, data.error?.code),
      data.error?.fields,
    );
  }
  return (text ? JSON.parse(text) : undefined) as T;
}

function failureMessage(status: number, code: string | undefined): string {
  if (code === "invite_unavailable")
    return t(
      "This invite link has already been used or has expired. Ask the person who sent it for a new one.",
    );
  if (code === "used")
    return t(
      "This code has already been used to sign in a device. If the TV still isn't signed in, start again on the TV to get a new code.",
    );
  if (code === "expired")
    return t("That code has expired. Get a new one on your TV and try again.");
  if (code === "invalid")
    return t("That code isn't valid. Check the code on your TV and try again.");
  if (status === 429) return t("Too many tries. Wait a moment, then enter the code again.");
  if (status === 401) return t("Sign-in failed. Check your credentials.");
  return t("The request could not be completed. Try again.");
}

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
  const activeTab = tabs.find(({ key }) => location.pathname === `/me/${key}`) ?? tabs[0]!;
  const [asViewer] = useState(() => {
    const id = Number(new URLSearchParams(location.search).get("as"));
    return Number.isSafeInteger(id) && id > 0 ? id : 0;
  });
  const [tvFlow] = useState(() => Boolean(new URLSearchParams(location.search).get("code")));
  const [token, setToken] = useState(() =>
    asViewer ? "" : (sessionStorage.getItem(SESSION_KEY) ?? ""),
  );
  const [ownerView, setOwnerView] = useState<OwnerView | null>(() =>
    asViewer ? null : readOwnerView(),
  );
  const [opening, setOpening] = useState(asViewer > 0);
  const [starting, setStarting] = useState(false);
  const [viewerStarting, setViewerStarting] = useState(false);
  const [viewerAttempt, setViewerAttempt] = useState(0);
  const [editingProfile, setEditingProfile] = useState(false);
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

  // The server owner opened this viewer's page from the console (?as=<id>).
  useEffect(() => {
    if (!asViewer) return;
    const params = new URLSearchParams(location.search);
    params.delete("as");
    const search = params.toString();
    void navigate(
      { pathname: location.pathname, search: search ? `?${search}` : "" },
      { replace: true },
    );
    sessionStorage.removeItem(SESSION_KEY);
    sessionStorage.removeItem(OWNER_VIEW_KEY);
    if (!adminSession()) {
      setOpening(false);
      setError(t("Sign in to the console first, then open the viewer page again."));
      return;
    }
    let stop = false;
    ownerViewRequest(asViewer, "POST", {})
      .then(async (res) => {
        if (!res.ok) throw new Error(String(res.status));
        return (await res.json()) as { token: string; name?: string };
      })
      .then((result) => {
        if (stop) return;
        const view = { id: asViewer, name: result.name ?? "" };
        sessionStorage.setItem(SESSION_KEY, result.token);
        sessionStorage.setItem(OWNER_VIEW_KEY, JSON.stringify(view));
        setOwnerView(view);
        setToken(result.token);
      })
      .catch(() => {
        if (!stop) setError(t("The viewer page couldn't be opened. Try again from the console."));
      })
      .finally(() => {
        if (!stop) setOpening(false);
      });
    return () => {
      stop = true;
    };
    // Runs once: the ?as parameter is read when the page opens.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // While Ether starts, bootstrap fails or is not ready yet: wait and ask
  // again instead of saying there is no way to sign in.
  useEffect(() => {
    let stop = false;
    let timer: number | undefined;
    async function load() {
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
      if (!boot || (offered.length === 0 && !(await etherReady()))) {
        if (stop) return;
        setStarting(true);
        timer = window.setTimeout(() => void load(), STARTUP_POLL_MS);
        return;
      }
      if (stop) return;
      setStarting(false);
      setMethods(offered);
      setMethod(offered.includes("plex") ? "plex" : "local");
    }
    void load();
    return () => {
      stop = true;
      window.clearTimeout(timer);
    };
  }, []);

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
          sessionStorage.removeItem(OWNER_VIEW_KEY);
          setToken("");
          setError(
            ownerView
              ? t("This viewer page session has ended. Open it again from the console.")
              : t("Your session has expired. Sign in again."),
          );
          setOwnerView(null);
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
    // ownerView only picks the message; a new token or attempt reloads.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [token, viewerAttempt]);

  useEffect(() => {
    if (viewer && !approved) codeRef.current?.focus();
  }, [viewer, approved]);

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
    } catch {
      if (!cancelled.current) setError(t("Sign-in failed. Try again."));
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
  // The password is the viewer's to choose, so the owner's view skips that step.
  const settingUp = !inviting && !ownerView && Boolean(token && viewer?.needsSignInSetup);
  const signedIn = !inviting && !settingUp && Boolean(token && viewer);
  const detail = approved ? approvalDetail(approved.device ?? "", approved.app ?? "") : "";
  const heading = inviting
    ? inviteUnavailable
      ? t("Invite link")
      : t("You're invited")
    : settingUp
      ? t("Choose your password")
      : tvFlow
        ? t("Approve a TV")
        : t("Sign in to Ether");
  const subheading = inviting
    ? inviteUnavailable
      ? ""
      : t("You were invited to watch on this server. Accept to create your account.")
    : settingUp
      ? t("You'll use it to sign in here and in the Jellyfin and Emby apps.")
      : tvFlow
        ? t("Sign in, then enter the code shown on your TV.")
        : t("Your viewer page: settings, devices and watch history.");
  const pageTitle = inviting || settingUp || tvFlow ? heading : t("Sign in");

  function closeOwnerView() {
    signOut();
    setMessage(t("Viewer page closed. You can close this tab."));
  }

  function signOut() {
    if (ownerView) {
      // End the owner's session on the server too; it would end by itself soon.
      void ownerViewRequest(ownerView.id, "DELETE", { token }).catch(() => undefined);
      sessionStorage.removeItem(OWNER_VIEW_KEY);
      setOwnerView(null);
    }
    sessionStorage.removeItem(SESSION_KEY);
    setToken("");
    setEditingProfile(false);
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
    return (
      <main className="min-h-screen bg-bg-subtle px-4 py-6 sm:py-10">
        {skinArtBase ? <SkinPortalArt key={skinArtBase} base={skinArtBase} /> : null}
        {viewer.hasSeasons ? <SeasonLayer portalToken={token} /> : null}
        <div className="relative z-10 mx-auto w-full max-w-2xl">
          {ownerView ? (
            <OwnerViewBar
              name={viewer.title || viewer.username || ownerView.name}
              onClose={closeOwnerView}
            />
          ) : null}
          <header className="rounded-t-xl border border-border bg-surface px-4 pt-4 sm:px-5">
            <div className="mb-2 flex items-center justify-between gap-3">
              <div className="min-w-0 space-y-2">
                <EtherLogo className="w-20" />
                <h1 className="break-words text-xl font-semibold text-fg sm:text-2xl">
                  {viewer.title || viewer.username || t("Account")}
                </h1>
              </div>
              <Button variant="outline" type="button" className="shrink-0" onClick={signOut}>
                {t("Sign out")}
              </Button>
            </div>
            <div className="flex min-h-11 py-2.5 sm:py-3" onKeyDown={moveTabFocus}>
              <HeaderTabs
                set={{
                  tabs,
                  active: activeTab.key,
                  ariaLabel: t("Viewer portal"),
                  onSelect: (key) => {
                    if (key === activeTab.key) return;
                    void navigate({
                      pathname: `/me/${key}`,
                      search: location.search,
                    });
                  },
                }}
              />
            </div>
          </header>
          <section role="tabpanel" aria-label={activeTab.label} className="space-y-4 py-4">
            {message ? (
              <p role="status" className="text-sm text-fg">
                {message}
              </p>
            ) : null}
            {activeTab.key === "apps" ? (
              <>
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
                        className="space-y-4"
                        onSubmit={(e) => {
                          e.preventDefault();
                          void approve(code);
                        }}
                      >
                        <div className="space-y-2">
                          <Label htmlFor="me-code">{t("Enter the code shown on your TV")}</Label>
                          <Input
                            ref={codeRef}
                            id="me-code"
                            value={code}
                            onChange={(e) => onCode(e.currentTarget.value)}
                            autoComplete="one-time-code"
                            autoCapitalize="characters"
                            spellCheck={false}
                            inputMode="text"
                            aria-label={t("Enter the code shown on your TV")}
                            className="h-16 text-center font-mono text-3xl tracking-[0.3em] uppercase"
                          />
                        </div>
                        <Button
                          type="submit"
                          className="w-full"
                          disabled={busy || code.length !== CODE_LENGTH}
                        >
                          {t("Approve device")}
                        </Button>
                      </form>
                    )}
                  </div>
                </SettingsSection>
                <ConnectApps base="/me" token={token} />
                <WatchTogether key={`watch-together:${token}`} token={token} />
              </>
            ) : activeTab.key === "account" ? (
              <>
                <SettingsSection>
                  <SettingsRow
                    className="max-sm:flex-row max-sm:items-center"
                    title={<h2 className="font-semibold">{t("Profile")}</h2>}
                    description={viewer.title || viewer.username || undefined}
                    control={
                      <Button
                        variant="outline"
                        type="button"
                        onClick={() => setEditingProfile(true)}
                      >
                        {t("Edit profile")}
                      </Button>
                    }
                  />
                </SettingsSection>
                <PortalDisclosure title={t("Sign-in methods")}>
                  <SignInMethods base="/me" token={token} grouped />
                </PortalDisclosure>
                {!viewer.isOwner ? <YourContactInfo key={token} token={token} /> : null}
                <MyKids token={token} />
                <PortalTrakt token={token} />
                {viewer.hasSeasons ? <SeasonalThemes token={token} /> : null}
              </>
            ) : (
              <SettingsSection title={hasContact(ownerContact) ? t("Server owner") : t("Help")}>
                {hasContact(ownerContact) ? (
                  <div className="px-5 py-4">
                    <ContactLinks contact={ownerContact} />
                  </div>
                ) : null}
                <ReportProblem token={token} asRow />
              </SettingsSection>
            )}
          </section>
        </div>
        {editingProfile ? (
          <ProfileEditor
            name={viewer.title || viewer.username || ""}
            path="/me/profile"
            token={token}
            onClose={() => setEditingProfile(false)}
            onSaved={(name) => setViewer({ ...viewer, title: name })}
          />
        ) : null}
      </main>
    );
  }

  return (
    <main className="grid min-h-screen place-items-center bg-bg-subtle p-4">
      {skinArtBase ? <SkinPortalArt key={skinArtBase} base={skinArtBase} /> : null}
      <div className="relative z-10 w-full max-w-2xl space-y-6">
        {ownerView && token ? (
          <OwnerViewBar
            name={viewer?.title || viewer?.username || ownerView.name}
            onClose={closeOwnerView}
          />
        ) : null}
        <Card className="mx-auto w-full max-w-md space-y-6 p-5 shadow-lg sm:p-7">
          <EtherLogo className="mx-auto w-40" />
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
              starting ? (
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
          ) : opening ? (
            <p role="status" className="text-center text-sm text-fg-muted">
              {t("Loading…")}
            </p>
          ) : !token ? (
            methods == null ? (
              starting ? (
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
          {!inviting && !signedIn && (localOn || plexOn) ? (
            <ServerOwnerCard contact={ownerContact} />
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

/** Ether is still starting; the page asks again by itself. */
function StartingNotice() {
  return (
    <p
      role="status"
      className="flex items-center justify-center gap-2 text-center text-sm text-fg-muted"
    >
      <Loader2 size={16} aria-hidden="true" className="shrink-0 animate-spin" />
      {t("Ether is starting. This page continues by itself in a moment.")}
    </p>
  );
}

/** Shown while the server owner looks at a viewer's page as that viewer. */
function OwnerViewBar({ name, onClose }: { name: string; onClose: () => void }) {
  return (
    <div
      role="status"
      className="mb-3 flex flex-wrap items-center justify-between gap-x-3 gap-y-1 rounded-lg border border-warning bg-warning-subtle px-4 py-2 text-sm text-fg"
    >
      <span>
        {t("You're viewing {name}'s viewer page as the server owner. Changes apply to them.", {
          name,
        })}
      </span>
      <button
        type="button"
        className="font-medium underline underline-offset-2 hover:text-fg max-md:inline-flex max-md:min-h-10 max-md:items-center"
        onClick={onClose}
      >
        {t("Close")}
      </button>
    </div>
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

function PortalDisclosure({ title, children }: { title: string; children: ReactNode }) {
  return (
    <details className="group/disclosure rounded-xl border border-border bg-surface">
      <summary className="flex cursor-pointer list-none items-center justify-between gap-3 rounded-xl px-5 py-4 text-fg hover:bg-bg-subtle focus-visible:outline-2 focus-visible:outline-primary">
        <h2 className="text-sm font-semibold">{title}</h2>
        <ChevronDown
          size={16}
          aria-hidden="true"
          className="shrink-0 text-fg-muted group-open/disclosure:rotate-180"
        />
      </summary>
      <div className="border-t border-border">{children}</div>
    </details>
  );
}

function YourContactInfo({ token }: { token: string }) {
  const contact = useAsync(
    async (signal) =>
      parseViewerContact(await request("/contact-info", token, undefined, undefined, signal)),
    [token],
  );
  return (
    <PortalDisclosure title={t("Your contact info")}>
      <div className="px-5 py-4">
        {contact.loading ? (
          <p role="status" className="text-sm text-fg-muted">
            {t("Loading…")}
          </p>
        ) : contact.error || !contact.data ? (
          <div className="space-y-2">
            <p role="alert" className="text-sm text-danger">
              {t("The request could not be completed. Try again.")}
            </p>
            <Button variant="secondary" onClick={() => void contact.reload()}>
              {t("Try again")}
            </Button>
          </div>
        ) : (
          <ViewerContactForm
            initial={contact.data}
            save={async (value) =>
              parseViewerContact(await request("/contact-info", token, value, "PUT"))
            }
          />
        )}
      </div>
    </PortalDisclosure>
  );
}
