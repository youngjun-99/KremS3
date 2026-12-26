import { describe, expect, it } from "vitest";
import {
  formatAbsolute,
  formatBytes,
  formatCompact,
  formatCount,
  formatDuration,
  formatPercent,
  formatRelative,
  meterLevel,
  ratio,
} from "./format";

const KiB = 1024;
const MiB = KiB * 1024;
const GiB = MiB * 1024;

describe("formatBytes (IEC)", () => {
  it.each([
    [0, "0 B"],
    [1, "1 B"],
    [1023, "1023 B"],
    [1024, "1.0 KiB"],
    [1536, "1.5 KiB"],
    [100 * KiB, "100 KiB"],
    [1023.7 * KiB, "1.0 MiB"],
    [120 * MiB, "120 MiB"],
    [9.5 * GiB, "9.5 GiB"],
    [5 * GiB, "5.0 GiB"],
    [2 * 1024 * GiB, "2.0 TiB"],
    [-2048, "-2.0 KiB"],
    [99.96 * KiB, "100 KiB"],
  ])("%d → %s", (n, want) => {
    expect(formatBytes(n)).toBe(want);
  });

  it("renders non-finite input as a dash", () => {
    expect(formatBytes(Number.NaN)).toBe("—");
  });
});

describe("counts", () => {
  it("groups digits", () => {
    expect(formatCount(1234567, "en")).toBe("1,234,567");
    expect(formatCount(1234567, "ko")).toBe("1,234,567");
  });
  it("compacts limits per locale", () => {
    expect(formatCompact(9_000_000, "en")).toBe("9M");
    expect(formatCompact(45_000, "en")).toBe("45K");
    expect(formatCompact(9_000_000, "ko")).toBe("900만");
    expect(formatCompact(45_000, "ko")).toBe("4.5만");
  });
});

describe("ratio / percent / level", () => {
  it("has no ratio without a limit", () => {
    expect(ratio(10, 0)).toBeNull();
    expect(ratio(10, -1)).toBeNull();
    expect(formatPercent(null)).toBe("—");
  });
  it.each([
    [0, 100, "0%"],
    [1, 1000, "<1%"],
    [346, 1000, "35%"],
    [999, 1000, "99%"],
    [1000, 1000, "100%"],
    [1500, 1000, "150%"],
  ])("%d / %d → %s", (used, limit, want) => {
    expect(formatPercent(ratio(used, limit))).toBe(want);
  });
  it("levels at 80% and 95%", () => {
    expect(meterLevel(null)).toBe("ok");
    expect(meterLevel(0.79)).toBe("ok");
    expect(meterLevel(0.8)).toBe("warn");
    expect(meterLevel(0.95)).toBe("danger");
    expect(meterLevel(1.2)).toBe("danger");
  });
});

describe("relative time", () => {
  const now = Date.UTC(2026, 10, 8, 12, 0, 0);
  const s = 1000;
  const m = 60 * s;
  const h = 60 * m;
  const d = 24 * h;
  it.each([
    [0, "—", "—"],
    [now - 10 * s, "just now", "방금"],
    [now + 10 * s, "in a moment", "곧"],
    [now - 5 * m, "5m ago", "5분 전"],
    [now - 50 * s, "1m ago", "1분 전"],
    [now + 5 * m, "in 5m", "5분 후"],
    [now - 3 * h - 10 * m, "3h ago", "3시간 전"],
    [now - 2 * d, "2d ago", "2일 전"],
    [now - 65 * d, "2mo ago", "2개월 전"],
    [now - 800 * d, "2y ago", "2년 전"],
  ])("%d → %s / %s", (ms, en, ko) => {
    expect(formatRelative(ms, now, "en")).toBe(en);
    expect(formatRelative(ms, now, "ko")).toBe(ko);
  });

  it("formats absolute local time", () => {
    const ms = new Date(2026, 10, 8, 9, 5, 7).getTime();
    expect(formatAbsolute(ms)).toBe("2026-11-08 09:05:07");
    expect(formatAbsolute(0)).toBe("—");
  });
});

describe("durations", () => {
  const m = 60_000;
  it.each([
    [30_000, "<1m", "1분 미만"],
    [12 * m, "12m", "12분"],
    [5 * 60 * m + 12 * m, "5h 12m", "5시간 12분"],
    [3 * 24 * 60 * m + 4 * 60 * m + 59 * m, "3d 4h", "3일 4시간"],
  ])("%d ms → %s / %s", (ms, en, ko) => {
    expect(formatDuration(ms, "en")).toBe(en);
    expect(formatDuration(ms, "ko")).toBe(ko);
  });
});
