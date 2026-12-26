// Role gating: which tabs and which mutations each console role gets.
// The server enforces all of this; the UI only hides what would be refused.
import type { Role } from "./api";
import type { MsgKey } from "./i18n";

export type TabId = "overview" | "objects" | "uploads" | "jobs" | "users" | "sessions" | "settings";

export const TABS: Array<{ id: TabId; labelKey: MsgKey; roles: Role[] }> = [
  { id: "overview", labelKey: "tabOverview", roles: ["admin", "viewer"] },
  { id: "objects", labelKey: "tabObjects", roles: ["admin", "viewer"] },
  { id: "uploads", labelKey: "tabUploads", roles: ["admin", "viewer"] },
  { id: "jobs", labelKey: "tabJobs", roles: ["admin", "viewer"] },
  { id: "users", labelKey: "tabUsers", roles: ["admin"] },
  { id: "sessions", labelKey: "tabSessions", roles: ["admin", "viewer"] },
  { id: "settings", labelKey: "tabSettings", roles: ["admin"] },
];

export function visibleTabs(role: Role) {
  return TABS.filter((tab) => tab.roles.includes(role));
}

export function canSeeTab(role: Role, tab: TabId): boolean {
  return visibleTabs(role).some((t) => t.id === tab);
}

export type Action =
  | "object.download"
  | "object.upload"
  | "object.delete"
  | "upload.abort"
  | "job.retry"
  | "job.discard"
  | "user.manage"
  | "backend.manage"
  | "config.read";

/** Viewers read everything except users/config and may download objects. */
const VIEWER_ACTIONS: ReadonlySet<Action> = new Set<Action>(["object.download"]);

export function can(role: Role, action: Action): boolean {
  if (role === "admin") return true;
  return VIEWER_ACTIONS.has(action);
}
