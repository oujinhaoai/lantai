import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import {
  pcm16Waveform,
  parseGLBWireframe,
  waveformBins,
} from "../src/media-review";
const fixture = (name: string) =>
  readFileSync(new URL(`../../tests/fixtures/media/${name}`, import.meta.url));
test("PCM16 waveform is bounded and uses actual signed peaks", () => {
  const wav = fixture("sample.wav");
  const result = pcm16Waveform(wav);
  assert.equal(result.sample_rate, 8000);
  assert.equal(result.channels, 1);
  assert.equal(result.bins.length, waveformBins);
  assert.ok(result.bins.every(([a, b]) => a <= b));
  assert.ok(result.bins.some(([a, b]) => a !== b));
  assert.throws(() => pcm16Waveform(wav.subarray(0, -1)));
  const nonPCM = Buffer.from(wav);
  nonPCM.writeUInt16LE(3, 20);
  assert.throws(() => pcm16Waveform(nonPCM));
});
test("embedded GLB only returns bounded local triangle geometry", () => {
  const raw = fixture("triangle.glb");
  const result = parseGLBWireframe(raw);
  assert.deepEqual(result.vertices, [
    [0, 0, 0],
    [1, 0, 0],
    [0, 1, 0],
  ]);
  assert.equal(result.faces, 1);
  assert.equal(result.edges.length, 3);
  assert.throws(() => parseGLBWireframe(raw.subarray(0, -1)));
  const bad = Buffer.from(raw);
  bad.writeUInt16LE(99, bad.length - 4);
  assert.throws(() => parseGLBWireframe(bad));
  const j = raw.readUInt32LE(12),
    doc = JSON.parse(raw.subarray(20, 20 + j).toString());
  doc.buffers[0].uri = "https://example.invalid/never-fetch.bin";
  const text = JSON.stringify(doc);
  const json = Buffer.from(
    text + " ".repeat((4 - (Buffer.byteLength(text) % 4)) % 4),
  );
  const external = Buffer.concat([
    raw.subarray(0, 20),
    json,
    raw.subarray(20 + j),
  ]);
  external.writeUInt32LE(external.length, 8);
  external.writeUInt32LE(json.length, 12);
  assert.throws(() => parseGLBWireframe(external));
});
