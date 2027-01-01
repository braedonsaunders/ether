import { pollPlexLink } from "./plex-link";
import { t } from "../../i18n";
import { formatDateTime } from "../../lib/format";
import { useCallback, useEffect, useRef, useState, type ReactNode, type FormEvent } from "react";
import {
  Alert,
  AlertDescription,
  Button,
  EmptyState,
  Input,
  SettingsSection,
} from "@braedonsaunders/appkit-ui";
import { ChevronRight, KeyRound, MonitorSmartphone } from "lucide-react";
import { Drawer } from "../../components/Drawer";
import { LoadingRows } from "../../components/feedback";
import { PasswordInput } from "../../components/fields";
import { PlexMark } from "../../components/integration-brands";
import { SettingsRow } from "../../components/SettingsRow";
import { AccountRow } from "./AccountRow";

export const MIN_LOCAL_PASSWORD = 12;

type Method = { id: number; provider: string; display: string };
type Device = {
  /** Empty for a device that signs in through Plex: Ether cannot sign it out. */
  hash: string;
  deviceId?: string;
  surface: string;
  client: string;
  product: string;
  version: string;
  lastUsed: string | number;
};

function providerLabel(provider: string): string {
  switch (provider.toLowerCase()) {
    case "plex":
      return t("Plex");
    case "local":
      return t("Username & password");
    case "invite":
      return t("Joined with an invite link");
    default:
      return provider;
  }
}

function surfaceLabel(surface: string): string {
  return surface === "plex" ? t("Plex") : surface;
}

function deviceName(device: Device): string {
  return device.client || device.product || device.surface || t("Device");
}

function lastUsedLabel(value: string | number): string {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "";
  return t("Last used {when}", { when: formatDateTime(date) });
}

const requestFailed = () => t("The request could not be completed. Try again.");

/** How one person signs in and where they are signed in, shared by every screen showing a part. */
export function useSignIn(base: string, token: string) {
  const [methods, setMethods] = useState<Method[]>([]);
  const [devices, setDevices] = useState<Device[]>([]);
  const [hasPassword, setHasPassword] = useState(false);
  const [loaded, setLoaded] = useState(false);
  const [loadError, setLoadError] = useState("");
  const [linking, setLinking] = useState(false);
  const [linkError, setLinkError] = useState("");
  const [linked, setLinked] = useState(false);
  const [pinURL, setPinURL] = useState("");
  const cancelled = useRef(false);
  useEffect(() => {
    cancelled.current = false;
    return () => {
      cancelled.current = true;
    };
  }, []);

  const call = useCallback(
    async <T,>(path: string, body?: unknown): Promise<T> => {
      const res = await fetch(`/ether/api${base}${path}`, {
        method: body === undefined ? "GET" : "POST",
        headers: {
          ...(token ? { Authorization: `Bearer ${token}` } : {}),
          ...(body === undefined
            ? {}
            : { "Content-Type": "application/json", "X-Ether-Request": "1" }),
        },
        ...(body === undefined ? {} : { body: JSON.stringify(body) }),
      });
      if (!res.ok) throw new Error(requestFailed());
      return res.json() as Promise<T>;
    },
    [base, token],
  );
  const load = useCallback(async () => {
    const [a, b] = await Promise.all([
      call<{ identities: Method[]; hasPassword?: boolean }>("/identities"),
      call<{ devices: Device[] }>("/devices"),
    ]);
    setMethods(a.identities ?? []);
    setHasPassword(a.hasPassword ?? false);
    setDevices(b.devices ?? []);
    setLoadError("");
  }, [call]);
  useEffect(() => {
    let stale = false;
    load()
      .catch(() => {
        if (!stale) setLoadError(t("Sign-in methods and devices could not be loaded."));
      })
      .finally(() => {
        if (!stale) setLoaded(true);
      });
    return () => {
      stale = true;
    };
  }, [load]);

  const savePassword = async (username: string, password: string, currentPassword: string) => {
    await call("/password", {
      username,
      password,
      ...(hasPassword ? { currentPassword } : {}),
    });
    await load();
  };
  const revoke = async (hash: string) => {
    await call("/devices/revoke", { hash });
    await load();
  };
  // Runs on while the person looks at another screen of their account.
  const linkPlex = async () => {
    setLinking(true);
    setLinkError("");
    setLinked(false);
    const popup = window.open("", "_blank", "width=560,height=720");
    try {
      const pin = await call<{ handle: string; authUrl: string }>("/link/plex", {});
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
        const result = await pollPlexLink(call, pin.handle);
        if (result.done) {
          await load();
          setLinked(true);
          return;
        }
      }
      if (!cancelled.current) setLinkError(t("Sign-in timed out. Try again."));
    } catch {
      if (!cancelled.current) setLinkError(t("The Plex account could not be linked."));
    } finally {
      popup?.close();
      if (!cancelled.current) {
        setPinURL("");
        setLinking(false);
      }
    }
  };

  return {
    methods,
    devices,
    hasPassword,
    localName: methods.find((m) => m.provider === "local")?.display ?? "",
    loaded,
    loadError,
    savePassword,
    revoke,
    plex: { link: linkPlex, linking, linked, error: linkError, pinURL },
  };
}

export type SignIn = ReturnType<typeof useSignIn>;

function LoadFailed({ signIn }: { signIn: SignIn }) {
  return signIn.loadError ? (
    <Alert variant="destructive" role="alert">
      <AlertDescription>{signIn.loadError}</AlertDescription>
    </Alert>
  ) : null;
}

/** Somebody who only signs in with Plex has none yet. */
export const passwordTitle = ({ loaded, loadError, hasPassword }: SignIn) =>
  loaded && !loadError && !hasPassword ? t("Set password") : t("Change password");

/** Changes the password, or sets the first one for somebody who only signs in with Plex. */
export function PasswordForm({ signIn }: { signIn: SignIn }) {
  const { hasPassword, localName, loaded, loadError } = signIn;
  const title = passwordTitle(signIn);
  const [username, setUsername] = useState("");
  const [currentPassword, setCurrentPassword] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [busy, setBusy] = useState(false);
  const tooShort = password !== "" && password.length < MIN_LOCAL_PASSWORD;

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (password.length < MIN_LOCAL_PASSWORD) {
      setError(t("Password must be at least 12 characters."));
      return;
    }
    setBusy(true);
    setError("");
    setMessage("");
    try {
      await signIn.savePassword(localName || username.trim(), password, currentPassword);
      setCurrentPassword("");
      setPassword("");
      setMessage(t("Password saved."));
    } catch {
      setError(requestFailed());
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <LoadFailed signIn={signIn} />
      {error ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      ) : null}
      {message ? (
        <Alert role="status">
          <AlertDescription>{message}</AlertDescription>
        </Alert>
      ) : null}
      <form onSubmit={(e) => void submit(e)}>
        <SettingsSection
          title={title}
          description={
            localName ||
            t("Choose a username and password to sign in here and in the Jellyfin and Emby apps.")
          }
          footer={
            <Button
              type="submit"
              disabled={
                !loaded ||
                Boolean(loadError) ||
                busy ||
                tooShort ||
                (hasPassword && !currentPassword)
              }
            >
              {title}
            </Button>
          }
        >
          {localName ? (
            // Tells a password manager which saved sign-in this belongs to.
            <input type="hidden" autoComplete="username" value={localName} />
          ) : (
            <SettingsRow stacked title={t("Username")}>
              <Input
                aria-label={t("Username")}
                value={username}
                onChange={(e) => setUsername(e.currentTarget.value)}
                autoComplete="username"
                required
              />
            </SettingsRow>
          )}
          {hasPassword ? (
            <SettingsRow stacked title={t("Current password")}>
              <PasswordInput
                aria-label={t("Current password")}
                value={currentPassword}
                onChange={(e) => setCurrentPassword(e.currentTarget.value)}
                autoComplete="current-password"
                required
              />
            </SettingsRow>
          ) : null}
          <SettingsRow
            stacked
            title={t("New password")}
            description={t("Use at least 12 characters.")}
          >
            <PasswordInput
              aria-label={t("New password")}
              aria-invalid={tooShort || undefined}
              minLength={MIN_LOCAL_PASSWORD}
              value={password}
              onChange={(e) => setPassword(e.currentTarget.value)}
              autoComplete="new-password"
              required
            />
            {tooShort ? (
              <p className="mt-1 text-xs text-danger" role="alert">
                {t("Password must be at least 12 characters.")}
              </p>
            ) : null}
          </SettingsRow>
        </SettingsSection>
      </form>
    </>
  );
}

/** Plex and any other way to sign in besides the password. */
export function ConnectedSignIns({ signIn }: { signIn: SignIn }) {
  const { methods, plex, loaded, loadError } = signIn;
  const account = methods.find((m) => m.provider === "plex");
  const others = methods.filter((m) => !["plex", "local", "invite"].includes(m.provider));
  return (
    <>
      <AccountRow
        mark={<PlexMark />}
        name={t("Plex")}
        detail={
          account ? account.display || t("Connected") : loaded ? t("Not connected") : t("Loading…")
        }
        action={
          account || !loaded || loadError ? null : (
            <Button
              variant="outline"
              type="button"
              aria-label={t("Connect {app}", { app: "Plex" })}
              disabled={plex.linking}
              onClick={() => void plex.link()}
            >
              {t("Connect")}
            </Button>
          )
        }
      >
        {plex.pinURL ? (
          <a href={plex.pinURL} target="_blank" rel="noreferrer" className="text-sm text-primary">
            {t("Open Plex sign-in")}
          </a>
        ) : null}
        {plex.linked ? (
          <p role="status" className="text-sm text-fg-muted">
            {t("Plex account linked.")}
          </p>
        ) : null}
        {plex.error || loadError ? (
          <p role="alert" className="text-sm text-danger">
            {plex.error || loadError}
          </p>
        ) : null}
      </AccountRow>
      {others.map((method) => (
        <AccountRow
          key={method.id}
          name={providerLabel(method.provider)}
          detail={method.display || t("Connected")}
        />
      ))}
    </>
  );
}

/** Where this person is signed in; one opens to sign it out. */
export function SignedInDevices({ signIn }: { signIn: SignIn }) {
  const { devices, loaded } = signIn;
  const [selected, setSelected] = useState<Device | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const lastUsed = selected ? lastUsedLabel(selected.lastUsed) : "";

  async function revoke(hash: string) {
    setBusy(true);
    setError("");
    try {
      await signIn.revoke(hash);
      setSelected(null);
    } catch {
      setError(requestFailed());
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <SettingsSection title={t("Devices")}>
        {!loaded ? (
          <div className="px-5 py-4">
            <LoadingRows rows={2} />
          </div>
        ) : devices.length ? (
          devices.map((device) => {
            const name = deviceName(device);
            const used = lastUsedLabel(device.lastUsed);
            const app = surfaceLabel(device.surface);
            const detail = [app && app !== name ? app : "", used].filter(Boolean).join(" · ");
            return (
              <button
                key={device.hash || `${device.surface}:${device.deviceId}`}
                type="button"
                className="flex w-full min-w-0 items-center justify-between gap-4 px-5 py-4 text-left transition-colors hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-primary"
                onClick={() => {
                  setError("");
                  setSelected(device);
                }}
              >
                <span className="min-w-0 space-y-0.5">
                  <span className="block text-sm font-medium text-fg">{name}</span>
                  {detail ? <span className="block text-sm text-fg-muted">{detail}</span> : null}
                </span>
                <ChevronRight size={16} aria-hidden="true" className="shrink-0 text-fg-subtle" />
              </button>
            );
          })
        ) : (
          <p className="flex items-center gap-2 px-5 py-4 text-sm text-fg-muted">
            <MonitorSmartphone size={16} />
            {t("No devices.")}
          </p>
        )}
      </SettingsSection>
      <Drawer
        open={Boolean(selected)}
        onClose={() => {
          if (!busy) setSelected(null);
        }}
        title={selected ? deviceName(selected) : ""}
        size="md"
        footer={
          selected ? (
            <>
              <Button
                variant="outline"
                type="button"
                disabled={busy}
                onClick={() => setSelected(null)}
              >
                {t("Cancel")}
              </Button>
              {selected.hash ? (
                <Button
                  variant="destructive"
                  type="button"
                  disabled={busy}
                  onClick={() => void revoke(selected.hash)}
                >
                  {t("Revoke")}
                </Button>
              ) : null}
            </>
          ) : undefined
        }
      >
        {selected ? (
          <div className="space-y-4">
            <dl className="space-y-2 text-sm">
              {selected.surface ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("App")}</dt>
                  <dd className="font-medium text-fg">{surfaceLabel(selected.surface)}</dd>
                </div>
              ) : null}
              {selected.product &&
              selected.product !== deviceName(selected) &&
              selected.product !== selected.surface ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("Device")}</dt>
                  <dd className="font-medium text-fg">{selected.product}</dd>
                </div>
              ) : null}
              {selected.version ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("Version")}</dt>
                  <dd className="font-medium text-fg">{selected.version}</dd>
                </div>
              ) : null}
              {lastUsed ? (
                <div className="flex items-baseline justify-between gap-4">
                  <dt className="text-fg-muted">{t("Last used")}</dt>
                  <dd className="font-medium text-fg">{lastUsed}</dd>
                </div>
              ) : null}
            </dl>
            <p className="text-sm text-fg-muted">
              {selected.hash
                ? t("Revoking this device signs it out. It will need to sign in again.")
                : t(
                    "This device signs in through Plex. To sign it out, remove it from the authorized devices of the Plex account.",
                  )}
            </p>
            {error ? (
              <Alert variant="destructive" role="alert">
                <AlertDescription>{error}</AlertDescription>
              </Alert>
            ) : null}
          </div>
        ) : null}
      </Drawer>
    </>
  );
}

/** One viewer's sign-in and devices in the owner's console. */
export default function SignInMethods({
  base,
  token,
  self = false,
  beforeDevices,
  quickConnect,
}: {
  base: string;
  token: string;
  /** True when showing the owner's own account rather than another viewer. */
  self?: boolean;
  beforeDevices?: ReactNode;
  quickConnect?: ReactNode;
}) {
  const signIn = useSignIn(base, token);
  // An accepted invite is how the account was made, not a way to sign in:
  // it is listed once however many were used.
  const shown = signIn.methods.filter(
    (m, index) =>
      m.provider !== "invite" ||
      signIn.methods.findIndex((other) => other.provider === "invite") === index,
  );
  return (
    <div className="space-y-6">
      <LoadFailed signIn={signIn} />
      <SettingsSection
        title={t("Sign-in methods")}
        description={
          self
            ? t("Accounts that can sign in as you.")
            : t("Accounts that can sign in as this viewer.")
        }
      >
        {!signIn.loaded ? (
          <div className="px-5 py-4">
            <LoadingRows rows={2} />
          </div>
        ) : shown.length ? (
          shown.map((method) =>
            method.provider === "invite" ? (
              <SettingsRow key={method.id} title={providerLabel(method.provider)} />
            ) : (
              <SettingsRow
                key={method.id}
                title={method.display || providerLabel(method.provider)}
                description={method.display ? providerLabel(method.provider) : undefined}
              />
            ),
          )
        ) : (
          <div className="px-5 py-6">
            <EmptyState icon={<KeyRound />} title={t("No sign-in method yet")} />
          </div>
        )}
      </SettingsSection>
      {quickConnect}
      {beforeDevices}
      <SignedInDevices signIn={signIn} />
    </div>
  );
}
