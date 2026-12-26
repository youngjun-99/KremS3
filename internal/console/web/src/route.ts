// History routing like dotgan: /<tab>?<params>. The console server answers
// every unknown GET path with index.html, so deep links survive a reload.
import type { TabId } from "./permissions";

export const TAB_IDS: readonly TabId[] = [
  "overview",
  "objects",
  "uploads",
  "jobs",
  "users",
  "sessions",
  "settings",
];

export interface Route {
  tab: TabId;
  params: Record<string, string>;
}

export function parseRoute(pathname: string, search: string): Route {
  const seg = pathname.replace(/^\/+/, "").split("/")[0];
  const tab = (TAB_IDS as readonly string[]).includes(seg) ? (seg as TabId) : "overview";
  const params: Record<string, string> = {};
  new URLSearchParams(search).forEach((v, k) => {
    params[k] = v;
  });
  return { tab, params };
}

/** Query values keep "/" readable (prefix=photos/2024/) — it is legal in a query. */
function enc(v: string): string {
  return encodeURIComponent(v).replace(/%2F/gi, "/");
}

export function buildPath(tab: TabId, params: Record<string, string | undefined> = {}): string {
  const q = Object.entries(params)
    .filter(([, v]) => v !== undefined && v !== "")
    .map(([k, v]) => `${enc(k)}=${enc(v!)}`)
    .join("&");
  const base = tab === "overview" ? "/" : `/${tab}`;
  return q ? `${base}?${q}` : base;
}
