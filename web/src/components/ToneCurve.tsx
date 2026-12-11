/**
 * 1:1 Tone Curve Editor (`DESIGN.md` Section 4 · R2 Hardened)
 * - Recessed 1:1 square canvas with live luminance histogram underlay + ResizeObserver
 * - Exact Fritsch-Carlson monotone cubic Hermite LUT shared with pipeline.rs & webgl.ts
 * - Pointer + full keyboard control point editing (Arrow keys nudge/switch, Delete removes)
 */
import { createEffect, createSignal, onCleanup, onMount } from "solid-js";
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
  const [selectedIndex, setSelectedIndex] = createSignal(0);
  let canvasRef: HTMLCanvasElement | undefined;
  let dragIndex = -1;
  let activePointerId: number | null = null;
  const MIN_X_GAP = 0.015;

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
    const cssSize = Math.max(160, Math.round(rect.width || 220));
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
    const gridCol =
      styles.getPropertyValue("--kr-border-subtle").trim() || "rgba(255,255,255,0.07)";
    const histCol = styles.getPropertyValue("--kr-hist-luma").trim() || "rgba(235,235,235,0.28)";
    const chSpec = CHANNELS.find((c) => c.key === channel())!;
    const strokeCol = styles.getPropertyValue(chSpec.colorVar).trim() || "#e6e6e6";
    const accent = styles.getPropertyValue("--kr-accent").trim() || "#d99b43";

    ctx.fillStyle = bgInset;
    ctx.fillRect(0, 0, w, h);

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

    ctx.beginPath();
    ctx.setLineDash([3 * dpr, 3 * dpr]);
    ctx.moveTo(pad, pad + inner);
    ctx.lineTo(pad + inner, pad);
    ctx.stroke();
    ctx.setLineDash([]);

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

    const activeIdx = dragIndex !== -1 ? dragIndex : selectedIndex();
    for (let i = 0; i < pts.length; i++) {
      const px = pad + pts[i][0] * inner;
      const py = pad + (1 - pts[i][1]) * inner;
      const isActive = i === activeIdx;
      ctx.beginPath();
      ctx.arc(px, py, (isActive ? 4.6 : 3.8) * dpr, 0, Math.PI * 2);
      ctx.fillStyle = isActive ? accent : bgInset;
      ctx.fill();
      ctx.strokeStyle = isActive ? accent : strokeCol;
      ctx.lineWidth = 1.6 * dpr;
      ctx.stroke();
    }
  };

  onMount(() => {
    draw();
    if (canvasRef && typeof ResizeObserver !== "undefined") {
      const ro = new ResizeObserver(() => draw());
      ro.observe(canvasRef);
      onCleanup(() => ro.disconnect());
    }
  });

  createEffect(() => {
    void props.value;
    void props.telemetry;
    void channel();
    void selectedIndex();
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
              onClick={() => {
                setChannel(ch.key);
                setSelectedIndex(0);
              }}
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
            setSelectedIndex(0);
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
          tabindex={props.disabled ? -1 : 0}
          role="application"
          aria-label="色调曲线交互画布，单击添加控制点，方向键微调控制点，Delete 删除控制点"
          onKeyDown={(e) => {
            if (props.disabled) return;
            const pts = activePoints().map((p): CurvePoint => [p[0], p[1]]);
            const idx = clamp(selectedIndex(), 0, pts.length - 1);
            const step = e.shiftKey ? 0.005 : 0.025;
            if (e.key === "ArrowUp") {
              e.preventDefault();
              pts[idx] = [pts[idx][0], clamp(pts[idx][1] + step, 0, 1)];
              setChannelPoints(pts);
            } else if (e.key === "ArrowDown") {
              e.preventDefault();
              pts[idx] = [pts[idx][0], clamp(pts[idx][1] - step, 0, 1)];
              setChannelPoints(pts);
            } else if (e.key === "ArrowLeft") {
              e.preventDefault();
              if (e.altKey) {
                setSelectedIndex(Math.max(0, idx - 1));
              } else if (idx > 0 && idx < pts.length - 1) {
                const minX = pts[idx - 1][0] + 0.015;
                pts[idx] = [clamp(pts[idx][0] - step, minX, pts[idx + 1][0] - 0.015), pts[idx][1]];
                setChannelPoints(pts);
              } else {
                setSelectedIndex(Math.max(0, idx - 1));
              }
            } else if (e.key === "ArrowRight") {
              e.preventDefault();
              if (e.altKey) {
                setSelectedIndex(Math.min(pts.length - 1, idx + 1));
              } else if (idx > 0 && idx < pts.length - 1) {
                const maxX = pts[idx + 1][0] - 0.015;
                pts[idx] = [clamp(pts[idx][0] + step, pts[idx - 1][0] + 0.015, maxX), pts[idx][1]];
                setChannelPoints(pts);
              } else {
                setSelectedIndex(Math.min(pts.length - 1, idx + 1));
              }
            } else if (e.key === "Backspace" || e.key === "Delete") {
              if (idx > 0 && idx < pts.length - 1 && pts.length > 2) {
                e.preventDefault();
                pts.splice(idx, 1);
                setSelectedIndex(Math.max(0, idx - 1));
                setChannelPoints(pts);
                props.onCommit?.();
              }
            }
          }}
          onKeyUp={(e) => {
            if (["ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight"].includes(e.key)) {
              props.onCommit?.();
            }
          }}
          onPointerDown={(e) => {
            if (props.disabled || e.button !== 0 || activePointerId !== null) return;
            const [nx, ny] = toNorm(e);
            const pts = activePoints().map((p): CurvePoint => [p[0], p[1]]);
            const hit = findHitPoint(nx, ny, pts);
            if (hit !== -1) {
              dragIndex = hit;
              setSelectedIndex(hit);
            } else if (pts.length < 16) {
              // Enforce strict >= 0.015 X-spacing & keep endpoints locked at x=0 and x=1
              const insertX = clamp(nx, MIN_X_GAP, 1 - MIN_X_GAP);
              const tooClose = pts.findIndex((p) => Math.abs(p[0] - insertX) < MIN_X_GAP);
              if (tooClose !== -1) {
                dragIndex = tooClose;
                setSelectedIndex(tooClose);
              } else {
                pts.push([insertX, ny]);
                pts.sort((a, b) => a[0] - b[0]);
                dragIndex = pts.findIndex((p) => p[0] === insertX && p[1] === ny);
                setSelectedIndex(dragIndex);
                setChannelPoints(pts);
              }
            }
            if (dragIndex !== -1) {
              activePointerId = e.pointerId;
              e.currentTarget.setPointerCapture(e.pointerId);
            }
            draw();
          }}
          onPointerMove={(e) => {
            if (dragIndex === -1 || activePointerId !== e.pointerId || props.disabled) return;
            const [nx, ny] = toNorm(e);
            const pts = activePoints().map((p): CurvePoint => [p[0], p[1]]);
            if (dragIndex === 0) {
              // Lock black-point endpoint strictly at x = 0
              pts[0] = [0, ny];
            } else if (dragIndex === pts.length - 1) {
              // Lock white-point endpoint strictly at x = 1
              pts[dragIndex] = [1, ny];
            } else {
              const minX = pts[dragIndex - 1][0] + MIN_X_GAP;
              const maxX = pts[dragIndex + 1][0] - MIN_X_GAP;
              pts[dragIndex] = [clamp(nx, minX, maxX), ny];
            }
            setChannelPoints(pts);
          }}
          onPointerUp={(e) => {
            if (dragIndex === -1 || activePointerId !== e.pointerId) return;
            dragIndex = -1;
            activePointerId = null;
            try {
              if (e.currentTarget.hasPointerCapture(e.pointerId)) {
                e.currentTarget.releasePointerCapture(e.pointerId);
              }
            } catch {
              // ignore
            }
            props.onCommit?.();
            draw();
          }}
          onPointerCancel={(e) => {
            if (dragIndex === -1 || activePointerId !== e.pointerId) return;
            dragIndex = -1;
            activePointerId = null;
            props.onCommit?.();
            draw();
          }}
          onLostPointerCapture={() => {
            if (dragIndex === -1 && activePointerId === null) return;
            dragIndex = -1;
            activePointerId = null;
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
              setSelectedIndex(Math.max(0, hit - 1));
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
              setSelectedIndex(Math.max(0, hit - 1));
              setChannelPoints(pts);
              props.onCommit?.();
            }
          }}
        />
      </div>
    </div>
  );
}
