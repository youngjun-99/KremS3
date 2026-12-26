import { describe, expect, it } from "vitest";
import { checkUpload, MAX_PUT_BYTES, overwrites, totalProgress, uploadKey } from "./upload";

describe("upload rules", () => {
  it("refuses files over 5 GiB", () => {
    expect(MAX_PUT_BYTES).toBe(5 * 1024 * 1024 * 1024);
    expect(checkUpload(MAX_PUT_BYTES)).toBeNull();
    expect(checkUpload(MAX_PUT_BYTES + 1)).toBe("too_large");
    expect(checkUpload(0)).toBeNull();
  });
  it("puts files under the current prefix", () => {
    expect(uploadKey("photos/2024/", "cat.jpg")).toBe("photos/2024/cat.jpg");
    expect(uploadKey("", "cat.jpg")).toBe("cat.jpg");
  });
  it("finds overwrites among listed keys", () => {
    expect(overwrites(["a", "b", "c"], ["b", "x"])).toEqual(["b"]);
  });
  it("weights progress by bytes", () => {
    expect(totalProgress([])).toBe(0);
    expect(totalProgress([{ size: 0, loaded: 0 }])).toBe(1);
    expect(totalProgress([{ size: 100, loaded: 50 }, { size: 300, loaded: 300 }])).toBe(0.875);
    expect(totalProgress([{ size: 100, loaded: 150 }])).toBe(1);
  });
});
