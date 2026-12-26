// Pure formatting helpers: IEC bytes, counts, ratios, relative/absolute times.
// Everything takes its inputs explicitly (lang, now) so it is easy to test.
import type { Lang } from "./i18n";

const IEC = ["B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"];

/** IEC bytes: 0 B, 512 B, 1.5 KiB, 9.5 GiB, 120 MiB. */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n)) return "—";
  const sign = n < 0 ? "-" : "";
  let v = Math.abs(n);
  if (v < 1024) return `${sign}${Math.round(v)} B`;
  let i = 0;
  while (v >= 1024 && i < IEC.length - 1) {
    v /= 1024;
    i++;
  }
  let s = v >= 100 ? String(Math.round(v)) : v.toFixed(1);
  if (Number(s) >= 100 && v < 100) s = String(Math.round(v));
  // 1023.7 KiB rounds to "1024" — show it as the next unit instead
  if (Number(s) >= 1024 && i < IEC.length - 1) {
    s = "1.0";
    i++;
  }
  return `${sign}${s} ${IEC[i]}`;
}

function locale(lang: Lang): string {
  return lang === "ko" ? "ko-KR" : "en-US";
}

/** Grouped integer: 1,234,567. */
export function formatCount(n: number, lang: Lang): string {
  if (!Number.isFinite(n)) return "—";
  return new Intl.NumberFormat(locale(lang)).format(n);
}

/** Compact count for limits: 9M / 900만, 45K / 4.5만. */
export function formatCompact(n: number, lang: Lang): string {
  if (!Number.isFinite(n)) return "—";
  return new Intl.NumberFormat(locale(lang), {
    notation: "compact",
    maximumFractionDigits: 1,
  }).format(n);
}

/** used / limit, or null when there is no limit (limit ≤ 0). */
export function ratio(used: number, limit: number): number | null {
  if (!(limit > 0) || !Number.isFinite(used)) return null;
  return Math.max(0, used) / limit;
}

/** 0.346 → "35%"; tiny non-zero values read "<1%", never rounds up to 100%. */
export function formatPercent(r: number | null): string {
  if (r === null || !Number.isFinite(r)) return "—";
  const p = r * 100;
  if (p <= 0) return "0%";
  if (p < 1) return "<1%";
  if (p < 100) return `${Math.min(99, Math.round(p))}%`;
  return `${Math.round(p)}%`;
}

export type Level = "ok" | "warn" | "danger";

/** Meter colour: warn from 80 %, danger from 95 %. */
export function meterLevel(r: number | null): Level {
  if (r === null) return "ok";
  if (r >= 0.95) return "danger";
  if (r >= 0.8) return "warn";
  return "ok";
}

const SEC = 1000;
const MIN = 60 * SEC;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;

/** Relative time for unix-ms timestamps; 0 means "never" and renders "—". */
export function formatRelative(ms: number, now: number, lang: Lang): string {
  if (!ms) return "—";
  const diff = now - ms;
  const past = diff >= 0;
  const abs = Math.abs(diff);
  const ko = lang === "ko";
  if (abs < 45 * SEC) {
    if (past) return ko ? "방금" : "just now";
    return ko ? "곧" : "in a moment";
  }
  let n: number;
  let unit: [string, string]; // [ko, en]
  if (abs < HOUR) {
    n = Math.max(1, Math.floor(abs / MIN));
    unit = ["분", "m"];
  } else if (abs < DAY) {
    n = Math.floor(abs / HOUR);
    unit = ["시간", "h"];
  } else if (abs < 30 * DAY) {
    n = Math.floor(abs / DAY);
    unit = ["일", "d"];
  } else if (abs < 365 * DAY) {
    n = Math.floor(abs / (30 * DAY));
    unit = ["개월", "mo"];
  } else {
    n = Math.floor(abs / (365 * DAY));
    unit = ["년", "y"];
  }
  if (ko) return `${n}${unit[0]} ${past ? "전" : "후"}`;
  return past ? `${n}${unit[1]} ago` : `in ${n}${unit[1]}`;
}

function pad(n: number): string {
  return String(n).padStart(2, "0");
}

/** Local wall-clock time, "2026-11-08 21:05:09"; 0 renders "—". */
export function formatAbsolute(ms: number): string {
  if (!ms) return "—";
  const d = new Date(ms);
  return (
    `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ` +
    `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
  );
}

/** Uptime-style duration: "3d 4h", "5h 12m", "12m" (ko: "3일 4시간"). */
export function formatDuration(ms: number, lang: Lang): string {
  const ko = lang === "ko";
  if (!Number.isFinite(ms) || ms < MIN) return ko ? "1분 미만" : "<1m";
  const d = Math.floor(ms / DAY);
  const h = Math.floor((ms % DAY) / HOUR);
  const m = Math.floor((ms % HOUR) / MIN);
  if (d > 0) return ko ? `${d}일 ${h}시간` : `${d}d ${h}h`;
  if (h > 0) return ko ? `${h}시간 ${m}분` : `${h}h ${m}m`;
  return ko ? `${m}분` : `${m}m`;
}
