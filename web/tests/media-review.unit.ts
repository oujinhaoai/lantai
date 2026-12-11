import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import {
  pcmWaveform,
  parseGLBWireframe,
  wavByteLimit,
  waveformBins,
} from "../src/media-review";
import { pcm24Pulse, pcm24Rate, pcm24Stereo } from "./pcm24-fixture";
const fixture = (name: string) =>
  readFileSync(new URL(`../../tests/fixtures/media/${name}`, import.meta.url));
test("PCM16 waveform is bounded and uses actual signed peaks", () => {
  const wav = fixture("sample.wav");
  const result = pcmWaveform(wav);
  assert.equal(result.sample_rate, 8000);
  assert.equal(result.channels, 1);
  assert.equal(result.bits_per_sample, 16);
  assert.equal(result.selected_sample, undefined);
  assert.equal(result.bins.length, waveformBins);
  assert.ok(result.bins.every(([a, b]) => a <= b));
  assert.ok(result.bins.some(([a, b]) => a !== b));
  assert.throws(() => pcmWaveform(wav.subarray(0, -1)));
  const nonPCM = Buffer.from(wav);
  nonPCM.writeUInt16LE(3, 20);
  assert.throws(() => pcmWaveform(nonPCM));
});
test("PCM24 overview and exact sample readback match the Go fixtures", () => {
  for (const { seconds, extensible, pulseBin, sha } of [
    {
      seconds: 4,
      extensible: false,
      pulseBin: 32,
      sha: "346de9519d5a73722d4f5b582928bc4b645b8057a884c33d9cc4d796a8b3420b",
    },
    {
      seconds: 80,
      extensible: true,
      pulseBin: 1,
      sha: "248a6f3e23969b19cccdfdde9ca32e15771cd572ba4630911c67fe4c6f62957b",
    },
  ]) {
    const raw = pcm24Stereo(seconds * pcm24Rate, extensible);
    assert.equal(createHash("sha256").update(raw).digest("hex"), sha);
    const w = pcmWaveform(raw, pcm24Pulse);
    assert.equal(w.sample_rate, pcm24Rate);
    assert.equal(w.bits_per_sample, 24);
    assert.equal(w.channels, 2);
    assert.equal(w.frames, seconds * pcm24Rate);
    assert.deepEqual(w.selected_sample, {
      index: 24017,
      values: [8388607, -8388608],
    });
    assert.equal(w.bins.length, 256);
    for (const [i, bin] of w.bins.entries())
      assert.deepEqual(bin, i === pulseBin ? [-8388608, 8388607] : [0, 0]);
    assert.equal(createHash("sha256").update(raw).digest("hex"), sha);
  }
});
test("PCM24 review rejects malformed, unsupported or over-budget input", () => {
  const good = pcm24Stereo(2, true);
  for (const [offset, value] of [
    [0, 0],
    [28, 1],
    [32, 5],
    [34, 32],
    [38, 23],
    [40, 4],
    [44, 3],
    [64, 11],
  ]) {
    const bad = Buffer.from(good);
    bad[offset] = value;
    assert.throws(() => pcmWaveform(bad), /不支持/);
  }
  assert.throws(() => pcmWaveform(good.subarray(0, -1)), /损坏/);
  for (const index of [-1, 0.5, 2])
    assert.throws(() => pcmWaveform(good, index), /样本索引/);
  assert.deepEqual(pcmWaveform(good, 0).selected_sample, {
    index: 0,
    values: [0, 0],
  });
  assert.throws(() => pcmWaveform(new Uint8Array(wavByteLimit + 1)), /32 MiB/);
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
