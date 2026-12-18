import type { ReactNode } from "react";
import { XMarkIcon } from "@heroicons/react/16/solid";
import { THEME } from "@/lib/theme";

interface ConfirmDeleteModalProps {
  title: string;
  children: ReactNode;
  onCancel: () => void;
  onConfirm: () => void;
  isPending: boolean;
  /** The confirm button's text, and its text while pending. Default to "Delete" / "Deleting...". */
  confirmLabel?: string;
  pendingLabel?: string;
}

export default function ConfirmDeleteModal({
  title,
  children,
  onCancel,
  onConfirm,
  isPending,
  confirmLabel = "Delete",
  pendingLabel = "Deleting...",
}: ConfirmDeleteModalProps) {
  return (
    <div className="fixed inset-0 bg-black/40 flex items-center justify-center z-50 px-4">
      <div className="bg-white rounded-xl shadow-xl max-w-sm w-full p-6">
        <div className="flex items-start justify-between gap-4">
          <h3 className="text-sm font-black text-gray-900">{title}</h3>
          <button
            type="button"
            onClick={onCancel}
            aria-label="Close"
            className="cursor-pointer -mt-1 -mr-1 p-1 rounded-full text-gray-400 hover:text-gray-700 hover:bg-gray-100 transition-all"
          >
            <XMarkIcon className="w-4 h-4" />
          </button>
        </div>
        <div className="text-xs text-gray-500 mt-2">{children}</div>
        <div className="flex justify-end gap-2 mt-6">
          <button
            onClick={onCancel}
            className={`cursor-pointer text-xs font-bold ${THEME.buttonSecondary} px-4 py-2 rounded-full transition-all`}
          >
            Cancel
          </button>
          <button
            onClick={onConfirm}
            disabled={isPending}
            className="cursor-pointer text-xs font-bold text-white bg-red-600 hover:bg-red-700 px-4 py-2 rounded-full transition-all disabled:opacity-50 disabled:cursor-not-allowed"
          >
            {isPending ? pendingLabel : confirmLabel}
          </button>
        </div>
      </div>
    </div>
  );
}
