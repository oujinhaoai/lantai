import { useEffect, useRef, useState } from "react";
import { APIError, hasCSRF, isSessionError, message } from "./api";
import {
  authorizeAssetFile,
  readAssetFile,
  grantStillValid,
} from "./asset-read";
import {
  imageByteLimit,
  mediaToolFormat,
  type FileDifference,
} from "./asset-tools";
import { comparisonThumbnail } from "./media-review";

type Thumb = Awaited<ReturnType<typeof comparisonThumbnail>>;
export function VisualVersionCompare({
  assetID,
  beforeID,
  afterID,
  beforeNumber,
  afterNumber,
  files,
  expire,
}: {
  assetID: string;
  beforeID: string;
  afterID: string;
  beforeNumber: number;
  afterNumber: number;
  files: FileDifference[];
  expire: (error: unknown) => void;
}) {
  const choices = files.filter(
    (f) =>
      f.before &&
      f.after &&
      mediaToolFormat(f.path) === "image" &&
      f.before.size <= imageByteLimit &&
      f.after.size <= imageByteLimit,
  );
  const [path, setPath] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>();
  const [result, setResult] = useState<{
    before: Thumb;
    after: Thumb;
    expires: number;
  }>();
  const request = useRef<AbortController | null>(null);
  const lock = useRef(false);
  useEffect(() => () => request.current?.abort(), []);
  useEffect(() => {
    if (!result) return;
    const timer = setTimeout(
      () => {
        setResult(undefined);
        setError(new Error("读取授权已到期，图像比较已移除。"));
      },
      Math.max(0, result.expires - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [result]);
  if (beforeID === afterID || !choices.length) return null;
  const run = async () => {
    if (lock.current) return;
    const selected = choices.find((f) => f.path === path);
    if (!selected?.before || !selected.after) return;
    lock.current = true;
    const controller = new AbortController();
    request.current = controller;
    setBusy(true);
    setError(undefined);
    setResult(undefined);
    const common = {
      assetID,
      purpose: "archive_review" as const,
      byteLimit: imageByteLimit,
      signal: controller.signal,
    };
    const a = { ...common, versionID: beforeID, file: selected.before };
    const b = { ...common, versionID: afterID, file: selected.after };
    try {
      // Both exact read grants must still be accepted before any comparison is
      // displayed. The selected files are SHA-256 checked independently.
      const left = await readAssetFile(a);
      const right = await readAssetFile(b);
      const before = await comparisonThumbnail(left.bytes, controller.signal);
      const after = await comparisonThumbnail(right.bytes, controller.signal);
      const finalLeft = await authorizeAssetFile(a);
      const finalRight = await authorizeAssetFile(b);
      const expires = Math.min(
        left.expires,
        right.expires,
        finalLeft.expires,
        finalRight.expires,
      );
      if (!controller.signal.aborted && grantStillValid(expires))
        setResult({ before, after, expires });
    } catch (value) {
      if (!controller.signal.aborted) {
        if (isSessionError(value)) expire(value);
        else setError(value);
      }
    } finally {
      lock.current = false;
      if (!controller.signal.aborted) setBusy(false);
    }
  };
  return (
    <section className="asset-tools panel" aria-label="固定版本图像并排比较">
      <h3>固定版本图像并排比较</h3>
      <p className="subtle">
        选择两版均存在的静态 PNG/JPEG/WebP 路径；每图至多 16 MiB 和 16,777,216
        像素。分别取得当前 archive_review 授权并核对 SHA-256；缩放至 512px
        以内，仅用于视觉查看，不是自动审定、像素配准或语义差异。
      </p>
      <label>
        两版共同图片
        <select
          value={path}
          disabled={busy}
          onChange={(event) => {
            setPath(event.target.value);
            setResult(undefined);
            setError(undefined);
          }}
        >
          <option value="">请选择图片</option>
          {choices.slice(0, 256).map((f) => (
            <option key={f.path} value={f.path}>
              {f.path}
            </option>
          ))}
        </select>
      </label>
      {choices.length > 256 && (
        <p className="notice">仅列出前 256 个可用共同图片；不是完整工作集。</p>
      )}
      <div className="preview-actions">
        <button
          className="secondary"
          disabled={!hasCSRF() || !path || busy}
          onClick={() => void run()}
        >
          {busy ? "正在核验两版…" : "并排查看两版"}
        </button>
        {(busy || result) && (
          <button
            className="text-button"
            onClick={() => {
              request.current?.abort();
              setBusy(false);
              setResult(undefined);
            }}
          >
            关闭比较
          </button>
        )}
      </div>
      {!!error && (
        <p className="error" role="alert">
          {error instanceof APIError
            ? message(error)
            : error instanceof Error
              ? error.message
              : message(error)}
        </p>
      )}
      {result && (
        <div className="media-review-grid" aria-label="两版图像结果">
          <figure>
            <img src={result.before.url} alt={`基线 v${beforeNumber} 图像`} />
            <figcaption>
              基线 v{beforeNumber} · {result.before.width}×
              {result.before.height}
            </figcaption>
          </figure>
          <figure>
            <img src={result.after.url} alt={`当前 v${afterNumber} 图像`} />
            <figcaption>
              当前 v{afterNumber} · {result.after.width}×{result.after.height}
            </figcaption>
          </figure>
        </div>
      )}
    </section>
  );
}
