import { Button, Input } from "@braedonsaunders/appkit-ui";
import { useRef, useState } from "react";
import { Drawer } from "../../components/Drawer";
import { Field, PasswordInput, TestButton, type TestState } from "../../components/fields";
import { t } from "../../i18n";
import { ApiError, errorMessage } from "../../lib/api";
import {
  localFoldersApi,
  type FolderAddressInput,
  type FolderAddressTest,
  type LocalFolderRoot,
} from "./localFoldersApi";

/** Why the address can't be used, in words of the server's answer. */
function testReason({ reason }: FolderAddressTest): string {
  switch (reason) {
    case "login":
      return t("The service refused the login.");
    case "not_found":
      return t("The service doesn't have this file there.");
    case "different":
      return t("The service has another file there.");
    case "no_ranges":
      return t("The service only sends whole files, so Ether can't jump in them.");
    case "open_login":
      return t("A login needs https outside your home network.");
    case "not_allowed":
      return t("Ether doesn't open addresses like this one.");
    case "no_film":
      return t("There is no film in this folder to compare yet.");
    case "folder":
      return t("The folder on this server didn't answer.");
    case "changed":
      return t("The saved address changed in the meantime. Try again.");
    case "no_answer":
      return t("The service didn't answer.");
    default:
      return t("The service answered with an error.");
  }
}

/** What the test asked for, and where the address must lead if that is the reason. */
function testDetail(result: FolderAddressTest): string {
  const { ok, reason, folder, inside, url } = result;
  const misses = !ok && folder && (reason === "not_found" || reason === "different");
  return [
    ok ? t("The same file as in the folder.") : testReason(result),
    misses && inside
      ? t(
          "The address must lead to the top folder of the drive. On this server, {folder} only shows its folder {inside}.",
          { folder, inside },
        )
      : undefined,
    misses && !inside
      ? t(
          "The address must lead to the top folder of the drive. On this server that is {folder}.",
          {
            folder,
          },
        )
      : undefined,
    url ? t("Asked for: {url}", { url }) : undefined,
  ]
    .filter(Boolean)
    .join(" ");
}

function addressError(error: unknown): string {
  switch (error instanceof ApiError ? error.code : "") {
    case "folder_address_invalid":
      return t("Enter a web address that starts with http:// or https://.");
    case "folder_address_login":
      return t(
        "Enter the login in the Username and Password fields, not in the address. Write an @ in the address as %40.",
      );
    case "folder_address_open_login":
      return t("A login needs https outside your home network.");
    case "folder_address_changed":
      return t("The saved address changed in the meantime. Try again.");
    case "folder_address_busy":
      return t("This address is still being tested. Try again in a moment.");
    default:
      return errorMessage(error);
  }
}

/** The web address of the service behind a mounted folder. */
export function FolderAddressDrawer({
  root,
  onSaved,
  onClose,
}: {
  root: LocalFolderRoot;
  onSaved: () => Promise<void>;
  onClose: () => void;
}) {
  const [url, setURL] = useState(root.address ?? "");
  const [user, setUser] = useState("");
  const [password, setPassword] = useState("");
  const [keepLogin, setKeepLogin] = useState(Boolean(root.addressLogin));
  const [test, setTest] = useState<TestState>({ status: "idle" });
  const [error, setError] = useState<string>();
  const [saving, setSaving] = useState(false);
  const latest = useRef(0);
  const change = (set: (value: string) => void) => (value: string) => {
    latest.current++; // the answer of a running test is about something else now
    setTest({ status: "idle" });
    setError(undefined);
    set(value);
  };
  const input = (): FolderAddressInput =>
    keepLogin ? { url: url.trim() } : { url: url.trim(), user, password };
  const save = async (value: FolderAddressInput) => {
    setSaving(true);
    setError(undefined);
    try {
      await localFoldersApi.setAddress(root.id, value);
      await onSaved();
      onClose();
    } catch (failure) {
      setError(addressError(failure));
    } finally {
      setSaving(false);
    }
  };
  const runTest = async () => {
    const mine = ++latest.current;
    setTest({ status: "running" });
    let next: TestState;
    try {
      const result = await localFoldersApi.testAddress(root.id, input());
      next = result.ok
        ? { status: "ok", durationMs: result.ms, detail: testDetail(result) }
        : { status: "fail", detail: testDetail(result) };
    } catch (failure) {
      next = { status: "fail", detail: addressError(failure) };
    }
    if (latest.current === mine) setTest(next);
  };

  return (
    <Drawer
      open
      size="lg"
      onClose={onClose}
      title={t("Web address")}
      footer={
        <div className="flex flex-wrap items-center justify-end gap-2">
          {root.address ? (
            <Button
              size="sm"
              variant="ghost"
              className="mr-auto"
              disabled={saving}
              onClick={() => void save({ url: "" })}
            >
              {t("Remove web address")}
            </Button>
          ) : null}
          <Button size="sm" variant="outline" disabled={saving} onClick={onClose}>
            {t("Cancel")}
          </Button>
          <Button size="sm" disabled={saving || !url.trim()} onClick={() => void save(input())}>
            {t("Save")}
          </Button>
        </div>
      }
    >
      <div className="space-y-5">
        <div className="space-y-2 text-sm text-fg-muted">
          <p>
            {t(
              "For a mounted cloud drive: the web address (WebDAV or HTTP) of its top folder. Ether then reads films straight from there and can make thumbnails for the whole film. If the address doesn't answer, it uses the folder.",
            )}
          </p>
          <p>
            {t(
              "The address belongs to the top folder of the drive, even if this library folder is further inside.",
            )}{" "}
            {t(
              "If this folder only has links, enter the address of the drive they lead to. Downloads always use the folder.",
            )}{" "}
            {t("Without a disk cache, Ether always reads from the folder.")}
          </p>
        </div>
        <Field label={t("Web address (optional)")} htmlFor="folder-address" error={error}>
          <Input
            id="folder-address"
            type="url"
            inputMode="url"
            autoComplete="off"
            autoCapitalize="none"
            spellCheck={false}
            placeholder="http://nas:9999/dav"
            aria-invalid={error ? true : undefined}
            aria-describedby={error ? "folder-address-error" : undefined}
            value={url}
            onChange={(event) => change(setURL)(event.currentTarget.value)}
          />
        </Field>
        {keepLogin ? (
          <div className="flex flex-wrap items-center gap-x-3 gap-y-2 text-sm">
            <span>{t("A login is saved. It is only used for the same service.")}</span>
            <Button
              size="sm"
              variant="outline"
              onClick={() => change(() => setKeepLogin(false))("")}
            >
              {t("Change login")}
            </Button>
          </div>
        ) : (
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={t("Username")} htmlFor="folder-address-user">
              <Input
                id="folder-address-user"
                autoComplete="off"
                autoCapitalize="none"
                spellCheck={false}
                value={user}
                onChange={(event) => change(setUser)(event.currentTarget.value)}
              />
            </Field>
            <Field label={t("Password")} htmlFor="folder-address-password">
              <PasswordInput
                id="folder-address-password"
                autoComplete="new-password"
                value={password}
                onChange={(event) => change(setPassword)(event.currentTarget.value)}
              />
            </Field>
          </div>
        )}
        <TestButton state={test} onTest={() => void runTest()} disabled={saving || !url.trim()} />
      </div>
    </Drawer>
  );
}
