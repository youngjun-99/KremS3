import { describe, expect, it } from "vitest";
import type { ObjectList, ObjectSummary } from "./api";
import {
  basename,
  breadcrumbs,
  childName,
  folderPrefix,
  hasMore,
  mergeListing,
  parentPrefix,
} from "./paths";

describe("breadcrumbs", () => {
  it("is empty at the bucket root", () => {
    expect(breadcrumbs("")).toEqual([]);
  });
  it("splits a folder prefix", () => {
    expect(breadcrumbs("photos/2024/")).toEqual([
      { label: "photos", prefix: "photos/" },
      { label: "2024", prefix: "photos/2024/" },
    ]);
  });
  it("keeps a trailing partial segment as-is", () => {
    expect(breadcrumbs("photos/ca")).toEqual([
      { label: "photos", prefix: "photos/" },
      { label: "ca", prefix: "photos/ca" },
    ]);
  });
  it("keeps empty segments of keys like a//b and /x", () => {
    expect(breadcrumbs("a//")).toEqual([
      { label: "a", prefix: "a/" },
      { label: "", prefix: "a//" },
    ]);
    expect(breadcrumbs("/x/")).toEqual([
      { label: "", prefix: "/" },
      { label: "x", prefix: "/x/" },
    ]);
  });
});

describe("prefix helpers", () => {
  it("finds the parent prefix", () => {
    expect(parentPrefix("a/b/c/")).toBe("a/b/");
    expect(parentPrefix("a/")).toBe("");
    expect(parentPrefix("")).toBe("");
  });
  it("names children relative to the folder", () => {
    expect(childName("photos/2024/cat.jpg", "photos/2024/")).toBe("cat.jpg");
    expect(childName("photos/2024/", "photos/")).toBe("2024/");
    expect(childName("cat.jpg", "")).toBe("cat.jpg");
  });
  it("takes the basename", () => {
    expect(basename("a/b/c.jpg")).toBe("c.jpg");
    expect(basename("c.jpg")).toBe("c.jpg");
    expect(basename("a/b/")).toBe("b");
  });
  it.each([
    ["", "new", "new/"],
    ["a/", " /new//sub/ ", "a/new/sub/"],
    ["a/", "사진", "a/사진/"],
    ["a/", "", null],
    ["a/", "//", null],
    ["a/", "../x", null],
  ])("folderPrefix(%j, %j) → %j", (cur, name, want) => {
    expect(folderPrefix(cur, name)).toBe(want);
  });
});

function obj(key: string): ObjectSummary {
  return {
    key,
    size: 1,
    etag: "e",
    content_type: "text/plain",
    backend: "r2",
    tier: "hot",
    created_at: 1,
    updated_at: 1,
    last_read_at: 0,
  };
}

describe("listing pages", () => {
  const first: ObjectList = {
    prefixes: ["a/", "b/"],
    objects: [obj("a.txt")],
    next_marker: "b/",
    truncated: true,
  };
  it("first page passes through", () => {
    expect(mergeListing(null, first)).toBe(first);
    expect(hasMore(first)).toBe(true);
  });
  it("appends the next page and de-duplicates prefixes", () => {
    const next: ObjectList = {
      prefixes: ["b/", "c/"],
      objects: [obj("a.txt"), obj("c.txt")],
      next_marker: "",
      truncated: false,
    };
    const merged = mergeListing(first, next);
    expect(merged.prefixes).toEqual(["a/", "b/", "c/"]);
    expect(merged.objects.map((o) => o.key)).toEqual(["a.txt", "c.txt"]);
    expect(hasMore(merged)).toBe(false);
  });
  it("needs a marker to load more", () => {
    expect(hasMore({ ...first, next_marker: "" })).toBe(false);
    expect(hasMore(null)).toBe(false);
  });
});
