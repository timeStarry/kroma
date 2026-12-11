/**
 * 1:1 Tone Curve Editor (`DESIGN.md` Section 4)
 * - Recessed 1:1 square canvas with live luminance histogram underlay
 * - Channel tabs [RGB | R | G | B]
 * - Exact Fritsch-Carlson monotone cubic Hermite LUT shared with pipeline.rs & webgl.ts
 * - Click to add point (up to 16), drag to shape, double-click or right-click to delete
 */
import { createEffect, createSignal, onMount } from "solid-js";
import {
  buildMonotoneCurveLut,
  clamp,
  type CurveChannelKey,
  type CurvePoint,
  type CurveRecipe,
} from "../engine/recipe";
import type { HistogramTelemetry } from "../engine/webgl";
import { ResetIcon } from "./Icons";

export interface ToneCurveProps {
  value: CurveRecipe;
  telemetry: HistogramTelemetry | null;
  disabled?: boolean;
  highlighted?: boolean;
  onChange: (next: CurveRecipe) => void;
  onCommit?: () => void;
}

const CHANNELS: { key: CurveChannelKey; label: string; colorVar: string }[] = [
  { key: "rgb", label: "RGB", colorVar: "--kr-curve-rgb" },
  { key: "red", label: "R", colorVar: "--kr-curve-r" },
  { key: "green", label: "G", colorVar: "--kr-curve-g" },
  { key: "blue", label: "B", colorVar: "--kr-curve-b" },
];

export function ToneCurve(props: ToneCurveProps) {
  const [channel, setChannel] = createSignal<CurveChannelKey>("rgb");
  let canvasRef: HTMLCanvasElement | undefined;
  let dragIndex = -1;

  const activePoints = (): CurvePoint[] => {
    const pts = props.value[channel()];
    return pts.length >= 2 ? pts : [[0, 0], [1, 1]];
  };

  const setChannelPoints = (pts: CurvePoint[]) => {
    const isIdentity =
      pts.length === 2 &&
      Math.abs(pts[0][0]) < 1e-3 &&
      Math.abs(pts[0][1]) < 1e-3 &&
      Math.abs(pts[1][0] - 1) < 1e-3 &&
      Math.abs(pts[1][1] - 1) < 1e-3;
    props.onChange({
      ...props.value,
      [channel()]: isIdentity ? [] : pts,
    });
  };

  const draw = () => {
    const canvas = canvasRef;
    if (!canvas) return;
    const rect = canvas.getBoundingClientRect();
    const cssSize = Math.max(180, Math.round(rect.width || 220));
    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    if (canvas.width !== cssSize * dpr || canvas.height !== cssSize * dpr) {
      canvas.width = cssSize * dpr;
      canvas.height = cssSize * dpr;
    }
    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    const w = canvas.width;
    const h = canvas.height;
    const pad = 8 * dpr;
    const inner = w - pad * 2;
    const styles = getComputedStyle(document.documentElement);

    const bgInset = styles.getPropertyValue("--kr-bg-inset").trim() || "#101010";
    const gridCol = styles.getPropertyValue("--kr-border-subtle").trim() || "rgba(255,255,255,0.07)";
    const histCol = styles.getPropertyValue("--kr-hist-luma").trim() || "rgba(235,235,235,0.28)";
    const chSpec = CHANNELS.find((c) => c.key === channel())!;
    const strokeCol = styles.getPropertyValue(chSpec.colorVar).trim() || "#e6e6e6";
    const accent = styles.getPropertyValue("--kr-accent").trim() || "#d99b43";

    ctx.fillStyle = bgInset;
    ctx.fillRect(0, 0, w, h);

    // 4x4 optical grid
    ctx.strokeStyle = gridCol;
    ctx.lineWidth = 1 * dpr;
    for (let i = 0; i <= 4; i++) {
      const p = pad + (inner * i) / 4;
      ctx.beginPath();
      ctx.moveTo(p, pad);
      ctx.lineTo(p, pad + inner);
      ctx.stroke();
      ctx.beginPath();
      ctx.moveTo(pad, p);
      ctx.lineTo(pad + inner, p);
      ctx.stroke();
    }

    // Identity diagonal guide
    ctx.beginPath();
    ctx.setLineDash([3 * dpr, 3 * dpr]);
    ctx.moveTo(pad, pad + inner);
    ctx.lineTo(pad + inner, pad);
    ctx.stroke();
    ctx.setLineDash([]);

    // Live luminance histogram underlay
    const tel = props.telemetry;
    if (tel && tel.maxBin > 0) {
      const bins =
        channel() === "red"
          ? tel.r
          : channel() === "green"
            ? tel.g
            : channel() === "blue"
              ? tel.b
              : tel.luma;
      ctx.fillStyle = histCol;
      ctx.beginPath();
      ctx.moveTo(pad, pad + inner);
      for (let i = 0; i < 256; i++) {
        const x = pad + (i / 255) * inner;
        const norm = Math.min(1, bins[i] / tel.maxBin);
        const y = pad + inner - norm * inner * 0.72;
        ctx.lineTo(x, y);
      }
      ctx.lineTo(pad + inner, pad + inner);
      ctx.closePath();
      ctx.fill();
    }

    // Fritsch-Carlson Monotone Cubic Spline LUT curve
    const pts = activePoints();
    const lut = buildMonotoneCurveLut(pts);
    ctx.strokeStyle = strokeCol;
    ctx.lineWidth = 1.8 * dpr;
    ctx.beginPath();
    for (let i = 0; i < 256; i++) {
      const x = pad + (i / 255) * inner;
      const y = pad + (1 - lut[i]) * inner;
      if (i === 0) ctx.moveTo(x, y);
      else ctx.lineTo(x, y);
    }
    ctx.stroke();

    // Control points
    for (let i = 0; i < pts.length; i++) {
      const px = pad + pts[i][0] * inner;
      const py = pad + (1 - pts[i][1]) * inner;
      ctx.beginPath();
      ctx.arc(px, py, 4.2 * dpr, 0, Math.PI * 2);
      ctx.fillStyle = i === dragIndex ? accent : bgInset;
      ctx.fill();
      ctx.strokeStyle = i === dragIndex ? accent : strokeCol;
      ctx.lineWidth = 1.6 * dpr;
      ctx.stroke();
    }
  };

  onMount(draw);
  createEffect(() => {
    void props.value;
    void props.telemetry;
    void channel();
    draw();
  });

  const toNorm = (e: PointerEvent | MouseEvent): [number, number] => {
    const rect = canvasRef!.getBoundingClientRect();
    const pad = 8;
    const inner = Math.max(1, rect.width - pad * 2);
    const nx = clamp((e.clientX - rect.left - pad) / inner, 0, 1);
    const ny = clamp(1 - (e.clientY - rect.top - pad) / inner, 0, 1);
    return [nx, ny];
  };

  const findHitPoint = (nx: number, ny: number, pts: CurvePoint[]): number => {
    let best = -1;
    let bestDist = 0.065;
    for (let i = 0; i < pts.length; i++) {
      const d = Math.hypot(pts[i][0] - nx, pts[i][1] - ny);
      if (d < bestDist) {
        bestDist = d;
        best = i;
      }
    }
    return best;
  };

  return (
    <div
      id="ctrl-curve-editor"
      class="kr-curve-editor"
      classList={{ "is-highlighted": Boolean(props.highlighted) }}
    >
      <div class="kr-curve-toolbar">
        <div class="kr-segmented kr-segmented-sm" role="tablist" aria-label="曲线通道">
          {CHANNELS.map((ch) => (
            <button
              type="button"
              role="tab"
              class="kr-seg-btn"
              classList={{
                "is-active": channel() === ch.key,
                "has-dot": props.value[ch.key].length >= 2,
              }}
              aria-selected={channel() === ch.key}
              onClick={() => setChannel(ch.key)}
            >
              {ch.label}
            </button>
          ))}
        </div>
        <button
          type="button"
          class="kr-icon-btn"
          title="复位当前通道曲线"
          aria-label="复位当前通道曲线"
          disabled={props.disabled}
          onClick={() => {
            setChannelPoints([[0, 0], [1, 1]]);
            props.onCommit?.();
          }}
        >
          <ResetIcon size={13} />
        </button>
      </div>

      <div class="kr-curve-canvas-wrap">
        <canvas
          ref={canvasRef}
          class="kr-curve-canvas"
          aria-label="色调曲线交互画布，单击添加控制点，双击删除控制点"
          onPointerDown={(e) => {
            if (props.disabled || e.button !== 0) return;
            const [nx, ny] = toNorm(e);
            const pts = activePoints().map((p): CurvePoint => [p[0], p[1]]);
            const hit = findHitPoint(nx, ny, pts);
            if (hit !== -1) {
              dragIndex = hit;
            } else if (pts.length < 16) {
              pts.push([nx, ny]);
              pts.sort((a, b) => a[0] - b[0]);
              dragIndex = pts.findIndex((p) => p[0] === nx && p[1] === ny);
              setChannelPoints(pts);
            }
            e.currentTarget.setPointerCapture(e.pointerId);
            draw();
          }}
          onPointerMove={(e) => {
            if (dragIndex === -1 || props.disabled) return;
            const [nx, ny] = toNorm(e);
            const pts = activePoints().map((p): CurvePoint => [p[0], p[1]]);
            const minX = dragIndex === 0 ? 0 : pts[dragIndex - 1][0] + 0.015;
            const maxX = dragIndex === pts.length - 1 ? 1 : pts[dragIndex + 1][0] - 0.015;
            pts[dragIndex] = [clamp(nx, minX, maxX), ny];
            setChannelPoints(pts);
          }}
          onPointerUp={(e) => {
            if (dragIndex === -1) return;
            dragIndex = -1;
            e.currentTarget.releasePointerCapture(e.pointerId);
            props.onCommit?.();
            draw();
          }}
          onDblClick={(e) => {
            if (props.disabled) return;
            const [nx, ny] = toNorm(e);
            const pts = activePoints().map((p): CurvePoint => [p[0], p[1]]);
            const hit = findHitPoint(nx, ny, pts);
            if (hit > 0 && hit < pts.length - 1 && pts.length > 2) {
              pts.splice(hit, 1);
              setChannelPoints(pts);
              props.onCommit?.();
            }
          }}
          onContextMenu={(e) => {
            e.preventDefault();
            if (props.disabled) return;
            const [nx, ny] = toNorm(e);
            const pts = activePoints().map((p): CurvePoint => [p[0], p[1]]);
            const hit = findHitPoint(nx, ny, pts);
            if (hit > 0 && hit < pts.length - 1 && pts.length > 2) {
              pts.splice(hit, 1);
              setChannelPoints(pts);
              props.onCommit?.();
            }
          }}
        />
      </div>
    </div>
  );
}
