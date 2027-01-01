import { afterEach, describe, expect, it, vi } from "vitest";
import { PERMISSION_STATUS, type GrantedPermissions } from "@/lib/action-permissions";
import {
  canReadSuggestions,
  canRejectSuggestions,
  canUseScope,
  formatRelativeTime,
  getBrowserStorage,
  hasUnseenSuggestions,
  isOccupationKpiPath,
  laterTimestamp,
  LAST_SEEN_STORAGE_KEY,
  latestCreatedAt,
  popupMessage,
  readLastSeen,
  writeLastSeen,
  type StorageLike,
} from "@/lib/occupation-suggestions";
import type { OccupationSuggestion } from "@/types/kpi";

const suggestion = (id: number, created_at: string): OccupationSuggestion => ({
  id,
  name: `Role ${id}`,
  created_at,
  updated_at: created_at,
});

const memoryStorage = (initial: Record<string, string> = {}): StorageLike & { data: Record<string, string> } => {
  const data = { ...initial };
  return {
    data,
    getItem: (key) => data[key] ?? null,
    setItem: (key, value) => {
      data[key] = value;
    },
  };
};

describe("latestCreatedAt", () => {
  it("is null for no suggestions", () => {
    expect(latestCreatedAt([])).toBeNull();
  });

  it("returns the newest created_at, whatever the order", () => {
    const list = [
      suggestion(1, "2026-12-01T10:00:00Z"),
      suggestion(2, "2026-12-03T10:00:00Z"),
      suggestion(3, "2026-12-02T10:00:00Z"),
    ];
    expect(latestCreatedAt(list)).toBe("2026-12-03T10:00:00Z");
  });

  it("compares times, not strings (different offsets)", () => {
    const list = [suggestion(1, "2026-12-01T23:00:00+05:30"), suggestion(2, "2026-12-01T20:00:00Z")];
    // 23:00+05:30 is 17:30Z, so the second one is newer.
    expect(latestCreatedAt(list)).toBe("2026-12-01T20:00:00Z");
  });

  it("skips unparseable timestamps", () => {
    expect(latestCreatedAt([suggestion(1, "garbage"), suggestion(2, "2026-12-01T00:00:00Z")])).toBe("2026-12-01T00:00:00Z");
    expect(latestCreatedAt([suggestion(1, "garbage")])).toBeNull();
  });
});

describe("hasUnseenSuggestions", () => {
  const list = [suggestion(1, "2026-12-01T10:00:00Z"), suggestion(2, "2026-12-02T10:00:00Z")];

  it("is false with no suggestions, seen or not", () => {
    expect(hasUnseenSuggestions([], null)).toBe(false);
    expect(hasUnseenSuggestions([], "2026-12-01T00:00:00Z")).toBe(false);
  });

  it("is true for any suggestion when nothing was seen yet", () => {
    expect(hasUnseenSuggestions(list, null)).toBe(true);
  });

  it("is true when something is newer than the last seen time", () => {
    expect(hasUnseenSuggestions(list, "2026-12-01T10:00:00Z")).toBe(true);
  });

  it("is false once the newest one has been seen", () => {
    expect(hasUnseenSuggestions(list, "2026-12-02T10:00:00Z")).toBe(false);
    expect(hasUnseenSuggestions(list, "2026-12-09T00:00:00Z")).toBe(false);
  });

  it("treats an unreadable stored value as nothing seen", () => {
    expect(hasUnseenSuggestions(list, "not a date")).toBe(true);
  });

  it("a rejected role that comes back later counts as new", () => {
    const seen = latestCreatedAt(list);
    const returned = [...list, suggestion(3, "2026-12-05T10:00:00Z")];
    expect(hasUnseenSuggestions(returned, seen)).toBe(true);
  });
});

describe("readLastSeen / writeLastSeen", () => {
  it("round-trips through storage", () => {
    const storage = memoryStorage();
    expect(readLastSeen(storage)).toBeNull();
    writeLastSeen(storage, "2026-12-02T10:00:00Z");
    expect(readLastSeen(storage)).toBe("2026-12-02T10:00:00Z");
    expect(storage.data[LAST_SEEN_STORAGE_KEY]).toBe("2026-12-02T10:00:00Z");
  });

  it("does not write when there is nothing to remember", () => {
    const storage = memoryStorage();
    writeLastSeen(storage, null);
    expect(storage.data).toEqual({});
  });

  it("works without storage", () => {
    expect(readLastSeen(undefined)).toBeNull();
    expect(() => writeLastSeen(undefined, "2026-12-02T10:00:00Z")).not.toThrow();
  });

  it("survives a storage that throws", () => {
    const broken: StorageLike = {
      getItem: () => {
        throw new Error("blocked");
      },
      setItem: () => {
        throw new Error("full");
      },
    };
    expect(readLastSeen(broken)).toBeNull();
    expect(() => writeLastSeen(broken, "2026-12-02T10:00:00Z")).not.toThrow();
  });
});

describe("popupMessage", () => {
  it("is singular for one and plural otherwise", () => {
    expect(popupMessage(1)).toBe("1 new job role needs review");
    expect(popupMessage(3)).toBe("3 new job roles need review");
  });
});

describe("isOccupationKpiPath", () => {
  it("matches the page and anything under it, not look-alikes", () => {
    expect(isOccupationKpiPath("/kpis/occupation")).toBe(true);
    expect(isOccupationKpiPath("/kpis/occupation/x")).toBe(true);
    expect(isOccupationKpiPath("/kpis/occupations")).toBe(false);
    expect(isOccupationKpiPath("/kpis/industry")).toBe(false);
    expect(isOccupationKpiPath("/")).toBe(false);
    expect(isOccupationKpiPath(null)).toBe(false);
  });
});

describe("formatRelativeTime", () => {
  const now = Date.parse("2026-12-18T12:00:00Z");
  const ago = (ms: number) => new Date(now - ms).toISOString();

  it("describes recent times in the largest whole unit", () => {
    expect(formatRelativeTime(ago(10_000), now)).toBe("just now");
    expect(formatRelativeTime(ago(60_000), now)).toBe("1 minute ago");
    expect(formatRelativeTime(ago(5 * 60_000), now)).toBe("5 minutes ago");
    expect(formatRelativeTime(ago(60 * 60_000), now)).toBe("1 hour ago");
    expect(formatRelativeTime(ago(3 * 3_600_000), now)).toBe("3 hours ago");
    expect(formatRelativeTime(ago(24 * 3_600_000), now)).toBe("1 day ago");
    expect(formatRelativeTime(ago(10 * 86_400_000), now)).toBe("10 days ago");
  });

  it("shows the date for anything older than 30 days", () => {
    expect(formatRelativeTime("2026-10-01T08:00:00Z", now)).toBe("2026-10-01");
  });

  it("treats a time in the future as just now", () => {
    expect(formatRelativeTime(new Date(now + 5 * 60_000).toISOString(), now)).toBe("just now");
  });

  it("is empty for an invalid date", () => {
    expect(formatRelativeTime("nope", now)).toBe("");
  });
});

describe("canUseScope", () => {
  const granted = (status: GrantedPermissions["status"], scopes: string[]): GrantedPermissions => ({
    status,
    can: (permission) => scopes.includes(permission),
  });

  it("allows a granted scope once permissions are ready", () => {
    const g = granted(PERMISSION_STATUS.ready, ["occupation-suggestions:read"]);
    expect(canUseScope(g, "occupation-suggestions:read")).toBe(true);
    expect(canReadSuggestions(g)).toBe(true);
  });

  it("refuses a scope that was not granted", () => {
    const g = granted(PERMISSION_STATUS.ready, ["occupation-suggestions:read"]);
    expect(canRejectSuggestions(g)).toBe(false);
  });

  it("fails closed while loading or when permissions are unavailable, even for a granted scope", () => {
    for (const status of [PERMISSION_STATUS.loading, PERMISSION_STATUS.unavailable]) {
      expect(canReadSuggestions(granted(status, ["occupation-suggestions:read"]))).toBe(false);
    }
  });

  it("refuses everything without a permissions provider", () => {
    expect(canReadSuggestions(null)).toBe(false);
    expect(canRejectSuggestions(null)).toBe(false);
  });
});

describe("getBrowserStorage", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("is undefined when there is no window", () => {
    vi.stubGlobal("window", undefined);
    expect(getBrowserStorage()).toBeUndefined();
  });

  it("returns the window's localStorage", () => {
    const storage = memoryStorage();
    vi.stubGlobal("window", { localStorage: storage });
    expect(getBrowserStorage()).toBe(storage);
  });

  it("is undefined, not an error, when the browser refuses access to localStorage", () => {
    vi.stubGlobal("window", {
      get localStorage(): Storage {
        throw new DOMException("The operation is insecure.", "SecurityError");
      },
    });
    expect(() => getBrowserStorage()).not.toThrow();
    expect(getBrowserStorage()).toBeUndefined();
  });

  it("lets readLastSeen and writeLastSeen carry on without storage", () => {
    vi.stubGlobal("window", {
      get localStorage(): Storage {
        throw new DOMException("The operation is insecure.", "SecurityError");
      },
    });
    expect(readLastSeen(getBrowserStorage())).toBeNull();
    expect(() => writeLastSeen(getBrowserStorage(), "2026-12-02T10:00:00Z")).not.toThrow();
  });
});

describe("laterTimestamp", () => {
  const early = "2026-12-01T10:00:00Z";
  const late = "2026-12-02T10:00:00Z";

  it("returns the later of two times, whatever the order", () => {
    expect(laterTimestamp(early, late)).toBe(late);
    expect(laterTimestamp(late, early)).toBe(late);
  });

  it("returns the one that exists when the other is missing or unparseable", () => {
    expect(laterTimestamp(null, early)).toBe(early);
    expect(laterTimestamp(early, null)).toBe(early);
    expect(laterTimestamp("not a date", early)).toBe(early);
    expect(laterTimestamp(early, "not a date")).toBe(early);
  });

  it("is null when neither is usable", () => {
    expect(laterTimestamp(null, null)).toBeNull();
    expect(laterTimestamp("not a date", null)).toBeNull();
  });

  it("makes a dismissal count without storage, and still lets a newer role notify", () => {
    const suggestions = [suggestion(1, early), suggestion(2, late)];
    // Storage lost the write, but the dismissal of the newest role is held in memory.
    const seen = laterTimestamp(readLastSeen(undefined), late);
    expect(hasUnseenSuggestions(suggestions, seen)).toBe(false);
    expect(hasUnseenSuggestions([...suggestions, suggestion(3, "2026-12-03T10:00:00Z")], seen)).toBe(true);
  });
});
