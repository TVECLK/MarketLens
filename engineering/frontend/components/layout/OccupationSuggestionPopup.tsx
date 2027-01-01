"use client";

import { useState } from "react";
import Link from "next/link";
import { usePathname } from "next/navigation";
import { useGrantedPermissions, useThunderID } from "@thunderid/nextjs";
import { BellAlertIcon } from "@heroicons/react/24/outline";
import { XMarkIcon } from "@heroicons/react/16/solid";
import { resolvePermissionStatus } from "@/lib/action-permissions";
import {
  canReadSuggestions,
  hasUnseenSuggestions,
  getBrowserStorage,
  isOccupationKpiPath,
  laterTimestamp,
  latestCreatedAt,
  OCCUPATION_KPI_PATH,
  popupMessage,
  readLastSeen,
  writeLastSeen,
} from "@/lib/occupation-suggestions";
import { useOccupationSuggestions } from "@/hooks/use-occupation-suggestions";

/**
 * A notice in the bottom-right corner when crawled ads mention job roles the occupation
 * classification doesn't have yet, linking to the page where an admin adds or rejects them.
 *
 * It is orange, unlike the blue app chrome, so it stands out as something that needs attention.
 *
 * It shows only for roles newer than the last one the user was told about (kept in this browser), so
 * closing it, or opening the page, silences it until a newer role is found. It never shows on the
 * occupation page itself, which lists the roles. Rendered only for signed-in users with KPI access.
 */
export default function OccupationSuggestionPopup() {
  const pathname = usePathname();
  const { isSignedIn } = useThunderID();
  const { can, isLoading, permissions } = useGrantedPermissions();
  // What the user dismissed this session. Kept here as well as in storage, so dismissing still works when
  // storage is blocked or full and the write is lost.
  const [dismissedAt, setDismissedAt] = useState<string | null>(null);

  const mayRead = canReadSuggestions({ status: resolvePermissionStatus(!!isSignedIn, isLoading, permissions), can });
  const { data } = useOccupationSuggestions(mayRead);

  const suggestions = data?.suggestions ?? [];
  const storage = getBrowserStorage();
  const visible =
    mayRead && !isOccupationKpiPath(pathname) && hasUnseenSuggestions(suggestions, laterTimestamp(readLastSeen(storage), dismissedAt));
  if (!visible) return null;

  const dismiss = () => {
    const newest = latestCreatedAt(suggestions);
    writeLastSeen(storage, newest);
    setDismissedAt(newest);
  };

  return (
    <div
      role="status"
      aria-live="polite"
      className="fixed bottom-6 right-6 z-40 w-80 bg-orange-50 rounded-xl shadow-lg ring-1 ring-orange-300 border-l-4 border-orange-500 p-4"
    >
      <div className="flex items-start gap-3">
        <BellAlertIcon className="w-5 h-5 text-orange-600 shrink-0 mt-0.5" aria-hidden="true" />
        <div className="flex-1 min-w-0">
          <p className="text-xs font-black text-orange-950">{popupMessage(suggestions.length)}</p>
          <p className="text-[11px] text-orange-900 mt-1">
            Crawled job ads mention roles that are not in the occupation classification yet.
          </p>
          <Link
            href={OCCUPATION_KPI_PATH}
            onClick={dismiss}
            className="inline-block mt-3 text-xs font-bold text-white bg-orange-700 hover:bg-orange-800 px-4 py-2 rounded-full transition-all"
          >
            Review
          </Link>
        </div>
        <button
          type="button"
          onClick={dismiss}
          aria-label="Dismiss"
          className="cursor-pointer -mt-1 -mr-1 p-1 rounded-full text-orange-700 hover:text-orange-900 hover:bg-orange-100 transition-all"
        >
          <XMarkIcon className="w-4 h-4" />
        </button>
      </div>
    </div>
  );
}
