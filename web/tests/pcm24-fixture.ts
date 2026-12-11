import { Buffer } from "node:buffer";

// Same synthetic carrier as tests/fixtures/media/pcm.go. The parallel WAV
// unit tests verify the same exact source SHA-256 in each runtime.
export const pcm24Pulse = 24017;
export const pcm24Rate = 48000;
export function pcm24Stereo(frames: number, extensible = false): Buffer {
  const fmtSize = extensible ? 40 : 16;
  const data = 28 + fmtSize;
  const bytes = Buffer.alloc(data + frames * 6);
  bytes.write("RIFF", 0);
  bytes.writeUInt32LE(bytes.length - 8, 4);
  bytes.write("WAVEfmt ", 8);
  bytes.writeUInt32LE(fmtSize, 16);
  bytes.writeUInt16LE(extensible ? 0xfffe : 1, 20);
  bytes.writeUInt16LE(2, 22);
  bytes.writeUInt32LE(pcm24Rate, 24);
  bytes.writeUInt32LE(pcm24Rate * 6, 28);
  bytes.writeUInt16LE(6, 32);
  bytes.writeUInt16LE(24, 34);
  if (extensible) {
    bytes.writeUInt16LE(22, 36);
    bytes.writeUInt16LE(24, 38);
    bytes.writeUInt32LE(3, 40);
    bytes.write("0100000000001000800000aa00389b71", 44, "hex");
  }
  bytes.write("data", data - 8);
  bytes.writeUInt32LE(frames * 6, data - 4);
  if (frames > pcm24Pulse)
    bytes.write("ffff7f000080", data + pcm24Pulse * 6, "hex");
  return bytes;
}
