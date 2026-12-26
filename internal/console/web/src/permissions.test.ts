import { describe, expect, it } from "vitest";
import { can, canSeeTab, visibleTabs, type Action } from "./permissions";

describe("role navigation", () => {
  it.each([
    ["admin", ["overview", "objects", "uploads", "jobs", "users", "sessions", "settings"]],
    ["viewer", ["overview", "objects", "uploads", "jobs", "sessions"]],
  ] as const)("shows only %s tabs", (role, expected) => {
    expect(visibleTabs(role).map((tab) => tab.id)).toEqual(expected);
  });
  it("hides users and settings from viewers", () => {
    expect(canSeeTab("viewer", "users")).toBe(false);
    expect(canSeeTab("viewer", "settings")).toBe(false);
    expect(canSeeTab("admin", "settings")).toBe(true);
  });
});

describe("role actions", () => {
  const mutations: Action[] = [
    "object.upload",
    "object.delete",
    "upload.abort",
    "job.retry",
    "job.discard",
    "user.manage",
    "config.read",
  ];
  it("admins may do everything", () => {
    for (const a of [...mutations, "object.download" as const]) expect(can("admin", a)).toBe(true);
  });
  it("viewers may only download", () => {
    expect(can("viewer", "object.download")).toBe(true);
    for (const a of mutations) expect(can("viewer", a)).toBe(false);
  });
});
