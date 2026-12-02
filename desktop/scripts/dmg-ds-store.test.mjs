import { execFileSync } from "node:child_process";
import { describe, expect, it } from "vitest";
import { buildDsStore, DEFAULT_LAYOUT } from "./dmg-ds-store.mjs";

function parseDsStore(buf) {
  expect(buf.readUInt32BE(0)).toBe(1);
  expect(buf.subarray(4, 8).toString("ascii")).toBe("Bud1");

  const rootOff = buf.readUInt32BE(8);
  const rootSize = buf.readUInt32BE(12);
  expect(buf.readUInt32BE(16)).toBe(rootOff);
  expect(rootSize).toBe(0x800);

  const rootPos = 4 + rootOff;
  const numBlocks = buf.readUInt32BE(rootPos);
  const blockAddrs = [];
  for (let i = 0; i < numBlocks; i++) {
    blockAddrs.push(buf.readUInt32BE(rootPos + 8 + i * 4));
  }
  const getBlock = (id) => {
    const addr = blockAddrs[id];
    const off = addr & ~0x1f;
    const size = 1 << (addr & 0x1f);
    return buf.subarray(4 + off, 4 + off + size);
  };

  const padded = Math.ceil(numBlocks / 256) * 256;
  let p = rootPos + 8 + padded * 4;
  const tocCount = buf.readUInt32BE(p);
  p += 4;
  let dsdbId = -1;
  for (let i = 0; i < tocCount; i++) {
    const len = buf[p++];
    const name = buf.subarray(p, p + len).toString("ascii");
    p += len;
    const bid = buf.readUInt32BE(p);
    p += 4;
    if (name === "DSDB") dsdbId = bid;
  }
  expect(dsdbId).toBeGreaterThanOrEqual(0);

  const dsdb = getBlock(dsdbId);
  const rootNodeId = dsdb.readUInt32BE(0);
  const height = dsdb.readUInt32BE(4);
  const totalRecords = dsdb.readUInt32BE(8);
  expect(height).toBe(0);

  const node = getBlock(rootNodeId);
  expect(node.readUInt32BE(0)).toBe(0); // leaf node
  const count = node.readUInt32BE(4);
  expect(count).toBe(totalRecords);

  const records = [];
  let pos = 8;
  for (let i = 0; i < count; i++) {
    const nlen = node.readUInt32BE(pos);
    pos += 4;
    let name = "";
    for (let j = 0; j < nlen; j++) {
      name += String.fromCharCode(node.readUInt16BE(pos + j * 2));
    }
    pos += nlen * 2;
    const type = node.subarray(pos, pos + 4).toString("ascii");
    pos += 4;
    const dataType = node.subarray(pos, pos + 4).toString("ascii");
    pos += 4;
    let value;
    if (dataType === "long") {
      value = node.readUInt32BE(pos);
      pos += 4;
    } else if (dataType === "type") {
      value = node.subarray(pos, pos + 4).toString("ascii");
      pos += 4;
    } else if (dataType === "blob") {
      const blen = node.readUInt32BE(pos);
      pos += 4;
      value = Buffer.from(node.subarray(pos, pos + blen));
      pos += blen;
    } else {
      throw new Error(`unexpected dataType: ${dataType}`);
    }
    records.push({ name, type, dataType, value });
  }
  return records;
}

describe("dmg-ds-store", () => {
  it("builds a valid Bud1 DS_Store with Bee on the left and Applications on the right", () => {
    const records = parseDsStore(buildDsStore());

    // Records must be sorted case-insensitively by name, then by record type.
    const keys = records.map((r) => `${r.name.toLowerCase()}\0${r.type}`);
    expect(keys).toEqual([...keys].sort());

    const find = (name, type) => records.find((r) => r.name === name && r.type === type);

    expect(find(".", "vSrn")?.value).toBe(1);
    expect(find(".", "vstl")?.value).toBe("icnv");

    const beeLoc = find("Bee.app", "Iloc")?.value;
    const appLoc = find("Applications", "Iloc")?.value;
    expect(beeLoc?.length).toBe(16);
    expect(appLoc?.length).toBe(16);
    expect(beeLoc.readUInt32BE(0)).toBe(180);
    expect(beeLoc.readUInt32BE(4)).toBe(160);
    expect(appLoc.readUInt32BE(0)).toBe(420);
    expect(appLoc.readUInt32BE(4)).toBe(160);
    expect(beeLoc.readUInt32BE(0)).toBeLessThan(appLoc.readUInt32BE(0));

    const bwsp = find(".", "bwsp")?.value;
    const icvp = find(".", "icvp")?.value;
    expect(bwsp.subarray(0, 8).toString("ascii")).toBe("bplist00");
    expect(icvp.subarray(0, 8).toString("ascii")).toBe("bplist00");

    if (process.platform === "darwin") {
      const parsePlist = (blob) =>
        JSON.parse(execFileSync("plutil", ["-convert", "json", "-o", "-", "--", "-"], { input: blob, encoding: "utf8" }));

      expect(parsePlist(bwsp)).toMatchObject({
        ContainerShowSidebar: false,
        ShowPathbar: false,
        ShowSidebar: false,
        ShowStatusBar: false,
        ShowTabView: false,
        ShowToolbar: false,
        WindowBounds: `{{${DEFAULT_LAYOUT.window.x}, ${DEFAULT_LAYOUT.window.y}}, {${DEFAULT_LAYOUT.window.width}, ${DEFAULT_LAYOUT.window.height}}}`,
      });

      expect(parsePlist(icvp)).toMatchObject({
        arrangeBy: "none",
        axTextSize: DEFAULT_LAYOUT.textSize,
        backgroundColorBlue: 1,
        backgroundColorGreen: 1,
        backgroundColorRed: 1,
        backgroundType: 0,
        iconSize: DEFAULT_LAYOUT.iconSize,
        labelOnBottom: true,
        textSize: DEFAULT_LAYOUT.textSize,
        viewOptionsVersion: 1,
      });
    }
  });
});
