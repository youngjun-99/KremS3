// Prefix/key helpers for the object browser (S3 ListObjects with delimiter "/").
import type { ObjectList } from "./api";

export const DELIMITER = "/";

export interface Crumb {
  /** the segment as shown (may be "" for keys like "a//b") */
  label: string;
  /** the prefix that lists this segment's children */
  prefix: string;
}

/** "photos/2024/" → [{photos, "photos/"}, {2024, "photos/2024/"}]. */
export function breadcrumbs(prefix: string, delimiter = DELIMITER): Crumb[] {
  if (!prefix) return [];
  const closed = prefix.endsWith(delimiter);
  const parts = prefix.split(delimiter);
  if (closed) parts.pop();
  const out: Crumb[] = [];
  let acc = "";
  parts.forEach((part, i) => {
    acc += part;
    if (i < parts.length - 1 || closed) acc += delimiter;
    out.push({ label: part, prefix: acc });
  });
  return out;
}

/** The prefix one level up: "a/b/" → "a/", "a/" → "". */
export function parentPrefix(prefix: string, delimiter = DELIMITER): string {
  const crumbs = breadcrumbs(prefix, delimiter);
  return crumbs.length >= 2 ? crumbs[crumbs.length - 2].prefix : "";
}

/** A key or common prefix relative to the folder being listed. */
export function childName(full: string, prefix: string): string {
  return prefix && full.startsWith(prefix) ? full.slice(prefix.length) : full;
}

/** Last path segment of a key ("a/b/c.jpg" → "c.jpg"). */
export function basename(key: string, delimiter = DELIMITER): string {
  const trimmed = key.endsWith(delimiter) ? key.slice(0, -delimiter.length) : key;
  const i = trimmed.lastIndexOf(delimiter);
  return i < 0 ? trimmed : trimmed.slice(i + delimiter.length);
}

/**
 * Prefix for a "new folder" typed by the user under the current prefix.
 * Leading/trailing slashes are dropped and empty segments collapse, so
 * " /new//sub/ " under "a/" becomes "a/new/sub/". Returns null for "", ".", "..".
 */
export function folderPrefix(current: string, name: string, delimiter = DELIMITER): string | null {
  const segs = name
    .trim()
    .split(delimiter)
    .filter((s) => s !== "");
  if (segs.length === 0 || segs.some((s) => s === "." || s === "..")) return null;
  return current + segs.join(delimiter) + delimiter;
}

/** Appends the next page of a listing; common prefixes are de-duplicated. */
export function mergeListing(prev: ObjectList | null, page: ObjectList): ObjectList {
  if (!prev) return page;
  const seen = new Set(prev.prefixes);
  const seenKeys = new Set(prev.objects.map((o) => o.key));
  return {
    prefixes: [...prev.prefixes, ...page.prefixes.filter((p) => !seen.has(p))],
    objects: [...prev.objects, ...page.objects.filter((o) => !seenKeys.has(o.key))],
    next_marker: page.next_marker,
    truncated: page.truncated,
  };
}

/** Whether "load more" makes sense for a listing page. */
export function hasMore(list: ObjectList | null): boolean {
  return !!list && list.truncated && list.next_marker !== "";
}
