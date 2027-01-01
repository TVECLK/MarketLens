import { PERMISSION_STATUS, type GrantedPermissions } from "@/lib/action-permissions";
import { OCCUPATION_SUGGESTION_SCOPES } from "@/lib/scopes";
import type { OccupationSuggestion } from "@/types/kpi";

/** Root of the suggestions' query keys: the list is `[root, "list"]`. */
export const OCCUPATION_SUGGESTIONS_QUERY_ROOT = "occupation-suggestions";

/** How often the list is re-fetched while a page is open, so a role found by a crawl shows up. */
export const OCCUPATION_SUGGESTIONS_REFETCH_MS = 5 * 60 * 1000;

/** Where the browser remembers the newest suggestion the user has already been told about. */
export const LAST_SEEN_STORAGE_KEY = "marketlens.occupation-suggestions.last-seen";

/** The page the popup links to, and where the suggestions are listed. */
export const OCCUPATION_KPI_PATH = "/kpis/occupation";

/** The part of the Web Storage API used here, so tests can pass a plain object. */
export type StorageLike = Pick<Storage, "getItem" | "setItem">;

/** The newest `created_at` among the suggestions, or null when there are none. */
export function latestCreatedAt(suggestions: readonly OccupationSuggestion[]): string | null {
  let latest: string | null = null;
  let latestTime = -Infinity;
  for (const { created_at } of suggestions) {
    const time = Date.parse(created_at);
    if (!Number.isNaN(time) && time > latestTime) {
      latest = created_at;
      latestTime = time;
    }
  }
  return latest;
}

/**
 * Whether any suggestion is newer than the last one the user was told about. With nothing seen yet,
 * every suggestion is new. Comparing times (not counts) means a role that was rejected and found
 * again later does not re-notify someone who already saw that moment's list.
 */
export function hasUnseenSuggestions(suggestions: readonly OccupationSuggestion[], lastSeen: string | null): boolean {
  if (suggestions.length === 0) return false;
  const seenTime = lastSeen === null ? NaN : Date.parse(lastSeen);
  if (Number.isNaN(seenTime)) return true;
  return suggestions.some(({ created_at }) => Date.parse(created_at) > seenTime);
}

/**
 * The browser's localStorage, or undefined when there is no window (server render) or the browser refuses
 * access. Some browsers throw a SecurityError from the `window.localStorage` getter itself, not only from
 * getItem/setItem, so the lookup has to be guarded too.
 */
export function getBrowserStorage(): StorageLike | undefined {
  try {
    return typeof window === "undefined" ? undefined : window.localStorage;
  } catch {
    return undefined;
  }
}

/**
 * The later of two last-seen times. A missing or unparseable one counts as "nothing seen", so the other wins.
 * Lets a dismissal kept in memory count even when it could not be written to storage.
 */
export function laterTimestamp(a: string | null, b: string | null): string | null {
  const timeA = a === null ? NaN : Date.parse(a);
  const timeB = b === null ? NaN : Date.parse(b);
  if (Number.isNaN(timeA)) return Number.isNaN(timeB) ? null : b;
  if (Number.isNaN(timeB)) return a;
  return timeB > timeA ? b : a;
}

/** The stored last-seen time, or null when there is none or storage is unavailable. */
export function readLastSeen(storage: StorageLike | undefined): string | null {
  try {
    return storage?.getItem(LAST_SEEN_STORAGE_KEY) ?? null;
  } catch {
    return null;
  }
}

/** Remembers that the user has seen everything up to `createdAt`. Silently does nothing without storage. */
export function writeLastSeen(storage: StorageLike | undefined, createdAt: string | null): void {
  if (!createdAt) return;
  try {
    storage?.setItem(LAST_SEEN_STORAGE_KEY, createdAt);
  } catch {
    // Storage is full or blocked: the popup may show again next time, which is harmless.
  }
}

/** The popup's headline. */
export function popupMessage(count: number): string {
  return count === 1 ? "1 new job role needs review" : `${count} new job roles need review`;
}

/** Whether `pathname` is the page that lists the suggestions (or anything under it). */
export function isOccupationKpiPath(pathname: string | null): boolean {
  return pathname === OCCUPATION_KPI_PATH || (pathname?.startsWith(`${OCCUPATION_KPI_PATH}/`) ?? false);
}

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;
const DAY = 24 * HOUR;

/** "just now", "5 minutes ago", "3 hours ago", "2 days ago", or the date for anything older than 30 days. */
export function formatRelativeTime(iso: string, now: number = Date.now()): string {
  const then = Date.parse(iso);
  if (Number.isNaN(then)) return "";
  const elapsed = Math.max(0, now - then);
  const plural = (n: number, unit: string) => `${n} ${unit}${n === 1 ? "" : "s"} ago`;

  if (elapsed < MINUTE) return "just now";
  if (elapsed < HOUR) return plural(Math.floor(elapsed / MINUTE), "minute");
  if (elapsed < DAY) return plural(Math.floor(elapsed / HOUR), "hour");
  if (elapsed < 30 * DAY) return plural(Math.floor(elapsed / DAY), "day");
  return new Date(then).toISOString().slice(0, 10);
}

/**
 * Whether the user may do something that needs `scope` (one of the suggestion scopes, or any
 * permission string). Fails closed: unless the permissions have loaded, nothing is allowed. The
 * backend enforces the same scope; this only decides what the UI shows.
 */
export function canUseScope(granted: GrantedPermissions | null, scope: string): boolean {
  return granted?.status === PERMISSION_STATUS.ready && granted.can(scope);
}

export const canReadSuggestions = (granted: GrantedPermissions | null) =>
  canUseScope(granted, OCCUPATION_SUGGESTION_SCOPES.read);

export const canRejectSuggestions = (granted: GrantedPermissions | null) =>
  canUseScope(granted, OCCUPATION_SUGGESTION_SCOPES.delete);
