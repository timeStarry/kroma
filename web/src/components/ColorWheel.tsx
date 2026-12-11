/**
 * 3-Way Darkroom Color Grading Wheels (`DESIGN.md` Section 4)
 * - Top segmented switcher: [阴影 | 中间调 | 高光 | 总览]
 * - Default single-zone 168px low-luminance calibration wheel + dedicated luminance slider
 * - Plus Balance & Blending sliders; Shift+drag 0.1x precision; double-click resets wheel
 */
import { createEffect, createSignal, onMount, Show } from "solid-js";
import { clamp, type ColorGradingRecipe, type ColorWheelValue } from "../engine/recipe";
import { GradingSlider } from "./GradingSlider";

type WheelZone = "shadows" | "midtones" | "highlights";
type WheelTab = WheelZone | "overview";

export interface ColorWheelProps {
  value: ColorGradingRecipe;
  disabled?: boolean;
  highlightControlId?: string | null;
  onChange: (next: ColorGradingRecipe) => void;
  onCommit?: () => void;
}

function hsvToRgb(hDeg: number, s: number, v: number): [number, number, number] {
  const h = ((hDeg % 360) + 360) % 360;
  const c = v * s;
  const x = c * (1 - Math.abs(((h / 60) % 2) - 1));
  const m = v - c;
  let r = 0;
  let g = 0;
  let b = 0;
  if (h < 60) [r, g, b] = [c, x, 0];
  else if (h < 120) [r, g, b] = [x, c, 0];
  else if (h < 180) [r, g, b] = [0, c, x];
  else if (h < 240) [r, g, b] = [0, x, c];
  else if (h < 300) [r, g, b] = [x, 0, c];
  else [r, g, b] = [c, 0, x];
  return [Math.round((r + m) * 255), Math.round((g + m) * 255), Math.round((b + m) * 255)];
}

function SingleWheelCanvas(props: {
  size: number;
  label: string;
  wheel: ColorWheelValue;
  disabled?: boolean;
  onUpdate: (next: ColorWheelValue) => void;
  onCommit?: () => void;
}) {
  let canvasRef: HTMLCanvasElement | undefined;
  let dragging = false;
  let prevX = 0;
  let prevY = 0;

  const draw = () => {
    const canvas = canvasRef;
    if (!canvas) return;
    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    const size = props.size;
    if (canvas.width !== Math.round(size * dpr) || canvas.height !== Math.round(size * dpr)) {
      canvas.width = Math.round(size * dpr);
      canvas.height = Math.round(size * dpr);
    }
    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    const w = canvas.width;
    const h = canvas.height;
    const cx = w / 2;
    const cy = h / 2;
    const radius = Math.min(cx, cy) - 4 * dpr;

    ctx.clearRect(0, 0, w, h);

    // Draw low-luminance darkroom calibration color disc
    const img = ctx.createImageData(w, h);
    for (let py = 0; py < h; py++) {
      for (let px = 0; px < w; px++) {
        const dx = px - cx;
        const dy = py - cy;
        const dist = Math.hypot(dx, dy);
        if (dist <= radius) {
          const sat = dist / radius;
          const deg = ((Math.atan2(dy, dx) * 180) / Math.PI + 360) % 360;
          // Restrained low-luminance darkroom palette so it never fatigues color judgment
          const [r, g, b] = hsvToRgb(deg, sat * 0.52, 0.24 + sat * 0.16);
          const idx = (py * w + px) * 4;
          const aa = dist > radius - 1.2 * dpr ? clamp((radius - dist) / (1.2 * dpr), 0, 1) : 1;
          img.data[idx] = r;
          img.data[idx + 1] = g;
          img.data[idx + 2] = b;
          img.data[idx + 3] = Math.round(aa * 255);
        }
      }
    }
    ctx.putImageData(img, 0, 0);

    const styles = getComputedStyle(document.documentElement);
    const borderCol = styles.getPropertyValue("--kr-border-default").trim() || "rgba(255,255,255,0.12)";
    const textMuted = styles.getPropertyValue("--kr-text-muted").trim() || "#6b6b6b";
    const accent = styles.getPropertyValue("--kr-accent").trim() || "#d99b43";
    const thumbCol = styles.getPropertyValue("--kr-text-primary").trim() || "#f2f2f2";

    // Subtle concentric optical rings & crosshair
    ctx.strokeStyle = borderCol;
    ctx.lineWidth = 1 * dpr;
    ctx.beginPath();
    ctx.arc(cx, cy, radius, 0, Math.PI * 2);
    ctx.stroke();

    ctx.beginPath();
    ctx.arc(cx, cy, radius * 0.5, 0, Math.PI * 2);
    ctx.stroke();

    ctx.strokeStyle = textMuted;
    ctx.globalAlpha = 0.35;
    ctx.beginPath();
    ctx.moveTo(cx - radius, cy);
    ctx.lineTo(cx + radius, cy);
    ctx.moveTo(cx, cy - radius);
    ctx.lineTo(cx, cy + radius);
    ctx.stroke();
    ctx.globalAlpha = 1;

    // Reticle position
    const rad = (props.wheel.hue * Math.PI) / 180;
    const rDist = (props.wheel.sat / 100) * radius;
    const rx = cx + Math.cos(rad) * rDist;
    const ry = cy + Math.sin(rad) * rDist;

    // Vector line from center
    if (props.wheel.sat > 0.5) {
      ctx.strokeStyle = accent;
      ctx.lineWidth = 1.2 * dpr;
      ctx.beginPath();
      ctx.moveTo(cx, cy);
      ctx.lineTo(rx, ry);
      ctx.stroke();
    }

    // Handle dot
    ctx.beginPath();
    ctx.arc(rx, ry, 5 * dpr, 0, Math.PI * 2);
    ctx.fillStyle = props.wheel.sat > 0.5 ? accent : thumbCol;
    ctx.fill();
    ctx.strokeStyle = styles.getPropertyValue("--kr-bg-stage").trim() || "#0d0d0d";
    ctx.lineWidth = 1.5 * dpr;
    ctx.stroke();
  };

  onMount(draw);
  createEffect(() => {
    void props.wheel.hue;
    void props.wheel.sat;
    void props.size;
    draw();
  });

  const applyPointer = (clientX: number, clientY: number, shiftKey: boolean, isDelta: boolean) => {
    const canvas = canvasRef;
    if (!canvas || props.disabled) return;
    const rect = canvas.getBoundingClientRect();
    const radius = Math.min(rect.width, rect.height) * 0.5 - 4;
    if (radius <= 0) return;

    if (shiftKey && isDelta) {
      const curRad = (props.wheel.hue * Math.PI) / 180;
      const curR = (props.wheel.sat / 100) * radius;
      const nx = Math.cos(curRad) * curR + (clientX - prevX) * 0.15;
      const ny = Math.sin(curRad) * curR + (clientY - prevY) * 0.15;
      const dist = Math.min(Math.hypot(nx, ny), radius);
      const deg = ((Math.atan2(ny, nx) * 180) / Math.PI + 360) % 360;
      props.onUpdate({
        ...props.wheel,
        hue: Math.round(deg),
        sat: Math.round((dist / radius) * 100),
      });
    } else {
      const dx = clientX - (rect.left + rect.width * 0.5);
      const dy = clientY - (rect.top + rect.height * 0.5);
      const dist = Math.min(Math.hypot(dx, dy), radius);
      const deg = ((Math.atan2(dy, dx) * 180) / Math.PI + 360) % 360;
      props.onUpdate({
        ...props.wheel,
        hue: Math.round(deg),
        sat: Math.round((dist / radius) * 100),
      });
    }
    prevX = clientX;
    prevY = clientY;
  };

  return (
    <div class="kr-wheel-box">
      <canvas
        ref={canvasRef}
        class="kr-wheel-canvas"
        style={{ width: `${props.size}px`, height: `${props.size}px` }}
        role="slider"
        tabindex={props.disabled ? -1 : 0}
        aria-label={`${props.label}色轮，色相 ${Math.round(props.wheel.hue)} 度，饱和度 ${Math.round(props.wheel.sat)}%`}
        aria-valuenow={Math.round(props.wheel.sat)}
        aria-valuemin={0}
        aria-valuemax={100}
        onPointerDown={(e) => {
          if (props.disabled) return;
          dragging = true;
          prevX = e.clientX;
          prevY = e.clientY;
          e.currentTarget.setPointerCapture(e.pointerId);
          applyPointer(e.clientX, e.clientY, e.shiftKey, false);
        }}
        onPointerMove={(e) => {
          if (!dragging) return;
          applyPointer(e.clientX, e.clientY, e.shiftKey, true);
        }}
        onPointerUp={(e) => {
          if (!dragging) return;
          dragging = false;
          e.currentTarget.releasePointerCapture(e.pointerId);
          props.onCommit?.();
        }}
        onDblClick={() => {
          if (props.disabled) return;
          props.onUpdate({ ...props.wheel, hue: 0, sat: 0 });
          props.onCommit?.();
        }}
      />
      <div class="kr-wheel-meta">
        <span>{props.label}</span>
        <span class="kr-num">
          {Math.round(props.wheel.hue)}° · {Math.round(props.wheel.sat)}%
        </span>
      </div>
    </div>
  );
}

export function ColorWheel(props: ColorWheelProps) {
  const [tab, setTab] = createSignal<WheelTab>("midtones");

  const tabs: { key: WheelTab; label: string }[] = [
    { key: "shadows", label: "阴影" },
    { key: "midtones", label: "中间调" },
    { key: "highlights", label: "高光" },
    { key: "overview", label: "总览" },
  ];

  const zoneLabels: Record<WheelZone, string> = {
    shadows: "阴影",
    midtones: "中间调",
    highlights: "高光",
  };

  const updateZone = (zone: WheelZone, w: ColorWheelValue) => {
    props.onChange({
      ...props.value,
      [zone]: w,
    });
  };

  const activeZone = (): WheelZone => (tab() === "overview" ? "midtones" : (tab() as WheelZone));

  return (
    <div class="kr-cg-panel">
      <div class="kr-segmented kr-segmented-sm" role="tablist" aria-label="三向色轮分区">
        {tabs.map((t) => (
          <button
            type="button"
            role="tab"
            class="kr-seg-btn"
            classList={{ "is-active": tab() === t.key }}
            aria-selected={tab() === t.key}
            onClick={() => setTab(t.key)}
          >
            {t.label}
          </button>
        ))}
      </div>

      <Show
        when={tab() === "overview"}
        fallback={
          <div id={`ctrl-cg-${activeZone()}`} class="kr-cg-single">
            <SingleWheelCanvas
              size={168}
              label={zoneLabels[activeZone()]}
              wheel={props.value[activeZone()]}
              disabled={props.disabled}
              onUpdate={(w) => updateZone(activeZone(), w)}
              onCommit={props.onCommit}
            />
            <GradingSlider
              label={`${zoneLabels[activeZone()]}明度`}
              value={props.value[activeZone()].luma}
              defaultValue={0}
              min={-100}
              max={100}
              step={1}
              disabled={props.disabled}
              highlighted={props.highlightControlId === `ctrl-cg-${activeZone()}`}
              onChange={(luma) => updateZone(activeZone(), { ...props.value[activeZone()], luma })}
              onCommit={props.onCommit}
            />
          </div>
        }
      >
        <div class="kr-cg-overview-grid">
          {(["shadows", "midtones", "highlights"] as const).map((z) => (
            <SingleWheelCanvas
              size={76}
              label={zoneLabels[z]}
              wheel={props.value[z]}
              disabled={props.disabled}
              onUpdate={(w) => updateZone(z, w)}
              onCommit={props.onCommit}
            />
          ))}
        </div>
      </Show>

      <div class="kr-cg-global-sliders">
        <GradingSlider
          label="平衡"
          value={props.value.balance}
          defaultValue={0}
          min={-100}
          max={100}
          step={1}
          disabled={props.disabled}
          onChange={(balance) => props.onChange({ ...props.value, balance })}
          onCommit={props.onCommit}
        />
        <GradingSlider
          label="混合"
          value={props.value.blending}
          defaultValue={50}
          min={0}
          max={100}
          step={1}
          disabled={props.disabled}
          onChange={(blending) => props.onChange({ ...props.value, blending })}
          onCommit={props.onCommit}
        />
      </div>
    </div>
  );
}
