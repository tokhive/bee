import { describe, expect, it } from "vitest";
import { maskEmail } from "../lib/format";

describe("maskEmail", () => {
  it("shows a local part of at most 8 characters in full", () => {
    expect(maskEmail("wang@163.com")).toBe("wang@163.com");
    expect(maskEmail("b.lee@gmail.com")).toBe("b.lee@gmail.com");
    expect(maskEmail("abcdefgh@domain")).toBe("abcdefgh@domain");
  });

  it("keeps the first 4 and last 3 of a longer local part, and the whole domain", () => {
    expect(maskEmail("abcdefghi@domain")).toBe("abcd***ghi@domain");
    expect(maskEmail("wangdayong228@163.com")).toBe("wang***228@163.com");
  });

  it("uses the same length rule when there is no domain", () => {
    expect(maskEmail("short")).toBe("short");
    expect(maskEmail("abcdefghij")).toBe("abcd***hij");
  });

  it("returns empty for an empty address", () => {
    expect(maskEmail()).toBe("");
    expect(maskEmail("")).toBe("");
  });
});
