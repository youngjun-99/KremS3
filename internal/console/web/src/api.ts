// Typed client for the krems3 console REST API (see the console API contract).
// Field names follow the wire format (snake_case, unix-ms times, byte sizes).
import type { MsgKey } from "./i18n";

// ── types ──────────────────────────────────────────────────────────────

export type Role = "admin" | "viewer";
export type Tier = "hot" | "cold";

export interface User {
  id: number;
  username: string;
  display_name: string;
  role: Role;
  must_change_password: boolean;
  created_at: number;
  last_login_at: number; // 0 = never
  sso: boolean; // a single sign-on identity is linked
  has_password: boolean; // false: single sign-on is the only way in
}

export interface Session {
  id: string;
  created_at: number;
  last_seen_at: number;
  user_agent: string;
  ip: string;
  current: boolean;
}

export interface Pool {
  name: string;
  used: number;
  limit: number;
}

export type Provider = "r2" | "oci" | "s3";
export type BackendSource = "file" | "console";

export interface Backend {
  name: string;
  provider: Provider;
  source: BackendSource; // file = krems3.yaml (read-only here), console = managed here
  tier: Tier | ""; // "" when every backend is in one tier
  endpoint: string;
  bucket: string;
  quota_bytes: number;
  used_bytes: number; // backend_state, includes in-flight reservations
  object_count: number; // live objects only
  object_bytes: number; // live objects only
  period: string; // current request period label, e.g. "2026-11"
  pools: Pool[];
  ingress_bytes: number;
  egress_bytes: number;
  drain: Drain | null; // null unless the backend is being emptied
}

/** How far emptying a backend has come. */
export interface Drain {
  state: "draining" | "drained";
  moved_objects: number;
  moved_bytes: number;
  objects: number; // still to move
  uploads: number; // unfinished ones it still waits for
  jobs: number; // old copies waiting to be deleted
  last_error: string; // "", "no_space", "no_requests" or a move's error
  started_at: number;
}

export type RedirectMode = "" | "presign" | "public";

/** A backend's settings as the console edits them (GET/POST/PATCH /api/backends). */
export interface PoolSettings {
  name: string;
  ops: string[]; // operation names, or "*"
  limit: number; // 0 = unlimited
}

export interface BackendSettings {
  name: string;
  provider: Provider;
  source?: BackendSource;
  tier: Tier;
  endpoint: string;
  region: string;
  bucket: string;
  access_key_id: string;
  secret_access_key?: string; // write-only; empty on update keeps the stored one
  quota_bytes: number;
  unmetered: string[];
  request_pools: PoolSettings[];
  period: { reset_day: number; timezone: string };
  redirect: { mode: RedirectMode; ttl_minutes: number; url: string };
}

export interface Overview {
  version: string;
  started_at: number;
  database: "sqlite" | "mysql";
  buckets: string[];
  backends: Backend[];
  jobs: { queued: number; dead: number };
  uploads: { in_progress: number; bytes: number };
  tiering: { enabled: boolean; ran_at: number; demoted: number; promoted: number; error: string };
}

export interface BucketInfo {
  name: string;
  object_count: number;
  bytes: number;
}

export interface ObjectSummary {
  key: string;
  size: number;
  etag: string;
  content_type: string;
  backend: string;
  tier: Tier | ""; // "" when every backend is in one tier
  created_at: number;
  updated_at: number;
  last_read_at: number;
}

export interface ObjectDetail extends ObjectSummary {
  bucket: string;
  sha256: string;
  path: string;
  meta: Record<string, string>;
}

export interface ObjectList {
  prefixes: string[];
  objects: ObjectSummary[];
  next_marker: string;
  truncated: boolean;
}

export interface BulkDeleteResult {
  deleted: string[];
  errors: { key: string; error: string }[];
}

export interface Upload {
  upload_id: string;
  bucket: string;
  key: string;
  backend: string;
  created_at: number;
  parts: number;
  bytes: number;
  hint_bytes: number; // 0 = client sent no size hint
}

export type JobState = "queued" | "dead";

export interface Job {
  id: number;
  kind: string;
  backend: string;
  path: string;
  bytes: number;
  attempts: number;
  next_at: number;
  last_error: string;
  created_at: number;
  died_at: number; // 0 unless dead
}

export interface JobPage {
  items: Job[];
  total: number;
}

// ── errors ─────────────────────────────────────────────────────────────

/** Machine codes the server sends, plus client-side "network"/"aborted". */
export type ErrorCode =
  | "unauthorized"
  | "forbidden"
  | "password_change_required"
  | "not_found"
  | "conflict"
  | "invalid"
  | "no_storage"
  | "slow_down"
  | "too_large"
  | "internal"
  | "network"
  | "aborted"
  | "unknown";

export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

/** Fallback code when the body carries none (proxies, plain-text errors). */
export function codeForStatus(status: number): ErrorCode {
  switch (status) {
    case 400:
      return "invalid";
    case 401:
      return "unauthorized";
    case 403:
      return "forbidden";
    case 404:
      return "not_found";
    case 409:
      return "conflict";
    case 413:
      return "too_large";
    case 429:
      return "slow_down";
    case 507:
      return "no_storage";
    default:
      return status >= 500 ? "internal" : "unknown";
  }
}

/** Builds an ApiError from a failed response body `{error, code}`. */
export function toApiError(status: number, statusText: string, text: string): ApiError {
  let message = "";
  let code = "";
  const body = text.trim();
  if (body) {
    try {
      const data: unknown = JSON.parse(body);
      if (data && typeof data === "object") {
        const d = data as Record<string, unknown>;
        if (typeof d.error === "string") message = d.error;
        if (typeof d.code === "string") code = d.code;
      }
    } catch {
      // HTML error pages (reverse proxies) are noise; keep short plain text
      if (!body.startsWith("<")) message = body.slice(0, 300);
    }
  }
  return new ApiError(
    status,
    code || codeForStatus(status),
    message || statusText || `HTTP ${status}`,
  );
}

const ERROR_KEYS: Partial<Record<string, MsgKey>> = {
  unauthorized: "errUnauthorized",
  forbidden: "errForbidden",
  password_change_required: "errPasswordChangeRequired",
  not_found: "errNotFound",
  conflict: "errConflict",
  invalid: "errInvalid",
  no_storage: "errNoStorage",
  slow_down: "errSlowDown",
  too_large: "errTooLarge",
  internal: "errInternal",
  network: "errNetwork",
  aborted: "errAborted",
  backend_check_failed: "errBackendCheck",
  backend_in_use: "errBackendInUse",
  file_managed: "errFileManaged",
  nowhere_to_drain: "errNowhereToDrain",
};

/** Codes whose localized text says it all — the server detail is dropped. */
const SELF_EXPLANATORY = new Set(["network", "aborted", "unauthorized", "password_change_required", "nowhere_to_drain"]);

/**
 * Maps any thrown value to a localized message key plus the server's own
 * human message as detail. key is null for unknown codes / non-API errors.
 */
export function describeError(err: unknown): { key: MsgKey | null; detail: string } {
  if (err instanceof ApiError) {
    const key = ERROR_KEYS[err.code] ?? null;
    const detail = key && SELF_EXPLANATORY.has(err.code) ? "" : err.message;
    return { key, detail };
  }
  if (err instanceof Error) return { key: null, detail: err.message };
  return { key: null, detail: String(err) };
}

/** Localized one-line error text for banners and rows. */
export function errorText(err: unknown, t: (k: MsgKey) => string): string {
  const { key, detail } = describeError(err);
  if (!key) return detail;
  const head = t(key);
  return detail && detail !== head ? `${head} — ${detail}` : head;
}

// ── transport ──────────────────────────────────────────────────────────

/** CSRF header the server requires on every non-GET/HEAD request. */
export const CSRF_HEADER = "X-Krems3-Console";

export function needsCsrf(method: string): boolean {
  const m = method.toUpperCase();
  return m !== "GET" && m !== "HEAD";
}

/** "?bucket=a&key=b" from defined, non-empty params ("" when none). */
export function qs(params: Record<string, string | number | undefined | null>): string {
  const sp = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) {
    if (v === undefined || v === null || v === "") continue;
    sp.set(k, String(v));
  }
  const s = sp.toString();
  return s ? `?${s}` : "";
}

type AuthFailure = "unauthorized" | "password_change_required";
let authListener: ((why: AuthFailure) => void) | null = null;

/** App-level hook: an expired session or a forced password change anywhere
 *  sends the user back to the login / password screen. */
export function onAuthFailure(fn: ((why: AuthFailure) => void) | null) {
  authListener = fn;
}

function notifyAuth(path: string, err: ApiError) {
  if (!authListener) return;
  if (err.code === "password_change_required") authListener("password_change_required");
  else if (err.status === 401 && !path.startsWith("/api/auth/")) authListener("unauthorized");
}

async function req<T>(method: string, path: string, body?: unknown): Promise<T> {
  const headers: Record<string, string> = {};
  if (body !== undefined) headers["Content-Type"] = "application/json";
  if (needsCsrf(method)) headers[CSRF_HEADER] = "1";
  let res: Response;
  try {
    res = await fetch(path, {
      method,
      headers,
      body: body !== undefined ? JSON.stringify(body) : undefined,
      credentials: "same-origin",
    });
  } catch (e) {
    throw new ApiError(0, "network", e instanceof Error ? e.message : String(e));
  }
  const text = await res.text();
  if (!res.ok) {
    const err = toApiError(res.status, res.statusText, text);
    notifyAuth(path, err);
    throw err;
  }
  if (!text) return undefined as T;
  try {
    return JSON.parse(text) as T;
  } catch {
    throw new ApiError(res.status, "internal", "server returned an invalid JSON response");
  }
}

export const OBJECT_PAGE_SIZE = 200;
export const JOB_PAGE_SIZE = 100;
export const BULK_DELETE_MAX = 1000;

export const api = {
  // auth / account
  login: (username: string, password: string) =>
    req<User>("POST", "/api/auth/login", { username, password }),
  /** Name of the single sign-on provider, "" when it is off. */
  authMethods: () => req<{ sso: string }>("GET", "/api/auth/methods"),
  /** Starts connecting single sign-on; the browser then goes to url. */
  linkSso: (currentPassword: string) =>
    req<{ url: string }>("POST", "/api/auth/sso/link", { current_password: currentPassword }),
  unlinkSso: () => req<void>("DELETE", "/api/auth/sso/link"),
  logout: () => req<void>("POST", "/api/auth/logout"),
  me: () => req<User>("GET", "/api/auth/me"),
  /** Own login id and display name (any role). */
  updateMe: (input: { username?: string; display_name?: string }) => req<User>("PATCH", "/api/users/me", input),
  changeMyPassword: (current_password: string, new_password: string) =>
    req<void>("POST", "/api/users/me/password", { current_password, new_password }),
  listSessions: () => req<Session[] | null>("GET", "/api/sessions").then((r) => r ?? []),
  revokeSession: (id: string) => req<void>("DELETE", `/api/sessions/${encodeURIComponent(id)}`),

  // users (admin)
  listUsers: () => req<User[] | null>("GET", "/api/users").then((r) => r ?? []),
  createUser: (input: { username: string; display_name: string; role: Role; password: string }) =>
    req<User>("POST", "/api/users", input),
  updateUser: (
    id: number,
    input: { display_name?: string; role?: Role; password?: string; must_change_password?: boolean },
  ) => req<User>("PATCH", `/api/users/${id}`, input),
  deleteUser: (id: number) => req<void>("DELETE", `/api/users/${id}`),

  // backends
  listBackends: () => req<BackendSettings[]>("GET", "/api/backends"),
  createBackend: (input: BackendSettings & { skip_check?: boolean }) =>
    req<BackendSettings>("POST", "/api/backends", input),
  updateBackend: (name: string, input: BackendSettings & { skip_check?: boolean }) =>
    req<BackendSettings>("PATCH", `/api/backends/${encodeURIComponent(name)}`, input),
  deleteBackend: (name: string) => req<void>("DELETE", `/api/backends/${encodeURIComponent(name)}`),
  startDrain: (name: string) => req<void>("POST", `/api/backends/${encodeURIComponent(name)}/drain`),
  cancelDrain: (name: string) => req<void>("DELETE", `/api/backends/${encodeURIComponent(name)}/drain`),

  // overview
  overview: () => req<Overview>("GET", "/api/overview"),

  // objects
  listBuckets: () => req<BucketInfo[] | null>("GET", "/api/buckets").then((r) => r ?? []),
  listObjects: (p: { bucket: string; prefix?: string; marker?: string; limit?: number }) =>
    req<ObjectList>(
      "GET",
      `/api/objects${qs({
        bucket: p.bucket,
        prefix: p.prefix,
        delimiter: "/",
        marker: p.marker,
        limit: p.limit ?? OBJECT_PAGE_SIZE,
      })}`,
    ).then((r) => ({
      prefixes: r?.prefixes ?? [],
      objects: r?.objects ?? [],
      next_marker: r?.next_marker ?? "",
      truncated: !!r?.truncated,
    })),
  getObject: (bucket: string, key: string) =>
    req<ObjectDetail>("GET", `/api/object${qs({ bucket, key })}`),
  deleteObject: (bucket: string, key: string) =>
    req<void>("DELETE", `/api/object${qs({ bucket, key })}`),
  deleteObjects: (bucket: string, keys: string[]) =>
    req<BulkDeleteResult>("POST", "/api/objects/delete", { bucket, keys }),
  downloadUrl: (bucket: string, key: string) => `/api/object/download${qs({ bucket, key })}`,

  // multipart uploads in progress
  listUploads: (bucket?: string) =>
    req<Upload[] | null>("GET", `/api/uploads${qs({ bucket })}`).then((r) => r ?? []),
  abortUpload: (uploadId: string) =>
    req<void>("DELETE", `/api/uploads/${encodeURIComponent(uploadId)}`),

  // jobs
  listJobs: (state: JobState, offset = 0, limit = JOB_PAGE_SIZE) =>
    req<JobPage>("GET", `/api/jobs${qs({ state, limit, offset: offset || undefined })}`).then((r) => ({
      items: r?.items ?? [],
      total: r?.total ?? 0,
    })),
  retryJob: (id: number) => req<void>("POST", `/api/jobs/dead/${id}/retry`),
  discardJob: (id: number) => req<void>("DELETE", `/api/jobs/dead/${id}`),

  // settings (admin)
  config: () => req<unknown>("GET", "/api/config"),
};

/** Splits keys for POST /api/objects/delete (≤ 1000 per call). */
export function chunk<T>(items: T[], size: number): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < items.length; i += size) out.push(items.slice(i, i + size));
  return out;
}

/** Deletes any number of keys, 1000 at a time; merges the per-call results. */
export async function deleteKeys(bucket: string, keys: string[]): Promise<BulkDeleteResult> {
  const result: BulkDeleteResult = { deleted: [], errors: [] };
  for (const part of chunk(keys, BULK_DELETE_MAX)) {
    const r = await api.deleteObjects(bucket, part);
    result.deleted.push(...(r.deleted ?? []));
    result.errors.push(...(r.errors ?? []));
  }
  return result;
}

/**
 * Single-request upload through PUT /api/object with progress. Uses XHR
 * because fetch has no upload progress. The body is the raw file.
 */
export function putObject(
  bucket: string,
  key: string,
  file: Blob,
  onProgress: (loaded: number) => void,
): { promise: Promise<ObjectDetail | null>; abort: () => void } {
  const xhr = new XMLHttpRequest();
  const path = "/api/object";
  const promise = new Promise<ObjectDetail | null>((resolve, reject) => {
    xhr.open("PUT", `${path}${qs({ bucket, key })}`);
    xhr.setRequestHeader("Content-Type", file.type || "application/octet-stream");
    xhr.setRequestHeader(CSRF_HEADER, "1");
    xhr.upload.onprogress = (e) => {
      if (e.lengthComputable) onProgress(e.loaded);
    };
    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 300) {
        try {
          resolve(xhr.responseText ? (JSON.parse(xhr.responseText) as ObjectDetail) : null);
        } catch {
          resolve(null);
        }
        return;
      }
      const err = toApiError(xhr.status, xhr.statusText, xhr.responseText);
      notifyAuth(path, err);
      reject(err);
    };
    xhr.onerror = () => reject(new ApiError(0, "network", "network error"));
    xhr.onabort = () => reject(new ApiError(0, "aborted", "aborted"));
    xhr.send(file);
  });
  return { promise, abort: () => xhr.abort() };
}
