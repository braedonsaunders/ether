import { t } from "../../i18n";
import { apiFetch } from "../../lib/api";

export interface LocalFolderRoot {
  linkMount?: string;
  /** Web address of the service behind the folder's mount, without its login. */
  address?: string;
  addressLogin?: boolean;
  skippedLinks?: { count: number; target: string; targetCount?: number; brokenCount?: number };
  id: number;
  libraryId: number;
  path: string;
  deviceId?: string;
  network?: boolean;
  online: boolean;
  offlineReason?: string;
  dirTimesUnreliable?: boolean;
  lastScanStarted?: string;
  lastScanFinished?: string;
  folderManager?: string;
  progress?: {
    phase: "walking" | "matching" | "probing";
    done: number;
    total: number;
  } | null;
  fileCount: number;
  needsLookCount: number;
  unreadableCount: number;
  createdAt?: string;
  updatedAt?: string;
}

/** Without user and password the saved login stays, for the same service only. */
export interface FolderAddressInput {
  url: string;
  user?: string;
  password?: string;
}

export interface FolderAddressTest {
  ok: boolean;
  ms?: number;
  reason?: string;
  /** Where the drive is on this server. The address must lead to its top folder. */
  folder?: string;
  /** The folder of the drive that is there, if it isn't the top one. */
  inside?: string;
  /** What the service was asked for, without the login. */
  url?: string;
}

export interface LocalPreviewCounts {
  movies: number;
  shows: number;
  needsLook: number;
  personal: number;
  unreadable: number;
  sampled: number;
  capped: boolean;
}

export interface LocalCandidate {
  tmdb?: number;
  imdb?: string;
  tvdb?: number;
  anidb?: number;
  title?: string;
  year?: number;
  kind?: string;
  score?: number;
}

export interface NeedsLookItem {
  fileId: number;
  rootId: number;
  relPath: string;
  size: number;
  matchKind?: string;
  source?: string;
  confidence: number;
  season?: number;
  episodes?: number[];
  candidates: LocalCandidate[];
}

export interface ResolveNeedsLookInput {
  kind: "movie" | "episode" | "extra" | "personal" | "ignored";
  candidate?: LocalCandidate | null;
  season?: number;
  episodes?: number[];
  edition?: string;
}

export interface PersonalItem {
  fileId: number;
  rootId: number;
  libraryId: number;
  relPath: string;
  folderChain: string[];
  title: string;
  size: number;
  modTime?: string;
}

export interface ServerFolderEntry {
  name: string;
  path: string;
}

export interface ServerFolderListing {
  path: string;
  parent: string;
  folders: ServerFolderEntry[];
}

export const localFoldersApi = {
  listRoots: (libraryId: number, signal?: AbortSignal) =>
    apiFetch<{ roots: LocalFolderRoot[] }>(
      `/local-folders/roots?${new URLSearchParams({ libraryId: String(libraryId) })}`,
      { signal },
    ).then((r) => r.roots ?? []),

  editRoot: (id: number, path: string) =>
    apiFetch<{ root: LocalFolderRoot }>(`/local-folders/roots/${id}/edit`, {
      method: "POST",
      body: JSON.stringify({ path }),
    }).then((r) => r.root),

  setLinkMount: (id: number, path: string) =>
    apiFetch(`/local-folders/roots/${id}/link-mount`, {
      method: "POST",
      body: JSON.stringify({ path }),
    }),

  setAddress: (id: number, address: FolderAddressInput) =>
    apiFetch<{ root: LocalFolderRoot }>(`/local-folders/roots/${id}/address`, {
      method: "POST",
      body: JSON.stringify(address),
    }).then((r) => r.root),

  testAddress: (id: number, address: FolderAddressInput) =>
    apiFetch<FolderAddressTest>(`/local-folders/roots/${id}/address/test`, {
      method: "POST",
      body: JSON.stringify(address),
    }),

  removeRoot: (id: number) =>
    apiFetch<{ removed: boolean }>(`/local-folders/roots/${id}/remove?confirm=1`, {
      method: "POST",
    }),

  rescanRoot: (id: number) =>
    apiFetch<{ scanning: boolean }>(`/local-folders/roots/${id}/rescan`, {
      method: "POST",
    }),

  preview: (path: string, signal?: AbortSignal) =>
    apiFetch<{ preview: LocalPreviewCounts }>("/local-folders/preview", {
      method: "POST",
      body: JSON.stringify({ path }),
      signal,
    }).then((r) => r.preview),

  needsLook: (libraryId: number, limit = 100, signal?: AbortSignal, rootId?: number) =>
    apiFetch<{ items: NeedsLookItem[] }>(
      `/local-folders/needs-look?${new URLSearchParams({
        libraryId: String(libraryId),
        limit: String(limit),
        ...(rootId ? { rootId: String(rootId) } : {}),
      })}`,
      { signal },
    ).then((r) => r.items ?? []),

  resolveNeedsLook: (fileId: number, body: ResolveNeedsLookInput) =>
    apiFetch<{ resolved: boolean }>(`/local-folders/needs-look/${fileId}`, {
      method: "POST",
      body: JSON.stringify(body),
    }),

  personal: (
    libraryId: number,
    opts?: { limit?: number; offset?: number },
    signal?: AbortSignal,
  ) => {
    const q = new URLSearchParams({ libraryId: String(libraryId) });
    if (opts?.limit) q.set("limit", String(opts.limit));
    if (opts?.offset) q.set("offset", String(opts.offset));
    return apiFetch<{ items: PersonalItem[] }>(`/local-folders/personal?${q}`, { signal }).then(
      (r) => r.items ?? [],
    );
  },

  folders: (path = "", signal?: AbortSignal) => {
    const q = path ? `?${new URLSearchParams({ path })}` : "";
    return apiFetch<ServerFolderListing>(`/local-folders/folders${q}`, { signal });
  },
};

/** Plain-English offline reason for a folder row. */
export function plainOfflineReason(raw?: string): string {
  const s = (raw ?? "").trim();
  const lower = s.toLowerCase();
  if (!s) return t("Can't reach this folder");
  if (lower.includes("empty") || lower.includes("unplugged")) {
    return t("Folder is empty — was a drive unplugged?");
  }
  if (lower.includes("permission") || lower.includes("denied") || lower.includes("unreadable")) {
    return t("Ether doesn't have permission to read this folder");
  }
  if (
    lower.includes("missing") ||
    lower.includes("not found") ||
    lower.includes("no such") ||
    lower.includes("offline") ||
    lower.includes("unreachable") ||
    lower.includes("can't reach") ||
    lower.includes("cannot reach")
  ) {
    return t("Can't reach this folder");
  }
  return s;
}

/** Split a relative file path into `{ folder, fileName }`. */
export function splitRelPath(relPath: string): { folder: string; fileName: string } {
  const norm = relPath.replace(/\\/g, "/").replace(/^\/+/, "");
  const idx = norm.lastIndexOf("/");
  if (idx < 0) return { folder: "", fileName: norm };
  return { folder: norm.slice(0, idx), fileName: norm.slice(idx + 1) };
}
