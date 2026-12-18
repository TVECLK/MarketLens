"use client";

import { useState, type FormEvent } from "react";
import { useMajorGroups, useCreateOccupationGroup } from "@/hooks/use-kpi";
import { useOptionalAdminHierarchyChildren } from "@/hooks/use-admin-hierarchy-children";
import { useRefreshOccupationSuggestions } from "@/hooks/use-occupation-suggestions";
import { getErrorMessage } from "@/lib/errors";
import { THEME } from "@/lib/theme";
import type { HierarchyRow, OccupationSuggestion } from "@/types/kpi";

interface AddOccupationGroupDialogProps {
  /** The job role being added. Its name is the starting value of the new group's name. */
  suggestion: OccupationSuggestion;
  onCancel: () => void;
  onAdded: (name: string) => void;
}

interface LevelSelectProps {
  id: string;
  label: string;
  rows: readonly { id: number; name: string; code: string }[] | undefined;
  value: number | null;
  onChange: (id: number | null) => void;
  /** Off until the level above has been chosen. */
  enabled: boolean;
  isLoading: boolean;
  isError: boolean;
}

function LevelSelect({ id, label, rows, value, onChange, enabled, isLoading, isError }: LevelSelectProps) {
  const empty = enabled && !isLoading && !isError && (rows?.length ?? 0) === 0;
  const placeholder = !enabled
    ? `Choose the level above first`
    : isLoading
      ? "Loading..."
      : isError
        ? "Failed to load"
        : empty
          ? "Nothing here yet"
          : `Select ${label.toLowerCase()}`;

  return (
    <div>
      <label htmlFor={id} className={THEME.form.label}>
        {label}
      </label>
      <select
        id={id}
        value={value ?? ""}
        onChange={(e) => onChange(e.target.value ? Number(e.target.value) : null)}
        disabled={!enabled || isLoading || isError || empty}
        className={`${THEME.form.input} disabled:cursor-not-allowed disabled:opacity-60`}
      >
        <option value="">{placeholder}</option>
        {rows?.map((row) => (
          <option key={row.id} value={row.id}>
            {row.code} — {row.name}
          </option>
        ))}
      </select>
    </div>
  );
}

/**
 * Adds a suggested job role as an occupation group. Only occupation groups can be added, so the
 * admin picks where it goes by choosing a major, sub major, minor and unit group in turn, then
 * confirms the name and gives a code. The suggestion is deleted by the backend in the same request.
 */
export default function AddOccupationGroupDialog({ suggestion, onCancel, onAdded }: AddOccupationGroupDialogProps) {
  const [majorId, setMajorId] = useState<number | null>(null);
  const [subMajorId, setSubMajorId] = useState<number | null>(null);
  const [minorId, setMinorId] = useState<number | null>(null);
  const [unitId, setUnitId] = useState<number | null>(null);
  const [name, setName] = useState(suggestion.name);
  const [code, setCode] = useState("");
  const [error, setError] = useState<string | null>(null);

  const majorsQ = useMajorGroups();
  const subMajorsQ = useOptionalAdminHierarchyChildren("occupation", 0, majorId);
  const minorsQ = useOptionalAdminHierarchyChildren("occupation", 1, subMajorId);
  const unitsQ = useOptionalAdminHierarchyChildren("occupation", 2, minorId);
  // The groups already under the chosen unit group: shows what exists and how codes are written.
  const siblingsQ = useOptionalAdminHierarchyChildren("occupation", 3, unitId);

  const createMut = useCreateOccupationGroup();
  const refreshSuggestions = useRefreshOccupationSuggestions();

  // Choosing a level clears everything below it, since those choices belonged to the old parent.
  const pickMajor = (id: number | null) => {
    setMajorId(id);
    setSubMajorId(null);
    setMinorId(null);
    setUnitId(null);
  };
  const pickSubMajor = (id: number | null) => {
    setSubMajorId(id);
    setMinorId(null);
    setUnitId(null);
  };
  const pickMinor = (id: number | null) => {
    setMinorId(id);
    setUnitId(null);
  };

  function handleSubmit(e: FormEvent) {
    e.preventDefault();
    const trimmedName = name.trim();
    const trimmedCode = code.trim();

    if (unitId === null) return setError("Choose the unit group this role belongs to.");
    if (!trimmedName) return setError("Occupation group name is required.");
    if (!trimmedCode) return setError("Occupation group code is required.");
    setError(null);

    createMut.mutate(
      { unit_group_id: unitId, name: trimmedName, code: trimmedCode, suggestion_id: suggestion.id },
      {
        onSuccess: () => {
          refreshSuggestions();
          onAdded(trimmedName);
        },
        onError: (err) => {
          setError(getErrorMessage(err, "Failed to add the occupation group."));
          // Another admin may have added or rejected this role already; keep the list honest.
          refreshSuggestions();
        },
      },
    );
  }

  const siblings: HierarchyRow[] = siblingsQ.data ?? [];

  return (
    <div className="fixed inset-0 bg-black/40 flex items-center justify-center z-50 px-4">
      <form
        onSubmit={handleSubmit}
        role="dialog"
        aria-modal="true"
        aria-labelledby="add-occupation-group-title"
        className="bg-white rounded-xl shadow-xl max-w-md w-full p-6 space-y-4 max-h-[90vh] overflow-y-auto"
      >
        <div>
          <h3 id="add-occupation-group-title" className="text-sm font-black text-gray-900">
            Add &ldquo;{suggestion.name}&rdquo; as an occupation group
          </h3>
          <p className="text-xs text-gray-400 mt-1">Choose where it belongs, starting from the major group.</p>
        </div>

        <LevelSelect
          id="add-og-major"
          label="Major Group"
          rows={majorsQ.data?.major_groups}
          value={majorId}
          onChange={pickMajor}
          enabled
          isLoading={majorsQ.isLoading}
          isError={majorsQ.isError}
        />
        <LevelSelect
          id="add-og-sub-major"
          label="Sub Major Group"
          rows={subMajorsQ.data}
          value={subMajorId}
          onChange={pickSubMajor}
          enabled={majorId !== null}
          isLoading={subMajorsQ.isLoading}
          isError={subMajorsQ.isError}
        />
        <LevelSelect
          id="add-og-minor"
          label="Minor Group"
          rows={minorsQ.data}
          value={minorId}
          onChange={pickMinor}
          enabled={subMajorId !== null}
          isLoading={minorsQ.isLoading}
          isError={minorsQ.isError}
        />
        <LevelSelect
          id="add-og-unit"
          label="Unit Group"
          rows={unitsQ.data}
          value={unitId}
          onChange={setUnitId}
          enabled={minorId !== null}
          isLoading={unitsQ.isLoading}
          isError={unitsQ.isError}
        />

        {unitId !== null && (
          <div>
            <span className={THEME.form.label}>Already under this unit group</span>
            <p className="text-xs text-gray-600 bg-gray-100 rounded-lg p-2.5">
              {siblingsQ.isLoading
                ? "Loading..."
                : siblings.length === 0
                  ? "No occupation groups yet."
                  : siblings.map((s) => `${s.code} — ${s.name}`).join("; ")}
            </p>
          </div>
        )}

        <div>
          <label htmlFor="add-og-name" className={THEME.form.label}>
            Occupation Group Name
          </label>
          <input id="add-og-name" value={name} onChange={(e) => setName(e.target.value)} className={THEME.form.input} />
        </div>
        <div>
          <label htmlFor="add-og-code" className={THEME.form.label}>
            Code
          </label>
          <input
            id="add-og-code"
            value={code}
            onChange={(e) => setCode(e.target.value)}
            placeholder="e.g. 251201"
            className={THEME.form.input}
          />
        </div>

        {error && <p className="text-[11px] font-bold text-red-500">{error}</p>}

        <div className="flex justify-end gap-2 pt-2">
          <button
            type="button"
            onClick={onCancel}
            className={`cursor-pointer text-xs font-bold ${THEME.buttonSecondary} px-4 py-2 rounded-full transition-all`}
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={createMut.isPending}
            className={`cursor-pointer text-xs font-bold ${THEME.button} px-4 py-2 rounded-full transition-all disabled:opacity-50 disabled:cursor-not-allowed`}
          >
            {createMut.isPending ? "Adding..." : "Add Occupation Group"}
          </button>
        </div>
      </form>
    </div>
  );
}
