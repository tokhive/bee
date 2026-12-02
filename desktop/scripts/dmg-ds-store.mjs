#!/usr/bin/env node
// Writes a macOS Finder .DS_Store for Bee's DMG window:
//
//   node scripts/dmg-ds-store.mjs <output-path>
//
// Builds the Bud1 binary directly so DMG packaging stays deterministic and
// headless (no Finder AppleScript in CI). Uses the default background so the
// window follows macOS light and dark appearance.
import { writeFileSync } from "node:fs";
import { resolve } from "node:path";
import { fileURLToPath } from "node:url";

export const DEFAULT_LAYOUT = {
  window: { x: 200, y: 260, width: 600, height: 360 },
  iconSize: 128,
  textSize: 13,
  items: [
    { name: "Bee.app", x: 180, y: 160 },
    { name: "Applications", x: 420, y: 160 },
  ],
};

// Encodes a small object graph (dicts, booleans, ints, doubles, ASCII strings)
// into Apple's bplist00 format.
export function encodeBplist(root) {
  const objects = [];
  const encodeNode = (value) => {
    const id = objects.length;
    objects.push(null);
    if (typeof value === "boolean") {
      objects[id] = Buffer.from([value ? 0x09 : 0x08]);
    } else if (typeof value === "string") {
      const bytes = Buffer.from(value, "ascii");
      objects[id] = Buffer.concat([plistHeader(0x50, bytes.length), bytes]);
    } else if (value && typeof value === "object" && "int" in value) {
      objects[id] = encodePlistInt(value.int);
    } else if (value && typeof value === "object" && "real" in value) {
      const buf = Buffer.alloc(9);
      buf[0] = 0x23;
      buf.writeDoubleBE(value.real, 1);
      objects[id] = buf;
    } else if (value && typeof value === "object") {
      const entries = Object.entries(value);
      const keyIds = entries.map(([k]) => encodeNode(k));
      const valIds = entries.map(([, v]) => encodeNode(v));
      objects[id] = Buffer.concat([
        plistHeader(0xd0, entries.length),
        Buffer.from(keyIds),
        Buffer.from(valIds),
      ]);
    } else {
      throw new TypeError(`unsupported plist value: ${typeof value}`);
    }
    return id;
  };

  encodeNode(root);
  if (objects.length > 255) {
    throw new RangeError(`bplist object count ${objects.length} exceeds uint8 refs`);
  }

  const header = Buffer.from("bplist00", "ascii");
  const offsets = [];
  let cursor = header.length;
  for (const obj of objects) {
    offsets.push(cursor);
    cursor += obj.length;
  }
  if (cursor > 0xffff) {
    throw new RangeError(`bplist size ${cursor} exceeds uint16 offsets`);
  }

  const offsetTable = Buffer.alloc(offsets.length * 2);
  offsets.forEach((off, i) => offsetTable.writeUInt16BE(off, i * 2));

  const trailer = Buffer.alloc(32);
  trailer[6] = 2; // offsetIntSize
  trailer[7] = 1; // objectRefSize
  trailer.writeBigUInt64BE(BigInt(objects.length), 8);
  trailer.writeBigUInt64BE(0n, 16); // topObject
  trailer.writeBigUInt64BE(BigInt(cursor), 24); // offsetTableOffset

  return Buffer.concat([header, ...objects, offsetTable, trailer]);
}

function plistHeader(marker, count) {
  if (count < 15) return Buffer.from([marker | count]);
  return Buffer.concat([Buffer.from([marker | 0x0f]), encodePlistInt(count)]);
}

function encodePlistInt(n) {
  if (!Number.isInteger(n) || n < 0) {
    throw new RangeError(`expected non-negative integer, got ${n}`);
  }
  if (n <= 0xff) return Buffer.from([0x10, n]);
  if (n <= 0xffff) {
    const buf = Buffer.alloc(3);
    buf[0] = 0x11;
    buf.writeUInt16BE(n, 1);
    return buf;
  }
  const buf = Buffer.alloc(5);
  buf[0] = 0x12;
  buf.writeUInt32BE(n, 1);
  return buf;
}

function encodeUtf16BE(str) {
  const buf = Buffer.alloc(str.length * 2);
  for (let i = 0; i < str.length; i++) {
    buf.writeUInt16BE(str.charCodeAt(i), i * 2);
  }
  return buf;
}

function encodeRecord({ name, type, dataType, value }) {
  const nameBuf = encodeUtf16BE(name);
  const head = Buffer.alloc(4);
  head.writeUInt32BE(name.length, 0);
  const typeBuf = Buffer.from(type, "ascii");
  const dataTypeBuf = Buffer.from(dataType, "ascii");

  let payload;
  if (dataType === "long") {
    payload = Buffer.alloc(4);
    payload.writeUInt32BE(value, 0);
  } else if (dataType === "type") {
    payload = Buffer.from(value, "ascii");
    if (payload.length !== 4) throw new RangeError(`fourcc must be 4 bytes: ${value}`);
  } else if (dataType === "blob") {
    const len = Buffer.alloc(4);
    len.writeUInt32BE(value.length, 0);
    payload = Buffer.concat([len, value]);
  } else {
    throw new RangeError(`unsupported DS_Store dataType: ${dataType}`);
  }
  return Buffer.concat([head, nameBuf, typeBuf, dataTypeBuf, payload]);
}

function compareRecords(a, b) {
  const an = a.name.toLowerCase();
  const bn = b.name.toLowerCase();
  for (let i = 0; i < Math.min(an.length, bn.length); i++) {
    const diff = an.charCodeAt(i) - bn.charCodeAt(i);
    if (diff !== 0) return diff;
  }
  if (an.length !== bn.length) return an.length - bn.length;
  return a.type < b.type ? -1 : a.type > b.type ? 1 : 0;
}

function encodeIloc(x, y) {
  const buf = Buffer.alloc(16);
  buf.writeUInt32BE(x, 0);
  buf.writeUInt32BE(y, 4);
  buf.writeUInt32BE(0xffffffff, 8);
  buf.writeUInt32BE(0xffff0000, 12);
  return buf;
}

function encodeFwi0({ x, width, height }) {
  const top = 160;
  const buf = Buffer.alloc(16);
  buf.writeUInt16BE(top, 0);
  buf.writeUInt16BE(x, 2);
  buf.writeUInt16BE(top + height, 4);
  buf.writeUInt16BE(x + width, 6);
  buf.write("icnv", 8, 4, "ascii");
  buf.writeUInt32BE(0, 12);
  return buf;
}

export function buildDsStore(layout = DEFAULT_LAYOUT) {
  const { window: win, iconSize, textSize, items } = layout;

  const bwsp = encodeBplist({
    ContainerShowSidebar: false,
    ShowPathbar: false,
    ShowSidebar: false,
    ShowStatusBar: false,
    ShowTabView: false,
    ShowToolbar: false,
    WindowBounds: `{{${win.x}, ${win.y}}, {${win.width}, ${win.height}}}`,
  });

  const icvp = encodeBplist({
    arrangeBy: "none",
    axTextSize: { real: textSize },
    backgroundColorBlue: { real: 1 },
    backgroundColorGreen: { real: 1 },
    backgroundColorRed: { real: 1 },
    backgroundType: { int: 0 },
    gridOffsetX: { real: 0 },
    gridOffsetY: { real: 0 },
    gridSpacing: { real: 100 },
    iconSize: { real: iconSize },
    labelOnBottom: true,
    showIconPreview: true,
    showItemInfo: false,
    textSize: { real: textSize },
    viewOptionsVersion: { int: 1 },
  });

  const records = [
    { name: ".", type: "bwsp", dataType: "blob", value: bwsp },
    { name: ".", type: "fwi0", dataType: "blob", value: encodeFwi0(win) },
    { name: ".", type: "icvp", dataType: "blob", value: icvp },
    { name: ".", type: "vSrn", dataType: "long", value: 1 },
    { name: ".", type: "vstl", dataType: "type", value: "icnv" },
    ...items.map(({ name, x, y }) => ({
      name,
      type: "Iloc",
      dataType: "blob",
      value: encodeIloc(x, y),
    })),
  ].sort(compareRecords);

  const encodedRecords = Buffer.concat(records.map(encodeRecord));
  const nodeSize = 0x1000;
  if (8 + encodedRecords.length > nodeSize) {
    throw new RangeError(`DS_Store leaf node overflow: ${8 + encodedRecords.length} > ${nodeSize}`);
  }

  // Buddy-space layout (offsets relative to file byte 4, total buddy space 8192B):
  //   0x0000..0x0020 (32B,   p=5):  header
  //   0x0020..0x0040 (32B,   p=5):  block 1 - DSDB superblock
  //   0x0040..0x0800 (free: p=6,7,8,9,10)
  //   0x0800..0x1000 (2048B, p=11): block 0 - allocator root
  //   0x1000..0x2000 (4096B, p=12): block 2 - B-tree leaf node
  const dsdbOffset = 0x0020;
  const rootOffset = 0x0800;
  const rootSize = 0x0800;
  const nodeOffset = 0x1000;
  const file = Buffer.alloc(4 + 0x2000);

  // Header (file bytes 0..35)
  file.writeUInt32BE(1, 0);
  file.write("Bud1", 4, 4, "ascii");
  file.writeUInt32BE(rootOffset, 8);
  file.writeUInt32BE(rootSize, 12);
  file.writeUInt32BE(rootOffset, 16);

  // Block 1: DSDB superblock
  const dsdbPos = 4 + dsdbOffset;
  file.writeUInt32BE(2, dsdbPos); // root B-tree node block id
  file.writeUInt32BE(0, dsdbPos + 4); // internal levels (0 = root is leaf)
  file.writeUInt32BE(records.length, dsdbPos + 8);
  file.writeUInt32BE(1, dsdbPos + 12); // node count
  file.writeUInt32BE(nodeSize, dsdbPos + 16);

  // Block 0: Buddy allocator root
  let p = 4 + rootOffset;
  file.writeUInt32BE(3, p); // block count
  file.writeUInt32BE(0, p + 4);
  p += 8;
  file.writeUInt32BE(rootOffset | 11, p);
  file.writeUInt32BE(dsdbOffset | 5, p + 4);
  file.writeUInt32BE(nodeOffset | 12, p + 8);
  p += 256 * 4; // offset table is padded to a multiple of 256 entries

  // TOC: one entry ("DSDB" -> block 1)
  file.writeUInt32BE(1, p);
  p += 4;
  file[p++] = 4;
  file.write("DSDB", p, 4, "ascii");
  p += 4;
  file.writeUInt32BE(1, p);
  p += 4;

  // Free lists for orders 0..31
  for (let order = 0; order < 32; order++) {
    const free = (order >= 6 && order <= 10) || (order >= 13 && order <= 30);
    if (free) {
      file.writeUInt32BE(1, p);
      file.writeUInt32BE(1 << order, p + 4);
      p += 8;
    } else {
      file.writeUInt32BE(0, p);
      p += 4;
    }
  }

  // Block 2: B-tree leaf node
  const nodePos = 4 + nodeOffset;
  file.writeUInt32BE(0, nodePos); // P = 0 marks a leaf node
  file.writeUInt32BE(records.length, nodePos + 4);
  encodedRecords.copy(file, nodePos + 8);

  return file;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const out = process.argv[2];
  if (!out) {
    console.error("usage: node scripts/dmg-ds-store.mjs <output-path>");
    process.exit(2);
  }
  writeFileSync(out, buildDsStore());
}
