import { describe, expect, it } from "vitest";
import { buildPath, parseRoute } from "./route";

describe("routes", () => {
  it("defaults to the overview", () => {
    expect(parseRoute("/", "")).toEqual({ tab: "overview", params: {} });
    expect(parseRoute("/nope", "")).toEqual({ tab: "overview", params: {} });
    expect(buildPath("overview")).toBe("/");
  });
  it("parses tab and params", () => {
    expect(parseRoute("/jobs", "?state=dead")).toEqual({ tab: "jobs", params: { state: "dead" } });
  });
  it("keeps slashes readable and round-trips odd keys", () => {
    const params = { bucket: "images", prefix: "사진/a b+c/%x/" };
    const path = buildPath("objects", params);
    expect(path.startsWith("/objects?bucket=images&prefix=")).toBe(true);
    expect(path).toContain("/a%20b%2Bc/%25x/");
    const [p, s] = path.split("?");
    expect(parseRoute(p, `?${s}`)).toEqual({ tab: "objects", params });
  });
  it("drops empty params", () => {
    expect(buildPath("objects", { bucket: "images", prefix: "" })).toBe("/objects?bucket=images");
    expect(buildPath("uploads", { bucket: undefined })).toBe("/uploads");
  });
});
