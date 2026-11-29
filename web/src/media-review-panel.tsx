import { useEffect, useRef, useState } from "react";
import { APIError, hasCSRF, isSessionError, message } from "./api";
import { authorizeAssetFile, readAssetFile } from "./asset-read";
import type { ManifestFile, Wireframe } from "./asset-tools";
import {
  captureVideoFrames,
  glbByteLimit,
  parseGLBWireframe,
  pcm16Waveform,
  videoByteLimit,
  wavByteLimit,
  type VideoFrame,
  type Waveform,
} from "./media-review";
import { WireframeCanvas } from "./wireframe-preview";

type Format = "video" | "wav" | "glb";
type Result =
  | { kind: "video"; frames: VideoFrame[]; expires: number }
  | { kind: "wav"; waveform: Waveform; expires: number }
  | { kind: "glb"; model: Wireframe; expires: number };
const details = {
  video: {
    title: "视频定点帧",
    action: "生成三帧预览",
    limit: videoByteLimit,
    note: "MP4/WebM，最多 32 MiB、600 秒、4096×4096 以内；浏览器在 10%、50%、90% 处定点采样。不是编码 I 帧识别或通用转码。",
  },
  wav: {
    title: "WAV 音频波形",
    action: "生成音频波形",
    limit: wavByteLimit,
    note: "仅未压缩 PCM16 RIFF/WAVE，单/双声道，至多 16 MiB、600 秒。256 个时段的多声道最小/最大峰值，不解码压缩音频。",
  },
  glb: {
    title: "GLB 网格预览",
    action: "读取并显示 GLB 线框",
    limit: glbByteLimit,
    note: "仅 8 MiB 内未压缩、单网格单三角 primitive 的内嵌二进制 GLB。显示原始坐标，不应用场景变换、材质、纹理、蒙皮或动画。",
  },
} as const;

export function MediaReviewPanel({
  assetID,
  versionID,
  file,
  format,
  expire,
}: {
  assetID: string;
  versionID: string;
  file: ManifestFile;
  format: Format;
  expire: (error: unknown) => void;
}) {
  const config = details[format];
  const [result, setResult] = useState<Result>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const request = useRef<AbortController | null>(null);
  const locked = useRef(false);
  useEffect(() => () => request.current?.abort(), []);
  useEffect(() => {
    if (!result) return;
    const timer = setTimeout(
      () => {
        setResult(undefined);
        setError(new Error("读取授权已到期，预览已移除。"));
      },
      Math.max(0, result.expires - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [result]);
  const run = async () => {
    if (locked.current) return;
    locked.current = true;
    const controller = new AbortController();
    request.current = controller;
    setBusy(true);
    setResult(undefined);
    setError(undefined);
    const options = {
      assetID,
      versionID,
      file,
      purpose: "archive_review" as const,
      byteLimit: config.limit,
      signal: controller.signal,
    };
    try {
      const { bytes, expires } = await readAssetFile(options);
      let next: Result;
      switch (format) {
        case "wav":
          next = { kind: format, waveform: pcm16Waveform(bytes), expires };
          break;
        case "glb":
          next = { kind: format, model: parseGLBWireframe(bytes), expires };
          break;
        case "video":
          next = {
            kind: format,
            frames: await captureVideoFrames(
              bytes,
              file.path,
              controller.signal,
              expires,
            ),
            expires,
          };
          break;
      }
      if (controller.signal.aborted || expires <= Date.now()) return;
      // Recheck the same fixed file and purpose after processing. No fallback
      // to raw_export, no upload, no continuing claim of authority.
      const verified = await authorizeAssetFile(options);
      next.expires = Math.min(expires, verified.expires);
      if (!controller.signal.aborted && next.expires > Date.now())
        setResult(next);
    } catch (value) {
      if (!controller.signal.aborted) {
        if (isSessionError(value)) expire(value);
        else setError(value);
      }
    } finally {
      locked.current = false;
      if (!controller.signal.aborted) setBusy(false);
    }
  };
  return (
    <section className="asset-tools panel" aria-label={config.title}>
      <h3>{config.title}</h3>
      <p className="subtle">
        {config.note} 只在本页显示，未修改或自动入馆原件。
      </p>
      <div className="preview-actions">
        <button
          className="secondary"
          disabled={!hasCSRF() || busy || file.size > config.limit}
          onClick={() => void run()}
        >
          {busy ? "正在核验并处理…" : config.action}
        </button>
        {(result || busy) && (
          <button
            className="text-button"
            onClick={() => {
              request.current?.abort();
              setBusy(false);
              setResult(undefined);
            }}
          >
            关闭本地预览
          </button>
        )}
      </div>
      {file.size > config.limit && (
        <p className="notice">文件超过工具预算，未读取。</p>
      )}
      {busy && <p role="status">正在核验固定版本完整字节并生成本地预览…</p>}
      {!!error && (
        <p role="alert" className="error">
          {error instanceof APIError
            ? message(error)
            : error instanceof Error
              ? error.message
              : message(error)}
        </p>
      )}
      {result?.kind === "video" && (
        <div className="media-review-grid" aria-label="视频三帧结果">
          {result.frames.map((frame, i) => (
            <figure key={i}>
              <img
                src={frame.url}
                alt={`采样帧 ${i + 1}，约 ${frame.seconds.toFixed(2)} 秒`}
              />
              <figcaption>约 {frame.seconds.toFixed(2)} 秒</figcaption>
            </figure>
          ))}
        </div>
      )}
      {result?.kind === "wav" && <WaveformView data={result.waveform} />}
      {result?.kind === "glb" && (
        <WireframeCanvas model={result.model} format="GLB" />
      )}
    </section>
  );
}

function WaveformView({ data }: { data: Waveform }) {
  return (
    <figure className="waveform-preview">
      <svg viewBox="0 0 512 100" role="img" aria-label="PCM16 音频峰值波形">
        <line x1="0" y1="50" x2="512" y2="50" className="waveform-axis" />
        {data.bins.map(([lo, hi], i) => {
          const x = ((i + 0.5) * 512) / data.bins.length;
          return (
            <line
              key={i}
              x1={x}
              x2={x}
              y1={50 - (hi / 32768) * 47}
              y2={50 - (lo / 32768) * 47}
              className="waveform-peak"
            />
          );
        })}
      </svg>
      <figcaption>
        {(data.frames / data.sample_rate).toFixed(2)} 秒 · {data.sample_rate} Hz
        · {data.channels} 声道 · {data.bins.length} 个峰值区间
      </figcaption>
    </figure>
  );
}
