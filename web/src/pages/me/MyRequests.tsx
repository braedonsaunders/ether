import { SettingsSection } from "@braedonsaunders/appkit-ui";
import { useEffect, useState } from "react";
import { t } from "../../i18n";
import { isPlainObject } from "../../lib/format";

type OwnRequest = {
  key: string;
  title: string;
  year?: number;
  state: string;
  word?: string;
};

function isOwnRequest(value: unknown): value is OwnRequest {
  return (
    isPlainObject(value) &&
    typeof value.key === "string" &&
    typeof value.title === "string" &&
    typeof value.state === "string"
  );
}

function stateLabel(state: string): string {
  switch (state) {
    case "here":
      return t("Yes, and it is there");
    case "approved":
      return t("Yes");
    case "declined":
      return t("No");
    default:
      return t("Asked");
  }
}

/** The titles a viewer asked for by their watchlist, or none. */
export function useMyRequests(token: string): OwnRequest[] {
  const [requests, setRequests] = useState<OwnRequest[]>([]);
  useEffect(() => {
    const abort = new AbortController();
    setRequests([]);
    void fetch("/ether/api/me/requests", {
      headers: { Authorization: `Bearer ${token}` },
      signal: abort.signal,
    })
      .then((response) => (response.ok ? response.json() : null))
      .then((data: unknown) => {
        if (abort.signal.aborted || !isPlainObject(data) || !Array.isArray(data.requests)) return;
        setRequests(data.requests.filter(isOwnRequest));
      })
      .catch(() => {
        // The page is complete without it.
      });
    return () => abort.abort();
  }, [token]);
  return requests;
}

/** What became of the titles a viewer asked for. There is nothing to do. */
export function MyRequests({ requests }: { requests: OwnRequest[] }) {
  return (
    <SettingsSection title={t("What you asked for")}>
      <ul className="divide-y divide-border">
        {requests.map(({ key, title, year, state, word }) => (
          <li key={key} className="px-5 py-3">
            <p className="break-words text-sm font-medium text-fg">
              {year ? `${title} (${year})` : title}
            </p>
            <p className="mt-0.5 break-words text-sm text-fg-muted">
              {word ? `${stateLabel(state)} · ${word}` : stateLabel(state)}
            </p>
          </li>
        ))}
      </ul>
    </SettingsSection>
  );
}
