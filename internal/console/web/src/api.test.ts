import { describe, expect, it } from "vitest";
import {
  ApiError,
  chunk,
  codeForStatus,
  describeError,
  errorText,
  needsCsrf,
  qs,
  toApiError,
} from "./api";
import type { MsgKey } from "./i18n";

describe("toApiError", () => {
  it("reads {error, code} from the body", () => {
    const e = toApiError(507, "Insufficient Storage", '{"error":"all backends are full","code":"no_storage"}');
    expect(e).toBeInstanceOf(ApiError);
    expect(e.status).toBe(507);
    expect(e.code).toBe("no_storage");
    expect(e.message).toBe("all backends are full");
  });
  it("distinguishes password_change_required from forbidden", () => {
    const e = toApiError(403, "Forbidden", '{"error":"change your password","code":"password_change_required"}');
    expect(e.code).toBe("password_change_required");
    expect(toApiError(403, "Forbidden", '{"error":"admin only","code":"forbidden"}').code).toBe("forbidden");
  });
  it("falls back to the status when the body has no code", () => {
    expect(toApiError(429, "Too Many Requests", "").code).toBe("slow_down");
    expect(toApiError(429, "Too Many Requests", "").message).toBe("Too Many Requests");
    expect(toApiError(502, "Bad Gateway", "upstream down").message).toBe("upstream down");
    expect(toApiError(502, "Bad Gateway", "upstream down").code).toBe("internal");
  });
  it("ignores HTML error pages from proxies", () => {
    const e = toApiError(413, "Payload Too Large", "<html><body>413</body></html>");
    expect(e.code).toBe("too_large");
    expect(e.message).toBe("Payload Too Large");
  });
  it.each([
    [400, "invalid"],
    [401, "unauthorized"],
    [403, "forbidden"],
    [404, "not_found"],
    [409, "conflict"],
    [429, "slow_down"],
    [500, "internal"],
    [507, "no_storage"],
    [418, "unknown"],
  ])("status %d → %s", (status, code) => {
    expect(codeForStatus(status)).toBe(code);
  });
});

describe("error mapping", () => {
  const t = (k: MsgKey) => `<${k}>`;
  it("maps known codes to message keys with server detail", () => {
    const e = new ApiError(409, "conflict", "username exists");
    expect(describeError(e)).toEqual({ key: "errConflict", detail: "username exists" });
    expect(errorText(e, t)).toBe("<errConflict> — username exists");
  });
  it("storage and budget errors are explicit", () => {
    expect(describeError(new ApiError(507, "no_storage", "full")).key).toBe("errNoStorage");
    expect(describeError(new ApiError(429, "slow_down", "read pool exhausted")).key).toBe("errSlowDown");
  });
  it("drops detail for self-explanatory codes", () => {
    expect(errorText(new ApiError(0, "network", "Failed to fetch"), t)).toBe("<errNetwork>");
    expect(errorText(new ApiError(401, "unauthorized", "Unauthorized"), t)).toBe("<errUnauthorized>");
  });
  it("passes unknown codes and plain errors through", () => {
    expect(errorText(new ApiError(418, "teapot", "short and stout"), t)).toBe("short and stout");
    expect(errorText(new Error("boom"), t)).toBe("boom");
    expect(errorText("weird", t)).toBe("weird");
  });
});

describe("transport helpers", () => {
  it("adds the CSRF header to every non-GET/HEAD method", () => {
    expect(needsCsrf("GET")).toBe(false);
    expect(needsCsrf("head")).toBe(false);
    for (const m of ["POST", "PUT", "PATCH", "DELETE"]) expect(needsCsrf(m)).toBe(true);
  });
  it("builds query strings from non-empty params", () => {
    expect(qs({})).toBe("");
    expect(qs({ bucket: "images", prefix: "", marker: undefined, limit: 200 })).toBe("?bucket=images&limit=200");
    expect(qs({ key: "a b/c+d.jpg" })).toBe("?key=a+b%2Fc%2Bd.jpg");
  });
  it("chunks bulk deletes", () => {
    expect(chunk([1, 2, 3, 4, 5], 2)).toEqual([[1, 2], [3, 4], [5]]);
    expect(chunk([], 1000)).toEqual([]);
    expect(chunk(Array.from({ length: 2500 }, (_, i) => i), 1000).map((c) => c.length)).toEqual([1000, 1000, 500]);
  });
});
