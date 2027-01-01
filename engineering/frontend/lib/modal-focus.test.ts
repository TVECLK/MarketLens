import { describe, expect, it } from "vitest";
import { trappedFocusIndex } from "@/lib/modal-focus";

describe("trappedFocusIndex", () => {
  it("lets the browser move focus between elements inside the modal", () => {
    expect(trappedFocusIndex(4, 1, false)).toBeNull();
    expect(trappedFocusIndex(4, 2, true)).toBeNull();
  });

  it("wraps from the last element to the first on Tab", () => {
    expect(trappedFocusIndex(4, 3, false)).toBe(0);
  });

  it("wraps from the first element to the last on Shift+Tab", () => {
    expect(trappedFocusIndex(4, 0, true)).toBe(3);
  });

  it("pulls focus in when it is outside the focusable elements", () => {
    expect(trappedFocusIndex(4, -1, false)).toBe(0);
    expect(trappedFocusIndex(4, -1, true)).toBe(3);
  });

  it("does nothing when the modal has no focusable elements", () => {
    expect(trappedFocusIndex(0, -1, false)).toBeNull();
  });

  it("keeps focus on a lone element", () => {
    expect(trappedFocusIndex(1, 0, false)).toBe(0);
    expect(trappedFocusIndex(1, 0, true)).toBe(0);
  });
});
