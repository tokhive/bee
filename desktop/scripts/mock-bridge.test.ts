import { describe, expect, it } from "vitest";
import { controlAddress } from "./mock-bridge";

describe("controlAddress", () => {
  it("is the socket beside the configuration", () => {
    expect(controlAddress("/tmp/beedev/bee.json", "darwin")).toBe("/tmp/beedev/control/bee.sock");
  });

  // Bee and the shell derive the same names; localpipe/name_test.go and
  // control.rs have these cases.
  it("is the pipe Bee names on Windows", () => {
    const want = String.raw`\\.\pipe\tokhive-bee-4cf1e55fff63ceb3475934f75dbf7fa8`;
    expect(controlAddress(String.raw`C:\Users\Ada\AppData\Roaming\tokhive\bee.json`, "win32")).toBe(want);
    expect(controlAddress(String.raw`c:\users\ada\appdata\roaming\tokhive\.\bee.json`, "win32")).toBe(want);
    expect(controlAddress(String.raw`D:\dev\bee.json`, "win32")).toBe(String.raw`\\.\pipe\tokhive-bee-87b7c80ec31f37fb7c16d983a086ead7`);
  });
});
