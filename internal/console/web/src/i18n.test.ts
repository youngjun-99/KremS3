import { describe, expect, it } from "vitest";
import { interpolate, MSG_KEYS, translate } from "./i18n";

describe("i18n", () => {
  it("interpolates placeholders", () => {
    expect(interpolate("{n} selected · {size}", { n: 3, size: "1.0 KiB" })).toBe("3 selected · 1.0 KiB");
    expect(interpolate("{missing} stays", { n: 1 })).toBe("{missing} stays");
    expect(interpolate("plain")).toBe("plain");
  });
  it("translates both languages", () => {
    expect(translate("ko", "tabObjects")).toBe("객체");
    expect(translate("en", "tabObjects")).toBe("objects");
    expect(translate("ko", "selectedN", { n: 2, size: "3 B" })).toBe("2개 선택 · 3 B");
  });
  it("has a non-empty string for every key in both languages", () => {
    expect(MSG_KEYS.length).toBeGreaterThan(100);
    for (const lang of ["ko", "en"] as const) {
      for (const k of MSG_KEYS) expect(translate(lang, k).trim(), `${lang}.${k}`).not.toBe("");
    }
  });
});
