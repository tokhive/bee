#!/usr/bin/env node
// Checks update files the way the app's updater does before it installs one:
// each file's signature, <file>.sig, must be made with the update key of
// src-tauri/tauri.conf.json and name the version.
//
//   node scripts/verify-update.mjs --version 1.2.3 [--pubkey <key>] <file>...
//
// --pubkey is another key, as BEE_UPDATER_PUBKEY for package-windows.sh.
import { createHash, createPublicKey, verify } from "node:crypto";
import { readFileSync } from "node:fs";
import { parseArgs } from "node:util";

const { values, positionals } = parseArgs({
  options: { version: { type: "string" }, pubkey: { type: "string" } },
  allowPositionals: true,
});
const fail = (message) => {
  console.error(`verify-update: ${message}`);
  process.exit(1);
};
if (!values.version || positionals.length === 0) fail("needs --version and files");

// Tauri keeps minisign's key and signature files as base64. Their lines:
// a comment, the key or signature; in a signature also a trusted comment and a
// signature over the first signature and that comment.
const lines = (text) => Buffer.from(text.trim(), "base64").toString("utf8").split(/\r?\n/);
const bytes = (line, length, what) => {
  const decoded = Buffer.from(line ?? "", "base64");
  return decoded.length === length ? decoded : fail(`${what} is not a minisign one`);
};

const config = new URL("../src-tauri/tauri.conf.json", import.meta.url);
const pubkey = values.pubkey ?? JSON.parse(readFileSync(config, "utf8")).plugins.updater.pubkey;
const key = bytes(lines(pubkey)[1], 42, "the update key"); // algorithm 2, key id 8, key 32
const ed25519 = createPublicKey({
  key: { kty: "OKP", crv: "Ed25519", x: key.subarray(10).toString("base64url") },
  format: "jwk",
});

for (const file of positionals) {
  const [, first, trusted, second] = lines(readFileSync(`${file}.sig`, "utf8"));
  const signature = bytes(first, 74, `${file}.sig`); // algorithm 2, key id 8, signature 64
  if (signature.toString("latin1", 0, 2) !== "ED") fail(`${file}.sig is not a prehashed signature`);
  if (!signature.subarray(2, 10).equals(key.subarray(2, 10))) fail(`${file} is signed with another key than the app's`);
  const digest = createHash("blake2b512").update(readFileSync(file)).digest();
  if (!verify(null, digest, ed25519, signature.subarray(10))) fail(`${file} does not match its signature`);

  const comment = (trusted ?? "").replace(/^trusted comment: /, "");
  const signed = Buffer.concat([signature.subarray(10), Buffer.from(comment)]);
  if (!verify(null, signed, ed25519, bytes(second, 64, `${file}.sig`))) fail(`${file}.sig has a changed comment`);
  if (!comment.split("\t").includes(`version:${values.version}`)) fail(`${file} is not signed for version ${values.version}`);
}
