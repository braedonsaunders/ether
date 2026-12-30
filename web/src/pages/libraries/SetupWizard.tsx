import { Badge, Button, Select, toast } from "@braedonsaunders/appkit-ui";
import { CheckCircle2, CircleAlert, CircleDashed, SkipForward, ExternalLink } from "lucide-react";
import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useId,
  useRef,
  useState,
  type RefObject,
} from "react";
import { createPortal } from "react-dom";
import ReactMarkdown, { type Components } from "react-markdown";
import { Link, useNavigate, type To } from "react-router-dom";
import { PairingCodeField, PairingRequests, useConnectApps } from "../../components/AdapterPairing";
import { CopyButton } from "../../components/CopyButton";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, LoadingRows } from "../../components/feedback";
import { useViewers, viewerName } from "../../components/pickers";
import { t } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { apiFetch, errorMessage, getToken } from "../../lib/api";
import { setPluginEnabled } from "../../lib/extend";
import { useAsync, useInterval } from "../../lib/hooks";
import { InstallReview, PluginCard, usePluginInstall } from "../plugins/InstallReview";
import { FolderGrantsPicker } from "../plugins/PermissionSheet";
import { ActionJobs } from "../plugins/drawer/ActionJobs";
import { loadPluginStaticOptions, usePluginOptions } from "../plugins/options";
import { schemaToFieldGroups, type PluginDetail } from "../plugins/types";
import { SchemaField, type FieldDef } from "../settings/SchemaForm";
import { SetupPairingPanel, useSetupPairing } from "./SetupPairing";
import { librariesApi, type PluginSetup, type SetupStep } from "./api";

/** How a link in the setup copy goes to another console page. */
const SetupLeave = createContext<((to: To) => void) | null>(null);

const SetupLink: Components["a"] = ({ href, title, children }) => {
  const leave = useContext(SetupLeave);
  let url: URL | undefined;
  try {
    if (href) url = new URL(href, window.location.href);
  } catch {
    // Leave malformed links to the browser.
  }
  if (url?.origin === window.location.origin) {
    const { pathname, search, hash } = url;
    const route = pathname.slice("/ether".length) || "/";
    if (
      (pathname === "/ether" || pathname.startsWith("/ether/")) &&
      !route.startsWith("//") &&
      route !== "/api" &&
      !route.startsWith("/api/")
    ) {
      const to = { pathname: route, search, hash };
      return (
        <Link
          to={to}
          title={title}
          onClick={(event) => {
            // A click for a new tab or window keeps this page open.
            if (!leave || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
            event.preventDefault();
            leave(to);
          }}
        >
          {children}
        </Link>
      );
    }
  }
  // Another site opens beside the setup: here it would replace the console, with
  // whatever was typed in the step.
  const elsewhere = url && /^https?:$/.test(url.protocol) && url.origin !== window.location.origin;
  return (
    <a
      href={href}
      title={title}
      {...(elsewhere ? { target: "_blank", rel: "noopener noreferrer" } : {})}
    >
      {children}
    </a>
  );
};

const setupCopyComponents: Components = { a: SetupLink };

function SetupCopy({ copy, onLeave }: { copy: string; onLeave: (to: To) => void }) {
  return (
    <div className="space-y-2 break-words text-sm text-fg-muted [&_a]:underline">
      <SetupLeave.Provider value={onLeave}>
        <ReactMarkdown
          skipHtml
          allowedElements={["p", "a"]}
          unwrapDisallowed
          components={setupCopyComponents}
        >
          {copy}
        </ReactMarkdown>
      </SetupLeave.Provider>
    </div>
  );
}

function StepIcon({ step }: { step: SetupStep }) {
  if (step.status === "ok") return <CheckCircle2 size={16} aria-hidden />;
  if (step.status === "failed") return <CircleAlert size={16} aria-hidden />;
  if (step.status === "skipped") return <SkipForward size={16} aria-hidden />;
  return <CircleDashed size={16} aria-hidden />;
}

/**
 * Guided setup drawer (spec §8): walks the plugin's declared steps,
 * saving each step's settings through the sealed plugin settings path
 * and running its test. Required steps block the plugin's libraries
 * until they pass or the owner skips them.
 */
export function SetupWizard({
  pluginId,
  initialStep,
  onStep,
  onClose,
}: {
  pluginId: string;
  initialStep?: string;
  onStep?: (key: string) => void;
  onClose: () => void;
}) {
  const { locale } = useLocale();
  const setup = useAsync((signal) => loadSetups(pluginId, signal, locale), [pluginId, locale]);
  const [footer, setFooter] = useState<HTMLDivElement | null>(null);
  return (
    <Drawer
      open
      onClose={onClose}
      title={t("Plugin setup")}
      description={setup.data?.[0]?.pluginName}
      size="lg"
      footer={
        setup.data?.[0]?.steps.length ? <div ref={setFooter} className="w-full" /> : undefined
      }
    >
      {setup.loading && !setup.data ? <LoadingRows /> : null}
      {setup.error ? <ErrorPanel error={setup.error} onRetry={() => void setup.reload()} /> : null}
      {setup.data ? (
        <SetupFlow
          key={pluginId}
          setups={setup.data}
          initialStep={initialStep}
          onStep={onStep}
          reload={setup.reload}
          onClose={onClose}
          footer={footer}
        />
      ) : null}
    </Drawer>
  );
}

/** The plugin's setup, then that of each plugin its steps installed. */
async function loadSetups(pluginId: string, signal: AbortSignal | undefined, locale: string) {
  const main = await librariesApi.setup(pluginId, signal, locale);
  const added = main.steps.flatMap((s) => (s.plugin && s.status === "ok" ? [s.plugin.id] : []));
  const setups = await Promise.all(
    // Without the other plugin's steps, this plugin's own can still be finished.
    added.map((id) => librariesApi.setup(id, signal, locale).catch(() => null)),
  );
  return [main, ...setups.filter((setup) => setup !== null)];
}

/** A step in the list. An added plugin's steps follow the step that added it. */
interface SetupEntry {
  id: string;
  data: PluginSetup;
  step: SetupStep;
}

const setupEntryId = (plugin: string, step: string) => `${plugin}/${step}`;
const isOpen = (step: SetupStep) => step.status !== "ok" && step.status !== "skipped";

function setupEntries([main, ...added]: PluginSetup[]): SetupEntry[] {
  return (main?.steps ?? []).flatMap((step) => {
    const other = step.plugin && added.find((setup) => setup.pluginId === step.plugin!.id);
    return [
      { id: step.key, data: main!, step },
      ...(other?.steps ?? []).map((s) => ({
        id: setupEntryId(other!.pluginId, s.key),
        data: other!,
        step: s,
      })),
    ];
  });
}

function SetupFlow({
  setups,
  initialStep,
  onStep,
  reload,
  onClose,
  footer,
}: {
  setups: PluginSetup[];
  initialStep?: string;
  onStep?: (id: string) => void;
  reload: () => Promise<void>;
  onClose: () => void;
  footer: HTMLDivElement | null;
}) {
  const stepLabelId = useId();
  const navigate = useNavigate();
  const entries = setupEntries(setups);
  const main = setups[0]!;
  const [selected, setSelected] = useState(
    () =>
      (entries.find((entry) => entry.id === initialStep) ?? entries.find((e) => isOpen(e.step)))
        ?.id,
  );
  const active = Math.max(
    entries.findIndex((entry) => entry.id === selected),
    0,
  );
  const [busy, setBusy] = useState(false);
  const leave = useRef<(to: To) => void>(navigate);
  const entry = entries[active];
  if (!entry) {
    return <p className="text-sm text-fg-muted">{t("This plugin needs no setup.")}</p>;
  }
  const next = entries[active + 1];
  return (
    <div className="flex flex-col gap-4">
      {main.intro ? <SetupCopy copy={main.intro} onLeave={(to) => leave.current(to)} /> : null}
      <ol aria-label={t("Setup progress")} className="flex flex-col gap-1.5">
        {entries.map(({ id, data, step }, i) => (
          <li key={id} className={data === main ? undefined : "ps-6"}>
            <button
              type="button"
              className="flex w-full items-center gap-2 rounded-lg border border-transparent px-3 py-2 text-start text-sm font-medium hover:bg-surface-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/50 aria-[current=step]:border-border aria-[current=step]:bg-surface-hover"
              aria-current={i === active ? "step" : undefined}
              disabled={busy}
              onClick={() => setSelected(id)}
            >
              <span className="inline-flex shrink-0 text-fg-muted">
                <StepIcon step={step} />
              </span>
              <span id={`${stepLabelId}-${i}`} className="min-w-0 break-words">
                {step.title || step.label}
              </span>
              {step.required && !step.optional ? (
                <Badge variant="secondary" className="shrink-0">
                  {t("Required")}
                </Badge>
              ) : step.optional ? (
                <Badge variant="outline" className="shrink-0">
                  {t("Optional")}
                </Badge>
              ) : null}
            </button>
          </li>
        ))}
      </ol>
      <SetupSteps
        key={entry.data.pluginId}
        data={entry.data}
        entryId={entry.id}
        step={entry.step}
        labelId={`${stepLabelId}-${active}`}
        next={next ? () => setSelected(next.id) : undefined}
        select={setSelected}
        done={setups.every((setup) => setup.blockers.length === 0)}
        closing={entries.some((e) => isOpen(e.step)) ? undefined : main.closing}
        busy={busy}
        setBusy={setBusy}
        leaveRef={leave}
        initialStep={initialStep}
        onStep={onStep}
        reload={reload}
        onClose={onClose}
        footer={footer}
      />
    </div>
  );
}

/** The open step, with the state of its plugin's settings. */
function SetupSteps({
  data,
  entryId,
  step,
  labelId,
  next,
  select,
  done,
  closing,
  busy,
  setBusy,
  leaveRef,
  initialStep,
  onStep,
  reload,
  onClose,
  footer,
}: {
  data: PluginSetup;
  entryId: string;
  step: SetupStep;
  labelId: string;
  /** Opens the step after this one; absent on the last. */
  next?: () => void;
  select: (id: string) => void;
  done: boolean;
  closing?: string;
  busy: boolean;
  setBusy: (busy: boolean) => void;
  leaveRef: RefObject<(to: To) => void>;
  initialStep?: string;
  onStep?: (id: string) => void;
  reload: () => Promise<void>;
  onClose: () => void;
  footer: HTMLDivElement | null;
}) {
  const navigate = useNavigate();
  const [values, setValues] = useState<Record<string, unknown>>(data.settings);
  const conditionValues = { ...values };
  for (const [key, present] of Object.entries(data.integrationSettingPresence ?? {})) {
    conditionValues[key] = Object.hasOwn(values, key)
      ? values[key] != null && values[key] !== ""
      : present;
  }
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const running = useRef(false);
  const pollRequest = useRef<AbortController | null>(null);
  const resumeLink = useRef(initialStep);
  const updateURL = useRef(onStep);
  updateURL.current = onStep;
  const [details, setDetails] = useState<Record<string, string>>({});
  const [actionReplies, setActionReplies] = useState<
    Record<string, { detail?: string; job?: string }>
  >({});
  const [actionErrors, setActionErrors] = useState<Record<string, string>>({});
  const [passed, setPassed] = useState<Record<string, boolean>>({});
  const [armed, setArmed] = useState<Record<string, boolean>>({});
  const [tokenSaved, setTokenSaved] = useState<Record<string, boolean>>({});
  const [foldersReady, setFoldersReady] = useState("");
  const onFoldersReady = useCallback(
    (ready: boolean) => setFoldersReady(ready ? step.key : ""),
    [step.key],
  );
  useEffect(() => setValues(data.settings), [data.settings]);
  useEffect(() => {
    updateURL.current?.(entryId);
    setFieldErrors({});
    return () => pollRequest.current?.abort();
  }, [entryId]);
  const schema = data.schema ?? {};
  const { viewers, error: viewersError } = useViewers();
  const adapter = step?.pairing && "adapter" in step.pairing ? step.pairing.adapter : undefined;
  const searchOptions = usePluginOptions(data.pluginId);
  const { locale } = useLocale();
  function pairingComplete(key: string, detail?: string) {
    setPassed((prev) => ({ ...prev, [key]: true }));
    setDetails((prev) => ({ ...prev, [key]: detail ?? "" }));
    void reload();
  }
  const pairing = useSetupPairing(
    data.pluginId,
    step?.pairing && !adapter ? step.key : undefined,
    locale,
    pairingComplete,
  );
  const { data: options } = useAsync(
    (signal) => loadPluginStaticOptions(data.pluginId, schema, locale, signal),
    [data.pluginId, data.schema, locale],
  );
  const fields = new Map<string, FieldDef>();
  function collect(field: FieldDef) {
    fields.set(field.key, field);
    if (field.kind === "group") field.fields.forEach(collect);
  }
  for (const group of schemaToFieldGroups(schema, values, options ?? {}, viewers)) {
    group.fields.forEach(collect);
  }
  const stepFields = step?.fields ?? [];
  const stepDetail = step ? (details[step.key] ?? step.detail) : "";
  const actionReply = step ? actionReplies[step.key] : undefined;
  const complete = !!step && (passed[step.key] ?? step.status === "ok");
  const pairingActive = "session" in pairing.state && !complete;
  const ready =
    !!step &&
    (complete ||
      ((!step.action || !!actionReply) &&
        (!step.grant || foldersReady === step.key) &&
        (!step.appToken || tokenSaved[step.key])));
  const polling =
    !!step?.waitFor &&
    ready &&
    !complete &&
    step.status !== "skipped" &&
    (!stepFields.length || armed[step.key]);

  async function run(work: () => Promise<void>) {
    if (running.current) return;
    running.current = true;
    setBusy(true);
    try {
      await work();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      running.current = false;
      setBusy(false);
    }
  }

  async function saveFields() {
    if (!step || !stepFields.length) return true;
    const picked: Record<string, unknown> = {};
    for (const key of stepFields) if (key in values) picked[key] = values[key];
    const saved = await librariesApi.saveSetupSettings(data.pluginId, step.key, {
      ...data.settings,
      ...picked,
    });
    setFieldErrors(saved.fieldErrors ?? {});
    return !Object.keys(saved.fieldErrors ?? {}).length;
  }

  // Another page closes the wizard, so save the step's fields first.
  function leave(to: To) {
    if (!stepFields.some((key) => values[key] !== data.settings[key])) {
      navigate(to);
      return;
    }
    void run(async () => {
      if (await saveFields()) navigate(to);
    });
  }

  leaveRef.current = leave;

  async function check(signal?: AbortSignal) {
    if (!step) return;
    const result = await librariesApi.testSetupStep(data.pluginId, step.key, signal);
    if (signal?.aborted) return;
    setFieldErrors(result.fields ?? {});
    setDetails((prev) => ({
      ...prev,
      [step.key]: result.detail ?? (result.ok ? t("That worked") : t("That did not work yet")),
    }));
    setPassed((prev) => ({ ...prev, [step.key]: result.ok }));
    if (result.ok || !signal) void reload();
    if (result.ok && !step.test) next?.();
  }

  useInterval(
    () => {
      if (running.current || pollRequest.current) return;
      const controller = new AbortController();
      pollRequest.current = controller;
      void check(controller.signal)
        .catch(() => {})
        .finally(() => {
          if (pollRequest.current === controller) pollRequest.current = null;
        });
    },
    polling ? 4000 : null,
  );

  const resumedCheck = useRef(check);
  resumedCheck.current = check;
  useEffect(() => {
    if (!step?.link || resumeLink.current !== entryId || !ready || complete) return;
    const controller = new AbortController();
    pollRequest.current = controller;
    void resumedCheck
      .current(controller.signal)
      .catch(() => {})
      .finally(() => {
        if (!controller.signal.aborted) resumeLink.current = undefined;
        if (pollRequest.current === controller) pollRequest.current = null;
      });
    return () => controller.abort();
  }, [entryId, step.link, ready, complete]);

  const skip = () =>
    run(async () => {
      if (!step) return;
      pollRequest.current?.abort();
      pairing.cancel();
      await librariesApi.skipSetupStep(data.pluginId, step.key);
      void reload();
      next?.();
    });

  // A step that offers a plugin shows what it is and may do as soon as it opens.
  const marketplaceId = step.pluginName ? undefined : step.pluginOffer?.marketplaceId;
  const offered = step.plugin && marketplaceId ? { id: step.plugin.id, marketplaceId } : undefined;
  const install = usePluginInstall({
    listed: offered,
    onInstalled: async (id) => {
      await reload();
      const { steps } = await librariesApi.setup(id, undefined, locale);
      const first = steps.find(isOpen);
      if (first) select(setupEntryId(id, first.key));
      else next?.();
    },
  });
  const reviewOffered = useRef(install);
  reviewOffered.current = install;
  useEffect(() => {
    if (!offered?.id) return;
    reviewOffered.current.reset();
    void reviewOffered.current.review();
  }, [offered?.id]);
  // Installed from its own page instead: look again when the owner comes back.
  const unavailable = step.pluginName ? undefined : step.pluginOffer?.unavailable;
  const reloadSetup = useRef(reload);
  reloadSetup.current = reload;
  useEffect(() => {
    if (!unavailable) return;
    const again = () => void reloadSetup.current();
    window.addEventListener("focus", again);
    return () => window.removeEventListener("focus", again);
  }, [unavailable]);

  const continueStep = next ?? onClose;
  const skipButton = (
    <Button variant="ghost" disabled={busy} onClick={() => void skip()}>
      {step?.skipLabel || t("Skip for now")}
    </Button>
  );
  const doneButton =
    !next && done ? (
      <Button variant="outline" onClick={onClose}>
        {t("Done")}
      </Button>
    ) : null;

  return (
    <div className="flex flex-col gap-4">
      {step ? (
        <section aria-labelledby={labelId} className="flex flex-col gap-3">
          {step.body ? (
            <SetupCopy copy={step.body} onLeave={leave} />
          ) : step.hint ? (
            <p className="text-sm text-fg-muted">{step.hint}</p>
          ) : null}
          {stepFields.length ? (
            <fieldset
              disabled={!!step.pairing && (busy || pairingActive || complete)}
              className="divide-y divide-border rounded-xl border border-border bg-surface"
            >
              {stepFields.map((key) => {
                const field: FieldDef = fields.get(key) ?? { key, label: key, kind: "text" };
                return (
                  <SchemaField
                    key={key}
                    def={{
                      ...field,
                      help: step.fieldHelp?.[key] ?? field.help,
                      environmentLock: data.settingLocks?.[key],
                    }}
                    path={`settings.${key}`}
                    errors={fieldErrors}
                    loadOptions={searchOptions}
                    searchOptions={searchOptions}
                    formValues={conditionValues}
                    value={values[key]}
                    error={fieldErrors[key]}
                    onChange={(v) => {
                      setValues((prev) => ({ ...prev, [key]: v }));
                      setArmed((prev) => ({ ...prev, [step.key]: false }));
                    }}
                  />
                );
              })}
            </fieldset>
          ) : null}
          {step.grant === "folders" ? (
            <SetupFolders key={step.key} plugin={data.pluginId} onReady={onFoldersReady} />
          ) : null}
          {step.appToken ? (
            <SetupAppToken
              key={step.key}
              plugin={data.pluginId}
              adapter={step.appToken}
              viewers={viewers}
              onCreated={() => setTokenSaved((prev) => ({ ...prev, [step.key]: true }))}
            />
          ) : null}
          {step.plugin ? (
            step.pluginName ? (
              <p role="status" className="text-sm">
                {complete
                  ? t("Installed {name}", { name: step.pluginName })
                  : t("It's turned off.")}
              </p>
            ) : unavailable ? (
              <UnavailablePlugin plugin={step.plugin} offer={step.pluginOffer!} />
            ) : (
              <>
                {install.preview ? (
                  <InstallReview install={install} compact />
                ) : install.error ? null : (
                  <LoadingRows />
                )}
                {install.error ? (
                  <ErrorPanel
                    error={install.error}
                    onRetry={install.preview ? undefined : () => void install.review()}
                  />
                ) : null}
              </>
            )
          ) : null}
          {adapter ? (
            complete ? (
              <p role="status" className="text-sm">
                {t("Device paired")}
              </p>
            ) : stepFields.length && !armed[step.key] ? (
              <Button
                className="self-start"
                disabled={busy}
                onClick={() =>
                  void run(async () => {
                    if (await saveFields()) setArmed((prev) => ({ ...prev, [step.key]: true }));
                  })
                }
              >
                {t("Save")}
              </Button>
            ) : viewersError ? (
              <ErrorPanel error={viewersError} />
            ) : viewers ? (
              <SetupAdapterPairing
                key={step.key}
                plugin={data.pluginId}
                step={step.key}
                adapter={adapter}
                viewers={viewers}
                disabled={busy}
                onPaired={pairingComplete}
              />
            ) : (
              <LoadingRows />
            )
          ) : step.pairing ? (
            <SetupPairingPanel state={pairing.state} complete={complete} locale={locale} />
          ) : null}
          {actionReply?.detail ? (
            <p role="status" className="whitespace-pre-wrap text-sm">
              {actionReply.detail}
            </p>
          ) : null}
          {actionReply?.job ? <ActionJobs id={data.pluginId} path={actionReply.job} /> : null}
          {actionErrors[step.key] ? (
            <p role="alert" className="whitespace-pre-wrap text-sm text-danger">
              {actionErrors[step.key]}
            </p>
          ) : null}
          {stepDetail && stepDetail !== actionReply?.detail ? (
            <p role="status" className="whitespace-pre-wrap text-sm">
              {stepDetail}
            </p>
          ) : null}
          {closing ? <SetupCopy copy={closing} onLeave={leave} /> : null}
        </section>
      ) : null}
      {step?.pairing && footer
        ? createPortal(
            <div className="flex flex-wrap items-center justify-between gap-2">
              {skipButton}
              <div className="ms-auto flex flex-wrap justify-end gap-2">
                {doneButton}
                {complete || pairingActive || adapter ? (
                  <Button disabled={busy || !complete} onClick={continueStep}>
                    {step.continueLabel || t("Continue")}
                  </Button>
                ) : (
                  <Button disabled={busy} onClick={() => void run(() => pairing.start(saveFields))}>
                    {pairing.state.status === "expired"
                      ? t("Get a new code")
                      : pairing.state.status === "failed" || pairing.state.status === "start-failed"
                        ? t("Try again")
                        : t("Get a pairing code")}
                  </Button>
                )}
              </div>
            </div>,
            footer,
          )
        : null}
      {step && !step.pairing && footer
        ? createPortal(
            <div className="flex flex-wrap gap-2">
              {step.action ? (
                <Button
                  variant={ready ? "outline" : undefined}
                  disabled={busy}
                  onClick={() =>
                    void run(async () => {
                      pollRequest.current?.abort();
                      if (!(await saveFields())) return;
                      setActionErrors((prev) => ({ ...prev, [step.key]: "" }));
                      let result: Awaited<ReturnType<typeof librariesApi.runSetupAction>>;
                      try {
                        result = await librariesApi.runSetupAction(data.pluginId, step.key, locale);
                      } catch (error) {
                        setActionErrors((prev) => ({ ...prev, [step.key]: errorMessage(error) }));
                        return;
                      }
                      setActionReplies((prev) => ({ ...prev, [step.key]: result }));
                      if (!step.test && !step.grant && !step.appToken)
                        setPassed((prev) => ({ ...prev, [step.key]: true }));
                      void reload();
                    })
                  }
                >
                  {step.actionLabel || t("Run")}
                </Button>
              ) : null}
              {step.link ? (
                <Button
                  variant="outline"
                  disabled={busy}
                  onClick={() =>
                    void run(async () => {
                      if (await saveFields()) navigate(step.link!);
                    })
                  }
                >
                  {step.linkLabel || t("Open")}
                </Button>
              ) : null}
              {offered ? (
                <Button
                  disabled={busy || install.busy || !install.preview}
                  onClick={() => void run(() => install.install())}
                >
                  {busy && install.busy ? t("Installing…") : step.actionLabel || t("Install")}
                </Button>
              ) : null}
              {unavailable ? (
                <Button variant="outline" disabled={busy} onClick={() => void run(reload)}>
                  {t("Check again")}
                </Button>
              ) : null}
              {step.plugin && step.pluginName && !complete ? (
                <Button
                  disabled={busy}
                  onClick={() =>
                    void run(async () => {
                      await setPluginEnabled(step.plugin!.id, true);
                      void reload();
                    })
                  }
                >
                  {t("Turn on")}
                </Button>
              ) : null}
              {complete ? (
                <Button disabled={busy} onClick={continueStep}>
                  {step.continueLabel || t("Continue")}
                </Button>
              ) : null}
              {!step.plugin &&
              (!complete || step.test || stepFields.length > 0) &&
              (!step.action || step.test || step.grant || step.appToken) ? (
                <Button
                  disabled={busy || !ready}
                  onClick={() =>
                    void run(async () => {
                      pollRequest.current?.abort();
                      if (!(await saveFields())) return;
                      setArmed((prev) => ({ ...prev, [step.key]: true }));
                      await check();
                    })
                  }
                >
                  {step.test
                    ? step.testLabel ||
                      (step.waitFor || step.link ? t("Check again") : t("Save and test"))
                    : step.continueLabel || t("Save and continue")}
                </Button>
              ) : null}
              {skipButton}
              {doneButton}
            </div>,
            footer,
          )
        : null}
    </div>
  );
}

/** A plugin a step names and the Marketplace can't install now: why, and its own page. */
function UnavailablePlugin({
  plugin,
  offer,
}: {
  plugin: NonNullable<SetupStep["plugin"]>;
  offer: NonNullable<SetupStep["pluginOffer"]>;
}) {
  const reason =
    offer.unavailable === "off"
      ? t("This server doesn't use the official marketplace.")
      : offer.unavailable === "unreachable"
        ? t("Could not reach the marketplace")
        : offer.unavailable === "version"
          ? t("This plugin needs Ether {version} or later. Update Ether and try again.", {
              version: offer.minEther ?? "",
            })
          : t("The marketplace doesn't offer this plugin.");
  return (
    <PluginCard
      name={plugin.name || plugin.id}
      unverified={offer.unavailable === "unlisted"}
      summary={plugin.summary}
    >
      <p role="status" className="text-xs text-fg-subtle">
        {reason}
      </p>
      {plugin.page ? (
        <a
          href={plugin.page}
          target="_blank"
          rel="noreferrer"
          className="inline-flex items-center gap-1 pt-1 text-sm font-medium text-primary hover:underline max-md:min-h-10"
        >
          {t("Get it from {host}", { host: new URL(plugin.page).hostname })}
          <ExternalLink size={13} aria-hidden />
        </a>
      ) : null}
    </PluginCard>
  );
}

function SetupAdapterPairing({
  plugin,
  step,
  adapter,
  viewers,
  disabled,
  onPaired,
}: {
  plugin: string;
  step: string;
  adapter: string;
  viewers: NonNullable<ReturnType<typeof useViewers>["viewers"]>;
  disabled: boolean;
  onPaired: (step: string) => void;
}) {
  const [viewer, setViewer] = useState(() => viewers.find((person) => person.isOwner)?.id);
  const token = getToken();
  const surface = `plugin:${plugin}:${adapter}`;
  return (
    <div className="min-w-0 space-y-3">
      <Select
        className="w-full"
        sheetTitle={t("Choose a viewer")}
        aria-label={t("Choose a viewer")}
        disabled={disabled}
        value={viewer ?? ""}
        onChange={(event) => setViewer(Number(event.target.value) || undefined)}
      >
        <option value="" disabled>
          {t("Choose a viewer")}
        </option>
        {viewers.map((person) => (
          <option key={person.id} value={person.id}>
            {viewerName(person)}
          </option>
        ))}
      </Select>
      {viewer ? (
        <SetupAdapterPairingSession
          key={JSON.stringify([viewer, surface, token])}
          plugin={plugin}
          step={step}
          viewer={viewer}
          token={token}
          surface={surface}
          disabled={disabled}
          onPaired={onPaired}
        />
      ) : null}
    </div>
  );
}

function SetupAdapterPairingSession({
  plugin,
  step,
  viewer,
  token,
  surface,
  disabled,
  onPaired,
}: {
  plugin: string;
  step: string;
  viewer: number;
  token: string;
  surface: string;
  disabled: boolean;
  onPaired: (step: string) => void;
}) {
  const base = `/viewers/${viewer}`;
  const { adapters, error, loaded, refreshApps } = useConnectApps(base, token, surface);
  const meta = adapters[surface];
  const [completionError, setCompletionError] = useState(false);
  const notifyPaired = useRef(onPaired);
  notifyPaired.current = onPaired;
  useEffect(() => {
    if (!meta?.paired || disabled) return;
    const controller = new AbortController();
    void librariesApi
      .completeAdapterSetupPairing(plugin, step, viewer, controller.signal)
      .then(({ paired }) => {
        if (controller.signal.aborted) return;
        setCompletionError(false);
        if (paired) notifyPaired.current(step);
      })
      .catch(() => {
        if (!controller.signal.aborted) setCompletionError(true);
      });
    return () => controller.abort();
  }, [meta, plugin, step, viewer, disabled]);

  return (
    <fieldset className="min-w-0 space-y-3" disabled={disabled}>
      {meta?.pairing && (
        <>
          <PairingRequests
            base={base}
            surface={surface}
            token={token}
            pending={meta.pending}
            refreshApps={refreshApps}
          />
          <PairingCodeField base={base} surface={surface} token={token} showAddress />
          <p role="status" className="text-sm text-fg-muted">
            {t("Waiting for a device to connect")}
          </p>
        </>
      )}
      {!loaded && !error && <LoadingRows />}
      {(error || completionError || (loaded && !meta?.pairing)) && (
        <p role="alert">{error || t("The request could not be completed. Try again.")}</p>
      )}
    </fieldset>
  );
}

function SetupFolders({ plugin, onReady }: { plugin: string; onReady: (ready: boolean) => void }) {
  const endpoint = `/plugins/${encodeURIComponent(plugin)}`;
  const load = (signal?: AbortSignal) => apiFetch<PluginDetail>(endpoint, { signal });
  const folders = useAsync(load, [plugin]);
  const [saving, setSaving] = useState(false);
  const [draft, setDraft] = useState<string[]>();
  const value = folders.data?.permissions.grants.folders ?? [];
  useEffect(
    () => onReady(value.length > 0 && !saving && !draft),
    [draft, onReady, saving, value.length],
  );

  async function save() {
    if (!draft || saving) return;
    setSaving(true);
    try {
      const current = await load();
      await apiFetch(`${endpoint}/grants`, {
        method: "PUT",
        body: JSON.stringify({ ...current.permissions.grants, folders: draft }),
      });
      await folders.reload();
      setDraft(undefined);
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setSaving(false);
    }
  }
  if (folders.error)
    return <ErrorPanel error={folders.error} onRetry={() => void folders.reload()} />;
  if (!folders.data) return <LoadingRows />;
  return (
    <fieldset className="min-w-0 space-y-2" disabled={saving}>
      <FolderGrantsPicker value={draft ?? value} onChange={setDraft} />
      {draft ? (
        <Button size="sm" variant="outline" onClick={() => void save()}>
          {t("Save")}
        </Button>
      ) : null}
    </fieldset>
  );
}

interface AppConnection {
  url: string;
  token?: string;
  username?: string;
  password?: string;
}

function SetupAppToken({
  plugin,
  adapter,
  viewers,
  onCreated,
}: {
  plugin: string;
  adapter: string;
  viewers: ReturnType<typeof useViewers>["viewers"];
  onCreated: () => void;
}) {
  const [viewer, setViewer] = useState("");
  const [created, setCreated] = useState<AppConnection>();
  const [busy, setBusy] = useState(false);
  async function create() {
    setBusy(true);
    try {
      const surface = encodeURIComponent(`plugin:${plugin}:${adapter}`);
      const result = await apiFetch<AppConnection>(`/viewers/${viewer}/apps/${surface}`, {
        method: "POST",
      });
      setCreated(result);
      onCreated();
    } catch (err) {
      toast.error(errorMessage(err));
    } finally {
      setBusy(false);
    }
  }
  const entries: [string, string | undefined][] = [
    [t("Server address"), created?.url],
    [t("Access token"), created?.token],
    [t("Username"), created?.username],
    [t("Password"), created?.password],
  ];
  return (
    <div className="space-y-2 rounded-xl border border-border p-3">
      {created ? (
        entries.map(([label, value]) =>
          value ? (
            <div className="flex items-center justify-between gap-2" key={label}>
              <div className="min-w-0">
                <p className="text-xs text-fg-muted">{label}</p>
                <p className="break-all text-sm">{value}</p>
              </div>
              <CopyButton value={value} label={label} />
            </div>
          ) : null,
        )
      ) : (
        <div className="flex flex-wrap items-center gap-2">
          <Select
            sheetTitle={t("Choose a viewer")}
            className="w-auto max-w-full"
            aria-label={t("Choose a viewer")}
            value={viewer}
            onChange={(event) => setViewer(event.target.value)}
            disabled={busy}
          >
            <option value="">{t("Choose a viewer")}</option>
            {viewers?.map((person) => (
              <option key={person.id} value={person.id}>
                {viewerName(person)}
              </option>
            ))}
          </Select>
          <Button size="sm" disabled={busy || !viewer} onClick={() => void create()}>
            {t("Create app sign-in")}
          </Button>
        </div>
      )}
    </div>
  );
}
