"use client";

import { useEffect, useRef, type RefObject } from "react";
import { FOCUSABLE_SELECTOR, trappedFocusIndex } from "@/lib/modal-focus";

/**
 * Focus handling for a modal dialog, which `aria-modal` alone does not provide:
 * - on open, focus moves to the control marked `data-autofocus`, or else the first control inside the dialog;
 * - Tab and Shift+Tab stay inside it, so the page behind cannot be reached;
 * - Escape calls `onEscape`;
 * - on close, focus goes back to what had it before the dialog opened.
 * Attach the returned ref to the dialog's root element, which should also have tabIndex={-1}.
 */
export function useModalFocus<T extends HTMLElement>(onEscape?: () => void): RefObject<T | null> {
  const ref = useRef<T>(null);
  const onEscapeRef = useRef(onEscape);
  useEffect(() => {
    onEscapeRef.current = onEscape;
  });

  useEffect(() => {
    const dialog = ref.current;
    if (!dialog) return;
    const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    const focusable = () => Array.from(dialog.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR));

    (dialog.querySelector<HTMLElement>("[data-autofocus]") ?? focusable()[0] ?? dialog).focus();

    function onKeyDown(e: KeyboardEvent) {
      if (e.key === "Escape") {
        e.preventDefault();
        onEscapeRef.current?.();
        return;
      }
      if (e.key !== "Tab") return;
      const items = focusable();
      const target = trappedFocusIndex(items.length, items.indexOf(document.activeElement as HTMLElement), e.shiftKey);
      if (target !== null) {
        e.preventDefault();
        items[target].focus();
      } else if (items.length === 0) {
        e.preventDefault();
      }
    }
    dialog.addEventListener("keydown", onKeyDown);
    return () => {
      dialog.removeEventListener("keydown", onKeyDown);
      // The opener may be gone (e.g. its row was removed after the add), in which case there is nothing to restore.
      if (opener?.isConnected) opener.focus();
    };
  }, []);

  return ref;
}
