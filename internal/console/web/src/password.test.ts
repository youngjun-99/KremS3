import { describe, expect, it } from "vitest";
import { validConsolePassword } from "./password";

describe("console password policy", () => {
  it.each([
    ["12345678", true],
    ["correct horse", true],
    ["1234567", false],
    ["", false],
    ["비밀번호여덟글자", true],
    ["비밀번호", false],
    ["x".repeat(72), true],
    ["x".repeat(73), false],
    ["가".repeat(24), true], // 72 bytes
    ["가".repeat(25), false], // 75 bytes
  ])("validates %j", (password, expected) => {
    expect(validConsolePassword(password)).toBe(expected);
  });
});
