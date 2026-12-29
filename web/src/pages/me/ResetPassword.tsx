import { useCallback, useEffect, useState, type FormEvent } from "react";
import { Alert, AlertDescription, Button, Input, Label } from "@braedonsaunders/appkit-ui";
import { PasswordInput } from "../../components/fields";
import { t } from "../../i18n";
import { PortalError, request } from "./portal-request";
import { MIN_LOCAL_PASSWORD } from "./SignInMethods";

/** A new password, typed twice. */
export function NewPasswordFields({
  password,
  confirm,
  onPassword,
  onConfirm,
}: {
  password: string;
  confirm: string;
  onPassword: (value: string) => void;
  onConfirm: (value: string) => void;
}) {
  const tooShort = password !== "" && password.length < MIN_LOCAL_PASSWORD;
  const mismatch = confirm !== "" && confirm !== password;
  return (
    <>
      <div className="space-y-2">
        <Label htmlFor="setup-password">{t("New password")}</Label>
        <PasswordInput
          id="setup-password"
          autoComplete="new-password"
          aria-invalid={tooShort || undefined}
          value={password}
          onChange={(e) => onPassword(e.currentTarget.value)}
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
          onChange={(e) => onConfirm(e.currentTarget.value)}
          required
        />
        {mismatch ? (
          <p role="alert" className="text-xs text-danger">
            {t("Passwords do not match.")}
          </p>
        ) : null}
      </div>
    </>
  );
}

/** A reset link from the server owner: choose a new password without the old one. */
export function ResetPassword({
  secret,
  onSignIn,
  onDone,
}: {
  secret: string;
  onSignIn: () => void;
  onDone: (username: string, session: string) => void;
}) {
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [confirm, setConfirm] = useState("");
  const [error, setError] = useState("");
  const [unavailable, setUnavailable] = useState(false);
  const [busy, setBusy] = useState(false);
  const [attempt, setAttempt] = useState(0);

  const failed = useCallback((err: unknown) => {
    const code = err instanceof PortalError ? err.code : "";
    setUnavailable(code === "reset_unavailable");
    setError(
      code === "reset_unavailable" && err instanceof PortalError
        ? err.message
        : code === "rate_limit"
          ? t("Too many tries. Wait a moment, then try again.")
          : t("The request could not be completed. Try again."),
    );
  }, []);

  useEffect(() => {
    let stop = false;
    setError("");
    request<{ username: string }>("/password/reset", "", { secret })
      .then((result) => {
        if (!stop) setUsername(result.username);
      })
      .catch((err: unknown) => {
        if (!stop) failed(err);
      });
    return () => {
      stop = true;
    };
  }, [secret, attempt, failed]);

  async function save(e: FormEvent) {
    e.preventDefault();
    if (password.length < MIN_LOCAL_PASSWORD || password !== confirm) return;
    setBusy(true);
    setError("");
    try {
      const result = await request<{ username: string; token?: string }>("/password/reset", "", {
        secret,
        password,
      });
      onDone(result.username, result.token ?? "");
    } catch (err) {
      failed(err);
      setBusy(false);
    }
  }

  return (
    <div className="space-y-5">
      {error ? (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      ) : null}
      {unavailable ? null : username ? (
        <form className="space-y-4" onSubmit={(e) => void save(e)}>
          <div className="space-y-2">
            <Label htmlFor="reset-username">{t("Username")}</Label>
            <Input id="reset-username" autoComplete="username" value={username} readOnly />
          </div>
          <NewPasswordFields
            password={password}
            confirm={confirm}
            onPassword={setPassword}
            onConfirm={setConfirm}
          />
          <Button
            type="submit"
            className="w-full"
            disabled={busy || password.length < MIN_LOCAL_PASSWORD || password !== confirm}
          >
            {t("Save and continue")}
          </Button>
        </form>
      ) : error ? (
        <Button
          type="button"
          variant="outline"
          className="w-full"
          onClick={() => setAttempt((n) => n + 1)}
        >
          {t("Try again")}
        </Button>
      ) : (
        <p role="status" className="text-center text-sm text-fg-muted">
          {t("Loading…")}
        </p>
      )}
      <p className="text-center text-sm text-fg-muted">
        <button
          type="button"
          className="underline underline-offset-2 hover:text-fg max-md:inline-flex max-md:min-h-10 max-md:items-center max-md:px-2"
          disabled={busy}
          onClick={onSignIn}
        >
          {t("Sign in")}
        </button>
      </p>
    </div>
  );
}
