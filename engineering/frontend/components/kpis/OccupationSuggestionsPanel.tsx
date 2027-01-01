"use client";

import { useContext, useEffect, useState } from "react";
import { PlusCircleIcon, XCircleIcon } from "@heroicons/react/24/outline";
import { GrantedPermissionsContext } from "@/components/kpis/PermissionsProvider";
import AddOccupationGroupDialog from "@/components/kpis/AddOccupationGroupDialog";
import ConfirmDeleteModal from "@/components/kpis/ConfirmDeleteModal";
import Toast from "@/components/kpis/Toast";
import { useActionPermissions } from "@/hooks/use-action-permissions";
import { useFlashToast } from "@/hooks/use-flash-toast";
import { useOccupationSuggestions, useRejectOccupationSuggestion } from "@/hooks/use-occupation-suggestions";
import { PERMISSION_MESSAGES } from "@/lib/action-permissions";
import { getErrorMessage } from "@/lib/errors";
import {
  canReadSuggestions,
  canRejectSuggestions,
  formatRelativeTime,
  getBrowserStorage,
  latestCreatedAt,
  writeLastSeen,
} from "@/lib/occupation-suggestions";
import { CRUD_ACTIONS, RESOURCE_SCOPES } from "@/lib/scopes";
import type { OccupationSuggestion } from "@/types/kpi";

const ICON_BUTTON =
  "cursor-pointer p-1.5 rounded-full transition-all disabled:opacity-40 disabled:cursor-not-allowed";

/**
 * The job roles that crawled ads mention but the occupation classification doesn't have yet, above
 * the occupation hierarchy. Each can be added as an occupation group (a dialog asks where it goes)
 * or rejected. Shows nothing when there are none, or to a user who may not read them.
 * Must be used under `PermissionsProvider`.
 */
export default function OccupationSuggestionsPanel() {
  const granted = useContext(GrantedPermissionsContext);
  const mayRead = canReadSuggestions(granted);
  const mayReject = canRejectSuggestions(granted);
  const mayAdd = useActionPermissions(RESOURCE_SCOPES.occupationGroups).allowed[CRUD_ACTIONS.create];

  const { data, isError, error } = useOccupationSuggestions(mayRead);
  const rejectMut = useRejectOccupationSuggestion();
  const { toast, flashToast } = useFlashToast();
  const [adding, setAdding] = useState<OccupationSuggestion | null>(null);
  const [rejecting, setRejecting] = useState<OccupationSuggestion | null>(null);
  const [rejectError, setRejectError] = useState<string | null>(null);

  const suggestions = data?.suggestions ?? [];

  // Being on this page counts as having seen the list, so the popup stays quiet until a newer role.
  const newest = latestCreatedAt(suggestions);
  useEffect(() => {
    writeLastSeen(getBrowserStorage(), newest);
  }, [newest]);

  if (!mayRead) return null;
  // Only a load that has nothing to show is an error: if a background refresh fails, the list the user already
  // has (and any dialog they are filling in) stays on screen.
  const loadFailed = isError && !data;

  const confirmReject = () => {
    if (!rejecting) return;
    setRejectError(null);
    rejectMut.mutate(rejecting.id, {
      onSuccess: () => {
        flashToast(`Rejected "${rejecting.name}"`);
        setRejecting(null);
      },
      onError: (err) => setRejectError(getErrorMessage(err, "Failed to reject the job role.")),
    });
  };

  const addTitle = mayAdd ? "Add as an occupation group" : PERMISSION_MESSAGES.denied([CRUD_ACTIONS.create], "occupation group");
  const rejectTitle = mayReject ? "Reject" : "You don't have permission to reject new job roles.";

  const dialogs = (
    <>
      {adding && (
        <AddOccupationGroupDialog
          suggestion={adding}
          onCancel={() => setAdding(null)}
          onAdded={(name) => {
            setAdding(null);
            flashToast(`Added "${name}" to the occupation classification`);
          }}
        />
      )}

      {rejecting && (
        <ConfirmDeleteModal
          title={`Reject "${rejecting.name}"?`}
          onCancel={() => setRejecting(null)}
          onConfirm={confirmReject}
          isPending={rejectMut.isPending}
          confirmLabel="Reject"
          pendingLabel="Rejecting..."
        >
          <p>
            The role is removed from this list. If a later crawl finds job ads with this role again, it will
            appear here again.
          </p>
          {rejectError && <p className="font-bold text-red-500 mt-2">{rejectError}</p>}
        </ConfirmDeleteModal>
      )}

      <Toast message={toast} />
    </>
  );

  return (
    <>
      {loadFailed ? (
        <div className="p-4 pb-0">
          <p className="text-[11px] font-bold text-red-500">{getErrorMessage(error, "Failed to load new job roles.")}</p>
        </div>
      ) : suggestions.length > 0 ? (
        <section className="p-4 pb-0" aria-labelledby="new-job-roles-heading">
          <div className="bg-white rounded-md shadow-sm ring-1 ring-blue-200">
            <div className="p-3 border-b border-gray-100">
              <h3 id="new-job-roles-heading" className="flex items-center gap-2 text-sm font-black text-gray-900">
                New job roles found
                <span className="text-[10px] font-black bg-blue-50 text-blue-700 rounded-full px-2 py-0.5">
                  {suggestions.length}
                </span>
              </h3>
              <p className="text-xs text-gray-400 mt-1">
                These roles appear in crawled job ads but are not in the occupation classification. Jobs with these
                roles are not saved until the role is added.
              </p>
            </div>

            <ul className="divide-y divide-gray-100 max-h-72 overflow-y-auto">
              {suggestions.map((s) => (
                <li key={s.id} className="flex items-center justify-between gap-3 px-3 py-2">
                  <div className="min-w-0">
                    <p className="text-xs font-bold text-gray-800 truncate">{s.name}</p>
                    <p className="text-[11px] text-gray-400">Found {formatRelativeTime(s.created_at)}</p>
                  </div>
                  <div className="flex items-center gap-1 shrink-0">
                    <button
                      type="button"
                      onClick={() => setAdding(s)}
                      disabled={!mayAdd}
                      title={addTitle}
                      aria-label={`Add ${s.name} as an occupation group`}
                      className={`${ICON_BUTTON} text-[#005A9C] hover:bg-blue-50`}
                    >
                      <PlusCircleIcon className="w-5 h-5" />
                    </button>
                    <button
                      type="button"
                      onClick={() => {
                        setRejectError(null);
                        setRejecting(s);
                      }}
                      disabled={!mayReject}
                      title={rejectTitle}
                      aria-label={`Reject ${s.name}`}
                      className={`${ICON_BUTTON} text-red-500 hover:bg-red-50`}
                    >
                      <XCircleIcon className="w-5 h-5" />
                    </button>
                  </div>
                </li>
              ))}
            </ul>
          </div>
        </section>
      ) : null}

      {/* Outside the list states above, so an open dialog survives the list emptying or a failed refresh. */}
      {dialogs}
    </>
  );
}
