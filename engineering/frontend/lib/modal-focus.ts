/** Elements a keyboard user can Tab to. Disabled controls and tabindex="-1" are skipped. */
export const FOCUSABLE_SELECTOR = [
  "a[href]",
  "button:not([disabled])",
  "input:not([disabled]):not([type='hidden'])",
  "select:not([disabled])",
  "textarea:not([disabled])",
  "[tabindex]:not([tabindex='-1'])",
].join(",");

/**
 * Where Tab (or Shift+Tab) should send focus so it stays inside a modal.
 * `current` is the index of the focused element among the modal's `count` focusable elements, or -1 when focus
 * is outside them (on the modal itself or somewhere else). Returns the index to focus, or null to let the
 * browser move focus normally because it stays inside.
 */
export function trappedFocusIndex(count: number, current: number, shiftKey: boolean): number | null {
  if (count === 0) return null;
  if (current === -1) return shiftKey ? count - 1 : 0;
  if (shiftKey && current === 0) return count - 1;
  if (!shiftKey && current === count - 1) return 0;
  return null;
}
