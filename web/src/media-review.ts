// Local, bounded, data-only previews. No URL resolution, external resources,
// arbitrary codecs/tools, or remote writes.
import {
  fitImage,
  imagePixelLimit,
  imageSize,
  objLimits,
  type Wireframe,
} from "./asset-tools";

export const wavByteLimit = 32 * 1024 * 1024;
export const glbByteLimit = 8 * 1024 * 1024;
export const videoByteLimit = 32 * 1024 * 1024;
export const waveformBins = 256;
const ascii = (bytes: Uint8Array, offset: number, count: number) =>
  String.fromCharCode(...bytes.subarray(offset, offset + count));

export type Waveform = {
  sample_rate: number;
  channels: number;
  frames: number;
  bits_per_sample: number;
  bins: [number, number][];
  selected_sample?: { index: number; values: number[] };
};
const pcmSubformat = [1, 0, 0, 0, 0, 0, 16, 0, 128, 0, 0, 170, 0, 56, 155, 113];
export function pcmWaveform(bytes: Uint8Array, sampleIndex?: number): Waveform {
  const bad = () =>
    new Error("损坏或不支持的 RIFF/WAVE PCM16/24（单/双声道）。");
  if (bytes.length > wavByteLimit) throw new Error("WAV 超过 32 MiB 预算。");
  if (
    bytes.length < 12 ||
    ascii(bytes, 0, 4) !== "RIFF" ||
    ascii(bytes, 8, 4) !== "WAVE"
  )
    throw bad();
  const v = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  if (v.getUint32(4, true) + 8 !== bytes.length) throw bad();
  let rate = 0,
    channels = 0,
    align = 0,
    bits = 0;
  let data: { offset: number; size: number } | undefined;
  let fmt = false;
  for (let offset = 12, chunks = 0; offset < bytes.length; chunks++) {
    if (chunks >= 1024 || bytes.length - offset < 8) throw bad();
    const n = v.getUint32(offset + 4, true),
      start = offset + 8;
    if (n + (n % 2) > bytes.length - start) throw bad();
    switch (ascii(bytes, offset, 4)) {
      case "fmt ": {
        if (fmt || (n !== 16 && n !== 18 && n !== 40)) throw bad();
        const tag = v.getUint16(start, true);
        bits = v.getUint16(start + 14, true);
        channels = v.getUint16(start + 2, true);
        if (tag === 1) {
          if (n !== 16 && !(n === 18 && v.getUint16(start + 16, true) === 0))
            throw bad();
        } else if (tag === 0xfffe) {
          if (
            n !== 40 ||
            v.getUint16(start + 16, true) !== 22 ||
            v.getUint16(start + 18, true) !== bits ||
            !pcmSubformat.every((byte, i) => bytes[start + 24 + i] === byte)
          )
            throw bad();
          const mask = v.getUint32(start + 20, true);
          if (
            mask !== 0 &&
            !(channels === 1 && mask === 4) &&
            !(channels === 2 && mask === 3)
          )
            throw bad();
        } else throw bad();
        fmt = true;
        rate = v.getUint32(start + 4, true);
        align = v.getUint16(start + 12, true);
        if (
          channels < 1 ||
          channels > 2 ||
          rate < 8000 ||
          rate > 192000 ||
          (bits !== 16 && bits !== 24) ||
          align !== channels * (bits / 8) ||
          v.getUint32(start + 8, true) !== rate * align
        )
          throw bad();
        break;
      }
      case "data":
        if (!fmt || data) throw bad();
        data = { offset: start, size: n };
        break;
    }
    offset = start + n + (n % 2);
  }
  if (!fmt || !data || !data.size || data.size % align !== 0) throw bad();
  const frames = data.size / align;
  if (frames > rate * 600) throw new Error("WAV 超过 600 秒预算。");
  if (
    sampleIndex !== undefined &&
    (!Number.isSafeInteger(sampleIndex) ||
      sampleIndex < 0 ||
      sampleIndex >= frames)
  )
    throw new Error("样本索引超出此 WAV 的样本帧范围。");
  const width = bits / 8;
  const full = 2 ** (bits - 1);
  const pcmStart = data.offset;
  const sample = (offset: number) => {
    const p = pcmStart + offset;
    return width === 2
      ? v.getInt16(p, true)
      : bytes[p] | (bytes[p + 1] << 8) | (v.getInt8(p + 2) << 16);
  };
  const count = Math.min(frames, waveformBins);
  const bins: Waveform["bins"] = [];
  for (let i = 0; i < count; i++) {
    const a = Math.floor((i * frames) / count),
      b = Math.floor(((i + 1) * frames) / count);
    let lo = full - 1,
      hi = -full;
    for (let p = a * align; p < b * align; p += width) {
      const s = sample(p);
      lo = Math.min(lo, s);
      hi = Math.max(hi, s);
    }
    bins.push([lo, hi]);
  }
  return {
    sample_rate: rate,
    channels,
    frames,
    bits_per_sample: bits,
    bins,
    ...(sampleIndex === undefined
      ? {}
      : {
          selected_sample: {
            index: sampleIndex,
            values: Array.from({ length: channels }, (_, ch) =>
              sample(sampleIndex * align + ch * width),
            ),
          },
        }),
  };
}

type JSONRecord = Record<string, unknown>;
const glbError = () => new Error("只支持有界、内嵌、未压缩的单 GLB 三角网格。");
function record(value: unknown): JSONRecord {
  if (!value || typeof value !== "object" || Array.isArray(value))
    throw glbError();
  return value as JSONRecord;
}
function list(value: unknown): unknown[] {
  if (!Array.isArray(value)) throw glbError();
  return value;
}
function integer(value: unknown, fallback?: number): number {
  if (value === undefined && fallback !== undefined) return fallback;
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < 0)
    throw glbError();
  return value;
}
export function parseGLBWireframe(bytes: Uint8Array): Wireframe {
  if (
    bytes.length < 28 ||
    bytes.length > glbByteLimit ||
    ascii(bytes, 0, 4) !== "glTF"
  )
    throw glbError();
  const v = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const j = v.getUint32(12, true);
  if (
    v.getUint32(4, true) !== 2 ||
    v.getUint32(8, true) !== bytes.length ||
    j < 1 ||
    j > 256 * 1024 ||
    j % 4 ||
    j > bytes.length - 28 ||
    ascii(bytes, 16, 4) !== "JSON"
  )
    throw glbError();
  const b = 20 + j,
    n = v.getUint32(b, true);
  if (
    !n ||
    n % 4 ||
    n !== bytes.length - b - 8 ||
    ascii(bytes, b + 4, 4) !== "BIN\u0000"
  )
    throw glbError();
  const doc = record(
    JSON.parse(
      new TextDecoder("utf-8", { fatal: true }).decode(bytes.subarray(20, b)),
    ),
  );
  const buffers = list(doc.buffers),
    meshes = list(doc.meshes);
  if (
    record(doc.asset).version !== "2.0" ||
    buffers.length !== 1 ||
    meshes.length !== 1 ||
    (doc.extensionsRequired !== undefined &&
      list(doc.extensionsRequired).length)
  )
    throw glbError();
  const buffer = record(buffers[0]),
    length = integer(buffer.byteLength);
  if (
    (buffer.uri !== undefined && buffer.uri !== "") ||
    length < 1 ||
    length > n ||
    n - length > 3
  )
    throw glbError();
  const primitives = list(record(meshes[0]).primitives);
  if (primitives.length !== 1) throw glbError();
  const p = record(primitives[0]);
  if (
    integer(p.mode, 4) !== 4 ||
    (p.extensions !== undefined && Object.keys(record(p.extensions)).length) ||
    (p.targets !== undefined && list(p.targets).length)
  )
    throw glbError();
  const accessors = list(doc.accessors),
    views = list(doc.bufferViews);
  const get = (
    index: unknown,
    components: number,
    componentType: number,
    max: number,
    type: string,
  ) => {
    const a = record(accessors[integer(index)]),
      view = record(views[integer(a.bufferView)]);
    const unit = componentType === 5121 ? 1 : componentType === 5123 ? 2 : 4;
    const size = unit * components,
      count = integer(a.count),
      offset = integer(a.byteOffset, 0);
    const start = integer(view.byteOffset, 0),
      extent = integer(view.byteLength),
      stride = integer(view.byteStride, 0);
    if (
      a.componentType !== componentType ||
      a.type !== type ||
      count < 1 ||
      count > max ||
      (a.normalized !== undefined && a.normalized !== false) ||
      a.sparse !== undefined ||
      integer(view.buffer) !== 0 ||
      !extent ||
      start > length ||
      extent > length - start ||
      offset > extent ||
      offset % unit ||
      start % unit ||
      (stride !== 0 && stride !== size) ||
      count * size > extent - offset
    )
      throw glbError();
    return { count, start: b + 8 + start + offset, unit };
  };
  const pos = get(
    record(p.attributes).POSITION,
    3,
    5126,
    objLimits.vertices,
    "VEC3",
  );
  const vertices: Wireframe["vertices"] = [];
  for (let i = 0; i < pos.count; i++) {
    const xyz = [0, 1, 2].map((j) =>
      v.getFloat32(pos.start + i * 12 + j * 4, true),
    );
    if (xyz.some((x) => !Number.isFinite(x) || Math.abs(x) > 1e9))
      throw glbError();
    vertices.push(xyz as [number, number, number]);
  }
  let count = vertices.length;
  let at = (i: number) => i;
  if (p.indices !== undefined) {
    const component = integer(
      record(accessors[integer(p.indices)]).componentType,
    );
    if (![5121, 5123, 5125].includes(component)) throw glbError();
    const ix = get(p.indices, 1, component, objLimits.faces * 3, "SCALAR");
    count = ix.count;
    at = (i) =>
      ix.unit === 1
        ? v.getUint8(ix.start + i)
        : ix.unit === 2
          ? v.getUint16(ix.start + 2 * i, true)
          : v.getUint32(ix.start + 4 * i, true);
  }
  if (count % 3 !== 0 || count / 3 > objLimits.faces) throw glbError();
  const seen = new Set<string>(),
    edges: Wireframe["edges"] = [];
  for (let i = 0; i < count; i += 3) {
    const triangle = [at(i), at(i + 1), at(i + 2)];
    for (let j = 0; j < 3; j++) {
      const a = triangle[j],
        b = triangle[(j + 1) % 3];
      if (a >= vertices.length || b >= vertices.length) throw glbError();
      if (a === b) continue;
      const low = Math.min(a, b),
        high = Math.max(a, b),
        key = `${low}/${high}`;
      if (!seen.has(key)) {
        if (edges.length >= objLimits.edges) throw glbError();
        seen.add(key);
        edges.push([low, high]);
      }
    }
  }
  if (!edges.length) throw glbError();
  return { vertices, edges, faces: count / 3, materialLibraries: [] };
}

export type VideoFrame = { seconds: number; url: string };
function waitMedia(
  video: HTMLVideoElement,
  event: string,
  signal: AbortSignal,
  deadline: number,
  start?: () => void,
): Promise<void> {
  return new Promise((resolve, reject) => {
    const finish = (error?: Error) => {
      clearTimeout(timer);
      video.removeEventListener(event, done);
      video.removeEventListener("error", failed);
      signal.removeEventListener("abort", cancelled);
      if (error) reject(error);
      else resolve();
    };
    const done = () => finish();
    const failed = () => finish(new Error("浏览器无法解码此视频。"));
    const cancelled = () => finish(new Error("已取消读取。"));
    const timer = setTimeout(
      () => finish(new Error("视频采样达到时间或授权上限。")),
      Math.max(0, deadline - Date.now()),
    );
    video.addEventListener(event, done, { once: true });
    video.addEventListener("error", failed, { once: true });
    signal.addEventListener("abort", cancelled, { once: true });
    if (signal.aborted || Date.now() >= deadline) cancelled();
    else {
      try {
        start?.();
      } catch {
        failed();
      }
    }
  });
}

// Samples at explicit fractions, rather than promising codec I-frame extraction.
export async function captureVideoFrames(
  bytes: Uint8Array<ArrayBuffer>,
  path: string,
  signal: AbortSignal,
  expires: number,
): Promise<VideoFrame[]> {
  const ext = path.split(".").pop()?.toLowerCase();
  const mp4 =
    ext === "mp4" && bytes.length >= 12 && ascii(bytes, 4, 4) === "ftyp";
  const webm =
    ext === "webm" &&
    bytes.length >= 4 &&
    [0x1a, 0x45, 0xdf, 0xa3].every((b, i) => bytes[i] === b);
  if (bytes.length > videoByteLimit || (!mp4 && !webm))
    throw new Error("只支持 32 MiB 内可由浏览器解码的 MP4/WebM。");
  const deadline = Math.min(expires, Date.now() + 20000);
  const video = document.createElement("video");
  video.preload = "metadata";
  video.muted = true;
  video.playsInline = true;
  const url = URL.createObjectURL(
    new Blob([bytes.buffer], { type: mp4 ? "video/mp4" : "video/webm" }),
  );
  try {
    await waitMedia(video, "loadedmetadata", signal, deadline, () => {
      video.src = url;
      video.load();
    });
    const duration = video.duration,
      width = video.videoWidth,
      height = video.videoHeight;
    if (
      !Number.isFinite(duration) ||
      duration < 0.1 ||
      duration > 600 ||
      !width ||
      !height ||
      width > 4096 ||
      height > 4096 ||
      width * height > imagePixelLimit
    )
      throw new Error("视频时长或像素尺寸超过采样预算。");
    const size = fitImage(width, height, 320);
    const canvas = document.createElement("canvas");
    canvas.width = size.width;
    canvas.height = size.height;
    const ctx = canvas.getContext("2d");
    if (!ctx) throw new Error("浏览器不支持本地帧采样。");
    const result: VideoFrame[] = [];
    for (const fraction of [0.1, 0.5, 0.9]) {
      const at = duration * fraction;
      await waitMedia(video, "seeked", signal, deadline, () => {
        video.currentTime = at;
      });
      if (video.readyState < HTMLMediaElement.HAVE_CURRENT_DATA)
        await waitMedia(video, "loadeddata", signal, deadline);
      if (signal.aborted || Date.now() >= deadline)
        throw new Error("视频采样已过期或取消。");
      ctx.drawImage(video, 0, 0, size.width, size.height);
      result.push({
        seconds: video.currentTime,
        url: canvas.toDataURL("image/png"),
      });
    }
    return result;
  } finally {
    video.pause();
    video.removeAttribute("src");
    video.load();
    URL.revokeObjectURL(url);
  }
}

export async function comparisonThumbnail(
  bytes: Uint8Array<ArrayBuffer>,
  signal: AbortSignal,
) {
  if (typeof createImageBitmap !== "function")
    throw new Error("浏览器不支持本地图像解码。");
  const dimensions = imageSize(bytes);
  const bitmap = await createImageBitmap(
    new Blob([bytes.buffer], { type: dimensions.mime }),
  );
  try {
    if (
      !(
        (bitmap.width === dimensions.width &&
          bitmap.height === dimensions.height) ||
        (bitmap.width === dimensions.height &&
          bitmap.height === dimensions.width)
      ) ||
      signal.aborted
    )
      throw new Error("图像尺寸不一致或已取消。");
    const size = fitImage(bitmap.width, bitmap.height, 512);
    const canvas = document.createElement("canvas");
    canvas.width = size.width;
    canvas.height = size.height;
    const ctx = canvas.getContext("2d");
    if (!ctx) throw new Error("浏览器不支持本地图像比较。");
    ctx.drawImage(bitmap, 0, 0, size.width, size.height);
    return {
      url: canvas.toDataURL("image/png"),
      width: bitmap.width,
      height: bitmap.height,
    };
  } finally {
    bitmap.close();
  }
}
