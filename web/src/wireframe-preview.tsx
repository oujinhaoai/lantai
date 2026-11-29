import { useEffect, useRef, useState } from "react";
import type { Wireframe } from "./asset-tools";

export function WireframeCanvas({
  model,
  format = "OBJ",
}: {
  model: Wireframe;
  format?: "OBJ" | "GLB";
}) {
  const canvas = useRef<HTMLCanvasElement>(null);
  const [yaw, setYaw] = useState(30);
  const [pitch, setPitch] = useState(20);
  useEffect(() => {
    const ctx = canvas.current?.getContext("2d");
    if (!ctx) return;
    const a = (yaw * Math.PI) / 180,
      b = (pitch * Math.PI) / 180;
    const min = [Infinity, Infinity, Infinity],
      max = [-Infinity, -Infinity, -Infinity];
    for (const vertex of model.vertices)
      for (let i = 0; i < 3; i++) {
        min[i] = Math.min(min[i], vertex[i]);
        max[i] = Math.max(max[i], vertex[i]);
      }
    const middle = min.map((v, i) => (v + max[i]) / 2);
    const scale = 300 / Math.max(1e-12, ...max.map((v, i) => v - min[i]));
    const points = model.vertices.map(([x, y, z]) => {
      x -= middle[0];
      y -= middle[1];
      z -= middle[2];
      const rx = x * Math.cos(a) - z * Math.sin(a);
      const rz = x * Math.sin(a) + z * Math.cos(a);
      return [
        380 + rx * scale,
        230 - (y * Math.cos(b) - rz * Math.sin(b)) * scale,
      ];
    });
    ctx.fillStyle = "#f2f5f4";
    ctx.fillRect(0, 0, 760, 460);
    ctx.strokeStyle = "#235b4e";
    ctx.lineWidth = 1;
    ctx.beginPath();
    for (const [from, to] of model.edges) {
      ctx.moveTo(points[from][0], points[from][1]);
      ctx.lineTo(points[to][0], points[to][1]);
    }
    ctx.stroke();
  }, [model, yaw, pitch]);
  return (
    <div className="asset-wireframe">
      <canvas
        ref={canvas}
        width={760}
        height={460}
        role="img"
        aria-label={`${format} 线框，${model.vertices.length} 顶点、${model.faces} 个面`}
      />
      <div className="asset-editor-grid">
        <label>
          水平旋转 {yaw}°
          <input
            type="range"
            min="-180"
            max="180"
            value={yaw}
            onChange={(event) => setYaw(Number(event.target.value))}
          />
        </label>
        <label>
          垂直旋转 {pitch}°
          <input
            type="range"
            min="-90"
            max="90"
            value={pitch}
            onChange={(event) => setPitch(Number(event.target.value))}
          />
        </label>
      </div>
      <p>
        {model.vertices.length.toLocaleString()} 顶点 ·{" "}
        {model.edges.length.toLocaleString()} 边 ·{" "}
        {model.faces.toLocaleString()} 面。
        {format === "OBJ"
          ? `未加载 ${model.materialLibraries.length} 个材质库声明`
          : "仅原始网格坐标，不应用场景变换或动画"}
        ；不请求纹理或外部路径。
      </p>
    </div>
  );
}
