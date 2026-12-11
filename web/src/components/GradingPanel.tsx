/**
 * Right Grading Inspector Panel (`DESIGN.md` Sections 3 & 4 · R2 Hardened)
 * - Disables all grading controls cleanly when no photo is loaded or Agent is running
 * - Splits `grain` (胶片颗粒) into its own independent accordion with Lock, Modified dot & Reset
 * - Canonical `local_ops:<id>` per-layer lock keys + full local target/adjust controls
 * - Custom Look deletion button + Diff Chip cross-panel auto-switching (Wheel / HSL / LocalOp)
 * - Honest Dual-State Critic Badge (reflects active Variant Critic during preview; neutral on manual edit)
 */
import { createEffect, createSignal, For, onMount, Show } from "solid-js";
import type { CriticReport } from "../api/client";
import {
  createDefaultLocalAdjust,
  createDefaultRecipe,
  HSL_BANDS,
  isSectionModified,
  REGION_LABELS,
  type EditRecipe,
  type GradingSectionId,
  type HslBandKey,
  type LocalOp,
  type LookCatalogItem,
  type RegionKind,
} from "../engine/recipe";
import type { RegionMeta } from "../engine/samples";
import type { HistogramTelemetry } from "../engine/webgl";
import { ColorWheel, type WheelZone } from "./ColorWheel";
import { GradingSlider } from "./GradingSlider";
import {
  AlertHexIcon,
  CheckCircleIcon,
  ChevronDownIcon,
  CloseIcon,
  EyeIcon,
  LockIcon,
  PlusIcon,
  ResetIcon,
  TrashIcon,
  UnlockIcon,
  UploadIcon,
} from "./Icons";
import { ToneCurve } from "./ToneCurve";

export interface GradingPanelProps {
  hasAsset: boolean;
  recipe: EditRecipe;
  looks: readonly LookCatalogItem[];
  regions: readonly RegionMeta[];
  telemetry: HistogramTelemetry | null;
  critic: CriticReport | null;
  previewingVariantLabel: string | null;
  isLocallyModified: boolean;
  lockedFields: readonly string[];
  agentRunning: boolean;
  openSections: ReadonlySet<GradingSectionId>;
  highlightControlId: string | null;
  focusWheelZone: WheelZone | null;
  focusHslBand: HslBandKey | null;
  focusLocalOpId: string | null;
  degradedWebGL: boolean;
  onToggleSection: (section: GradingSectionId) => void;
  onChangeRecipe: (next: EditRecipe, coalesceKey?: string) => void;
  onCommitManualEdit: () => void;
  onSaveLocalRevision: () => void;
  onToggleLock: (lockKey: string) => void;
  onResetSection: (section: GradingSectionId) => void;
  onHoverRegionMask: (region: RegionKind | null) => void;
  onImportCustomCube: (file: File) => void;
  onDeleteCustomLook: (lookId: string) => void;
}

function LiveHistogramCanvas(props: { telemetry: HistogramTelemetry | null }) {
  let canvasRef: HTMLCanvasElement | undefined;

  const draw = () => {
    const canvas = canvasRef;
    if (!canvas) return;
    const dpr = Math.min(window.devicePixelRatio || 1, 2);
    const w = Math.round(256 * dpr);
    const h = Math.round(68 * dpr);
    if (canvas.width !== w || canvas.height !== h) {
      canvas.width = w;
      canvas.height = h;
    }
    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    const styles = getComputedStyle(document.documentElement);
    const bg = styles.getPropertyValue("--kr-bg-inset").trim() || "#101010";
    const grid =
      styles.getPropertyValue("--kr-border-subtle").trim() || "rgba(255,255,255,0.07)";
    const cR = styles.getPropertyValue("--kr-hist-r").trim() || "rgba(214,92,92,0.5)";
    const cG = styles.getPropertyValue("--kr-hist-g").trim() || "rgba(98,188,124,0.5)";
    const cB = styles.getPropertyValue("--kr-hist-b").trim() || "rgba(94,146,218,0.5)";
    const cL = styles.getPropertyValue("--kr-hist-luma").trim() || "rgba(235,235,235,0.28)";

    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, w, h);

    ctx.strokeStyle = grid;
    ctx.lineWidth = 1 * dpr;
    for (let i = 1; i < 4; i++) {
      const x = (w * i) / 4;
      ctx.beginPath();
      ctx.moveTo(x, 0);
      ctx.lineTo(x, h);
      ctx.stroke();
    }

    const tel = props.telemetry;
    if (!tel || tel.maxBin <= 0) return;

    const drawChannel = (bins: Uint32Array, fill: string) => {
      ctx.fillStyle = fill;
      ctx.beginPath();
      ctx.moveTo(0, h);
      for (let i = 0; i < 256; i++) {
        const x = (i / 255) * w;
        const norm = Math.min(1, bins[i] / tel.maxBin);
        ctx.lineTo(x, h - norm * (h - 4 * dpr));
      }
      ctx.lineTo(w, h);
      ctx.closePath();
      ctx.fill();
    };

    ctx.globalCompositeOperation = "lighter";
    drawChannel(tel.r, cR);
    drawChannel(tel.g, cG);
    drawChannel(tel.b, cB);
    ctx.globalCompositeOperation = "source-over";
    drawChannel(tel.luma, cL);
  };

  onMount(draw);
  createEffect(() => {
    void props.telemetry;
    draw();
  });

  return <canvas ref={canvasRef} class="kr-hist-canvas" aria-label="实时 RGB 直方图" />;
}

export function GradingPanel(props: GradingPanelProps) {
  const [selectedHslBand, setSelectedHslBand] = createSignal<HslBandKey>("orange");
  const [criticExpanded, setCriticExpanded] = createSignal(false);
  const [addLocalMenuOpen, setAddLocalMenuOpen] = createSignal(false);
  const [expandedLocalId, setExpandedLocalId] = createSignal<string | null>(null);
  let cubeInputRef: HTMLInputElement | undefined;

  // Cross-panel Diff Chip focus synchronization
  createEffect(() => {
    if (props.focusHslBand) setSelectedHslBand(props.focusHslBand);
  });
  createEffect(() => {
    if (props.focusLocalOpId) setExpandedLocalId(props.focusLocalOpId);
  });

  const isLocked = (key: string) =>
    props.lockedFields.includes(key) ||
    (key.startsWith("local_ops:") &&
      props.lockedFields.includes(`local:${key.slice("local_ops:".length)}`));

  const disabled = () => !props.hasAsset || props.agentRunning;

  const patchRecipe = (mutator: (draft: EditRecipe) => void, coalesceKey?: string) => {
    if (disabled()) return;
    const next = structuredClone(props.recipe);
    mutator(next);
    props.onChangeRecipe(next, coalesceKey);
  };

  const addLocalLayer = (
    kind: "region" | "radial" | "linear" | "luma_range" | "color_range",
    region?: RegionKind,
    subtract?: RegionKind,
  ) => {
    if (disabled() || props.recipe.local_ops.length >= 8) return;
    const id = `loc_${Date.now().toString(36)}`;
    let op: LocalOp;
    if (kind === "region" && region) {
      op = {
        id,
        name: subtract
          ? `${REGION_LABELS[region]}去${REGION_LABELS[subtract]}`
          : `${REGION_LABELS[region]}蒙版`,
        enabled: true,
        opacity: 100,
        invert: false,
        target: { kind: "region", region, subtract_region: subtract ?? null, feather: 0.2 },
        adjust: createDefaultLocalAdjust(),
      };
    } else if (kind === "radial") {
      op = {
        id,
        name: "径向光效",
        enabled: true,
        opacity: 100,
        invert: false,
        target: { kind: "radial", cx: 0.5, cy: 0.45, rx: 0.35, ry: 0.35, rotation: 0, feather: 55 },
        adjust: createDefaultLocalAdjust(),
      };
    } else if (kind === "linear") {
      op = {
        id,
        name: "线性渐变",
        enabled: true,
        opacity: 100,
        invert: false,
        target: { kind: "linear", x0: 0.5, y0: 0.0, x1: 0.5, y1: 0.55 },
        adjust: createDefaultLocalAdjust(),
      };
    } else if (kind === "luma_range") {
      op = {
        id,
        name: "亮度范围",
        enabled: true,
        opacity: 100,
        invert: false,
        target: { kind: "luma_range", min: 0.55, max: 1.0, feather: 0.15 },
        adjust: createDefaultLocalAdjust(),
      };
    } else {
      op = {
        id,
        name: "色彩范围",
        enabled: true,
        opacity: 100,
        invert: false,
        target: { kind: "color_range", hue: 215, hue_width: 45, min_sat: 0.04, feather: 0.25 },
        adjust: createDefaultLocalAdjust(),
      };
    }

    patchRecipe((d) => {
      d.local_ops.push(op);
    });
    setExpandedLocalId(id);
    setAddLocalMenuOpen(false);
    props.onCommitManualEdit();
  };

  const SectionHeader = (p: {
    id: GradingSectionId;
    title: string;
    lockKey?: string;
    badge?: string;
  }) => {
    const open = () => props.openSections.has(p.id);
    const modified = () => isSectionModified(props.recipe, p.id);
    const lockK = () => p.lockKey ?? p.id;
    const locked = () => isLocked(lockK());

    return (
      <div class="kr-acc-header" classList={{ "is-open": open() }}>
        <button
          type="button"
          class="kr-acc-toggle"
          aria-expanded={open()}
          onClick={() => props.onToggleSection(p.id)}
        >
          <span class="kr-acc-chevron" classList={{ "is-open": open() }}>
            <ChevronDownIcon size={13} />
          </span>
          <span class="kr-acc-title">{p.title}</span>
          <Show when={modified()}>
            <span class="kr-mod-dot" title="已修改" />
          </Show>
          <Show when={p.badge}>
            <span class="kr-acc-badge kr-num">{p.badge}</span>
          </Show>
        </button>

        <div class="kr-acc-actions">
          <button
            type="button"
            class="kr-icon-btn kr-icon-btn-xs"
            classList={{ "is-locked": locked() }}
            disabled={!props.hasAsset || props.agentRunning}
            title={locked() ? "已开启防 AI 覆写锁（手调不受限）" : "锁定此模块防 AI 覆写"}
            aria-label={locked() ? `解除${p.title}防 AI 覆写锁` : `锁定${p.title}防 AI 覆写`}
            aria-pressed={locked()}
            onClick={() => props.onToggleLock(lockK())}
          >
            <Show when={locked()} fallback={<UnlockIcon size={13} />}>
              <LockIcon size={13} />
            </Show>
          </button>
          <button
            type="button"
            class="kr-icon-btn kr-icon-btn-xs"
            disabled={disabled() || !modified()}
            title={`复位${p.title}`}
            aria-label={`复位${p.title}`}
            onClick={() => props.onResetSection(p.id)}
          >
            <ResetIcon size={12} />
          </button>
        </div>
      </div>
    );
  };

  const regionConfidence = (region: RegionKind): number | null => {
    const found = props.regions.find((r) => r.id === region);
    return found ? found.confidence : null;
  };

  const validCritic = () => {
    const c = props.critic;
    if (!c || !Number.isFinite(c.score)) return null;
    return c;
  };

  return (
    <aside class="kr-panel kr-panel-right" aria-label="专业暗房调色参数">
      {/* Live Histogram & Honest Dual-State Critic Telemetry */}
      <div class="kr-telemetry-box">
        <LiveHistogramCanvas telemetry={props.telemetry} />

        <div class="kr-clip-row">
          <span class="kr-clip-stat">
            <span class="kr-clip-dot is-low" />
            <span>暗部溢出</span>
            <span class="kr-num">
              {props.telemetry ? `${props.telemetry.shadowCrushPct.toFixed(1)}%` : "—"}
            </span>
          </span>
          <span class="kr-clip-stat">
            <span class="kr-clip-dot is-high" />
            <span>高光溢出</span>
            <span class="kr-num">
              {props.telemetry ? `${props.telemetry.highlightClipPct.toFixed(1)}%` : "—"}
            </span>
          </span>
        </div>

        {/* Honest Dual-State Critic Badge */}
        <Show
          when={(props.previewingVariantLabel !== null || !props.isLocallyModified) && validCritic()}
          fallback={
            <div class="kr-critic-bar is-local">
              <div class="kr-critic-main">
                <span class="kr-critic-dot is-neutral" />
                <span class="kr-critic-text">
                  {props.isLocallyModified
                    ? "本地微调中"
                    : props.hasAsset
                      ? "未校验"
                      : "未加载照片"}
                </span>
              </div>
              <Show when={props.isLocallyModified}>
                <button
                  type="button"
                  class="kr-mini-btn"
                  disabled={disabled()}
                  onClick={props.onSaveLocalRevision}
                  title="将当前手调参数保存为新的版本节点"
                >
                  保存版本
                </button>
              </Show>
            </div>
          }
        >
          {(critic) => (
            <div
              class="kr-critic-bar"
              classList={{
                "is-pass": critic().verdict === "PASS",
                "is-warn": critic().verdict === "WARN",
                "is-fail": critic().verdict === "FAIL",
              }}
            >
              <button
                type="button"
                class="kr-critic-toggle"
                aria-expanded={criticExpanded()}
                onClick={() => setCriticExpanded((v) => !v)}
              >
                <span class="kr-critic-main">
                  <Show
                    when={critic().verdict === "PASS"}
                    fallback={<AlertHexIcon size={14} />}
                  >
                    <CheckCircleIcon size={14} />
                  </Show>
                  <span class="kr-num">
                    {props.previewingVariantLabel ? `${props.previewingVariantLabel} · ` : ""}
                    Critic {Math.round(critic().score)} · {critic().verdict}
                  </span>
                </span>
                <ChevronDownIcon size={13} />
              </button>

              <Show when={criticExpanded()}>
                <div class="kr-critic-checks">
                  <For each={critic().checks}>
                    {(chk) => (
                      <div class="kr-critic-check-row">
                        <span
                          class="kr-check-tag"
                          classList={{
                            "is-pass": chk.status === "PASS",
                            "is-warn": chk.status === "WARN",
                            "is-fail": chk.status === "FAIL",
                            "is-unknown": chk.status === "UNKNOWN",
                          }}
                        >
                          {chk.status}
                        </span>
                        <span class="kr-check-msg">{chk.message || chk.name}</span>
                        <span class="kr-num kr-muted">{chk.value.toFixed(1)}</span>
                      </div>
                    )}
                  </For>
                </div>
              </Show>
            </div>
          )}
        </Show>

        <Show when={props.degradedWebGL}>
          <div class="kr-degraded-note">
            当前 GPU 缺少 EXT_color_buffer_float，已降级至 8-bit 预览（服务端导出仍为全精度线性光）
          </div>
        </Show>
      </div>

      {/* Scrollable Progressive-Disclosure Grading Accordions */}
      <div class="kr-panel-scroll" classList={{ "is-soft-disabled": disabled() }}>
        {/* 1. Creative Look 3D LUT */}
        <section class="kr-acc-section">
          <SectionHeader
            id="look"
            title="风格 Look"
            badge={props.recipe.look.look_id ? `${Math.round(props.recipe.look.strength)}%` : undefined}
          />
          <Show when={props.openSections.has("look")}>
            <div class="kr-acc-body">
              <div class="kr-look-grid">
                <button
                  type="button"
                  class="kr-look-card"
                  classList={{ "is-active": props.recipe.look.look_id === null }}
                  disabled={disabled()}
                  onClick={() => {
                    patchRecipe((d) => {
                      d.look.look_id = null;
                    });
                    props.onCommitManualEdit();
                  }}
                >
                  <span class="kr-look-name">原片中性</span>
                  <span class="kr-look-cat">无 LUT</span>
                </button>
                <For each={props.looks}>
                  {(item) => (
                    <div
                      class="kr-look-card-wrap"
                      classList={{ "is-active": props.recipe.look.look_id === item.id }}
                    >
                      <button
                        type="button"
                        class="kr-look-card"
                        classList={{ "is-active": props.recipe.look.look_id === item.id }}
                        disabled={disabled()}
                        title={item.description}
                        onClick={() => {
                          patchRecipe((d) => {
                            d.look.look_id = item.id;
                            if (d.look.strength === 0) d.look.strength = 85;
                          });
                          props.onCommitManualEdit();
                        }}
                      >
                        <span class="kr-look-name kr-truncate">{item.name}</span>
                        <span class="kr-look-cat">
                          {item.is_monochrome ? "黑白" : item.category}
                        </span>
                      </button>
                      <Show when={item.is_custom}>
                        <button
                          type="button"
                          class="kr-look-del-btn"
                          disabled={disabled()}
                          title={`删除自定义 Look：${item.name}`}
                          aria-label={`删除自定义 Look ${item.name}`}
                          onClick={() => props.onDeleteCustomLook(item.id)}
                        >
                          <CloseIcon size={11} />
                        </button>
                      </Show>
                    </div>
                  )}
                </For>
              </div>

              <div class="kr-look-footer">
                <GradingSlider
                  id="ctrl-look-strength"
                  label="风格强度"
                  value={props.recipe.look.strength}
                  defaultValue={100}
                  min={0}
                  max={100}
                  step={1}
                  unit="%"
                  disabled={disabled() || !props.recipe.look.look_id}
                  highlighted={props.highlightControlId === "ctrl-look-strength"}
                  onChange={(v) =>
                    patchRecipe((d) => {
                      d.look.strength = v;
                    }, "look.strength")
                  }
                  onCommit={props.onCommitManualEdit}
                />
                <input
                  ref={cubeInputRef}
                  type="file"
                  accept=".cube"
                  class="kr-sr-only"
                  onChange={(e) => {
                    const f = e.currentTarget.files?.[0];
                    if (f) {
                      props.onImportCustomCube(f);
                      e.currentTarget.value = "";
                    }
                  }}
                />
                <button
                  type="button"
                  class="kr-control-btn kr-btn-full"
                  disabled={disabled()}
                  onClick={() => cubeInputRef?.click()}
                >
                  <UploadIcon size={13} />
                  <span>导入自定义 .cube 3D LUT</span>
                </button>
              </div>
            </div>
          </Show>
        </section>

        {/* 2. Basic Tone */}
        <section class="kr-acc-section">
          <SectionHeader id="tone" title="基础光影" />
          <Show when={props.openSections.has("tone")}>
            <div class="kr-acc-body kr-slider-stack">
              <GradingSlider
                id="ctrl-tone-exposure"
                label="曝光"
                value={props.recipe.tone.exposure}
                defaultValue={0}
                min={-5}
                max={5}
                step={0.05}
                precision={2}
                unit=" EV"
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-tone-exposure"}
                onChange={(v) => patchRecipe((d) => { d.tone.exposure = v; }, "tone.exposure")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-tone-contrast"
                label="对比度"
                value={props.recipe.tone.contrast}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-tone-contrast"}
                onChange={(v) => patchRecipe((d) => { d.tone.contrast = v; }, "tone.contrast")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-tone-highlights"
                label="高光"
                value={props.recipe.tone.highlights}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-tone-highlights"}
                onChange={(v) => patchRecipe((d) => { d.tone.highlights = v; }, "tone.highlights")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-tone-shadows"
                label="阴影"
                value={props.recipe.tone.shadows}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-tone-shadows"}
                onChange={(v) => patchRecipe((d) => { d.tone.shadows = v; }, "tone.shadows")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-tone-whites"
                label="白色色阶"
                value={props.recipe.tone.whites}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-tone-whites"}
                onChange={(v) => patchRecipe((d) => { d.tone.whites = v; }, "tone.whites")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-tone-blacks"
                label="黑色色阶"
                value={props.recipe.tone.blacks}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-tone-blacks"}
                onChange={(v) => patchRecipe((d) => { d.tone.blacks = v; }, "tone.blacks")}
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* 3. White Balance */}
        <section class="kr-acc-section">
          <SectionHeader id="wb" title="白平衡" />
          <Show when={props.openSections.has("wb")}>
            <div class="kr-acc-body kr-slider-stack">
              <div class="kr-segmented kr-segmented-sm" role="group" aria-label="白平衡模式">
                {(
                  [
                    ["as_shot", "原片"],
                    ["auto", "自动"],
                    ["custom", "自定"],
                  ] as const
                ).map(([mode, label]) => (
                  <button
                    type="button"
                    class="kr-seg-btn"
                    classList={{ "is-active": props.recipe.wb.mode === mode }}
                    disabled={disabled()}
                    onClick={() => {
                      patchRecipe((d) => {
                        d.wb.mode = mode;
                        if (mode === "as_shot") {
                          d.wb.temp = 5500;
                          d.wb.tint = 0;
                        }
                      });
                      props.onCommitManualEdit();
                    }}
                  >
                    {label}
                  </button>
                ))}
              </div>
              <GradingSlider
                id="ctrl-wb-temp"
                label="色温"
                value={props.recipe.wb.temp}
                defaultValue={5500}
                min={2000}
                max={12000}
                step={25}
                unit="K"
                variant="temp"
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-wb-temp"}
                onChange={(v) =>
                  patchRecipe((d) => {
                    d.wb.mode = "custom";
                    d.wb.temp = v;
                  }, "wb.temp")
                }
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-wb-tint"
                label="色调"
                value={props.recipe.wb.tint}
                defaultValue={0}
                min={-150}
                max={150}
                step={1}
                variant="tint"
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-wb-tint"}
                onChange={(v) =>
                  patchRecipe((d) => {
                    d.wb.mode = "custom";
                    d.wb.tint = v;
                  }, "wb.tint")
                }
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* 4. Presence */}
        <section class="kr-acc-section">
          <SectionHeader id="presence" title="质感层次" />
          <Show when={props.openSections.has("presence")}>
            <div class="kr-acc-body kr-slider-stack">
              <GradingSlider
                id="ctrl-presence-clarity"
                label="清晰度"
                value={props.recipe.presence.clarity}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-presence-clarity"}
                onChange={(v) => patchRecipe((d) => { d.presence.clarity = v; }, "presence.clarity")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-presence-dehaze"
                label="去雾"
                value={props.recipe.presence.dehaze}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-presence-dehaze"}
                onChange={(v) => patchRecipe((d) => { d.presence.dehaze = v; }, "presence.dehaze")}
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* 5. Semantic & Parametric Local Adjustments (Before 3D LUT) */}
        <section class="kr-acc-section">
          <SectionHeader
            id="local_ops"
            title="语义局部蒙版"
            badge={props.recipe.local_ops.length > 0 ? `${props.recipe.local_ops.length}/8` : undefined}
          />
          <Show when={props.openSections.has("local_ops")}>
            <div class="kr-acc-body">
              <div class="kr-local-toolbar">
                <button
                  type="button"
                  class="kr-control-btn kr-btn-full"
                  disabled={disabled() || props.recipe.local_ops.length >= 8}
                  aria-expanded={addLocalMenuOpen()}
                  onClick={() => setAddLocalMenuOpen((v) => !v)}
                >
                  <PlusIcon size={13} />
                  <span>添加语义 / 光效局部层</span>
                </button>
              </div>

              <Show when={addLocalMenuOpen() && !disabled()}>
                <div class="kr-local-picker">
                  <div class="kr-local-picker-group">语义区域（Guided Filter）</div>
                  <div class="kr-pill-wrap">
                    {(
                      ["sky", "skin", "subject", "foliage", "background", "highlights_zone", "shadows_zone"] as const
                    ).map((reg) => (
                      <button
                        type="button"
                        class="kr-chip-btn"
                        disabled={disabled()}
                        onMouseEnter={() => props.onHoverRegionMask(reg)}
                        onMouseLeave={() => props.onHoverRegionMask(null)}
                        onClick={() => addLocalLayer("region", reg)}
                      >
                        {REGION_LABELS[reg]}
                      </button>
                    ))}
                    <button
                      type="button"
                      class="kr-chip-btn"
                      disabled={disabled()}
                      onClick={() => addLocalLayer("region", "subject", "skin")}
                    >
                      主体去肤
                    </button>
                  </div>
                  <div class="kr-local-picker-group">参数光效与范围</div>
                  <div class="kr-pill-wrap">
                    <button
                      type="button"
                      class="kr-chip-btn"
                      disabled={disabled()}
                      onClick={() => addLocalLayer("radial")}
                    >
                      径向光
                    </button>
                    <button
                      type="button"
                      class="kr-chip-btn"
                      disabled={disabled()}
                      onClick={() => addLocalLayer("linear")}
                    >
                      线性渐变
                    </button>
                    <button
                      type="button"
                      class="kr-chip-btn"
                      disabled={disabled()}
                      onClick={() => addLocalLayer("luma_range")}
                    >
                      亮度范围
                    </button>
                    <button
                      type="button"
                      class="kr-chip-btn"
                      disabled={disabled()}
                      onClick={() => addLocalLayer("color_range")}
                    >
                      色彩范围
                    </button>
                  </div>
                </div>
              </Show>

              <Show
                when={props.recipe.local_ops.length > 0}
                fallback={
                  <div class="kr-empty-hint">
                    暂无局部调整层（运行于 3D LUT 之前，保护线性高光）
                  </div>
                }
              >
                <div class="kr-local-list">
                  <For each={props.recipe.local_ops}>
                    {(op, idx) => {
                      const reg = () => (op.target.kind === "region" ? op.target.region : null);
                      const conf = () => (reg() ? regionConfidence(reg()!) : null);
                      const lockK = () => `local_ops:${op.id}`;
                      const isOpen = () => expandedLocalId() === op.id;

                      return (
                        <div
                          id={`ctrl-local-${op.id}`}
                          class="kr-local-card"
                          classList={{
                            "is-disabled-layer": !op.enabled,
                            "is-highlighted": props.highlightControlId === `ctrl-local-${op.id}`,
                          }}
                          onMouseEnter={() => {
                            if (reg()) props.onHoverRegionMask(reg());
                          }}
                          onMouseLeave={() => props.onHoverRegionMask(null)}
                        >
                          <div class="kr-local-card-head">
                            <button
                              type="button"
                              class="kr-local-expand"
                              aria-expanded={isOpen()}
                              onClick={() => setExpandedLocalId(isOpen() ? null : op.id)}
                            >
                              <span class="kr-truncate">{op.name}</span>
                              <Show when={conf() !== null}>
                                <span
                                  class="kr-conf-pill kr-num"
                                  classList={{ "is-low": (conf() ?? 1) < 0.65 }}
                                  title="语义分割置信度"
                                >
                                  {Math.round((conf() ?? 0) * 100)}%
                                </span>
                              </Show>
                            </button>

                            <div class="kr-local-card-acts">
                              <button
                                type="button"
                                class="kr-icon-btn kr-icon-btn-xs"
                                classList={{ "is-active": op.enabled }}
                                disabled={disabled()}
                                title={op.enabled ? "禁用此层" : "启用此层"}
                                aria-label={op.enabled ? `禁用${op.name}` : `启用${op.name}`}
                                onClick={() => {
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].enabled = !d.local_ops[idx()].enabled;
                                  });
                                  props.onCommitManualEdit();
                                }}
                              >
                                <EyeIcon size={12} />
                              </button>
                              <button
                                type="button"
                                class="kr-icon-btn kr-icon-btn-xs"
                                classList={{ "is-locked": isLocked(lockK()) }}
                                disabled={disabled()}
                                title="防 AI 覆写锁"
                                aria-label={`锁定${op.name}防 AI 覆写`}
                                onClick={() => props.onToggleLock(lockK())}
                              >
                                <Show when={isLocked(lockK())} fallback={<UnlockIcon size={12} />}>
                                  <LockIcon size={12} />
                                </Show>
                              </button>
                              <button
                                type="button"
                                class="kr-icon-btn kr-icon-btn-xs"
                                disabled={disabled()}
                                title="删除此局部层"
                                aria-label={`删除${op.name}`}
                                onClick={() => {
                                  patchRecipe((d) => {
                                    d.local_ops.splice(idx(), 1);
                                  });
                                  props.onCommitManualEdit();
                                }}
                              >
                                <TrashIcon size={12} />
                              </button>
                            </div>
                          </div>

                          <Show when={isOpen()}>
                            <div class="kr-local-card-body kr-slider-stack">
                              <div class="kr-local-flags">
                                <button
                                  type="button"
                                  class="kr-chip-btn"
                                  classList={{ "is-active": op.invert }}
                                  disabled={disabled()}
                                  onClick={() => {
                                    patchRecipe((d) => {
                                      d.local_ops[idx()].invert = !d.local_ops[idx()].invert;
                                    });
                                    props.onCommitManualEdit();
                                  }}
                                >
                                  反选蒙版
                                </button>
                                <span class="kr-muted">
                                  {op.target.kind === "region"
                                    ? `区域：${REGION_LABELS[op.target.region]}`
                                    : op.target.kind === "radial"
                                      ? "径向光效"
                                      : op.target.kind === "linear"
                                        ? "线性渐变"
                                        : op.target.kind === "luma_range"
                                          ? "亮度范围"
                                          : "色彩范围"}
                                </span>
                              </div>

                              {/* Target Geometry / Feather Controls */}
                              <Show when={op.target.kind === "region"}>
                                <GradingSlider
                                  label="边缘羽化"
                                  value={op.target.kind === "region" ? op.target.feather * 100 : 20}
                                  defaultValue={20}
                                  min={0}
                                  max={100}
                                  step={1}
                                  unit="%"
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "region") t.feather = v / 100;
                                    }, `local.${op.id}.feather`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                              </Show>

                              <Show when={op.target.kind === "radial"}>
                                <GradingSlider
                                  label="中心 X"
                                  value={op.target.kind === "radial" ? op.target.cx : 0.5}
                                  defaultValue={0.5}
                                  min={0}
                                  max={1}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "radial") t.cx = v;
                                    }, `local.${op.id}.cx`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="中心 Y"
                                  value={op.target.kind === "radial" ? op.target.cy : 0.45}
                                  defaultValue={0.45}
                                  min={0}
                                  max={1}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "radial") t.cy = v;
                                    }, `local.${op.id}.cy`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="水平半径"
                                  value={op.target.kind === "radial" ? op.target.rx : 0.35}
                                  defaultValue={0.35}
                                  min={0.05}
                                  max={1.2}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "radial") t.rx = v;
                                    }, `local.${op.id}.rx`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="垂直半径"
                                  value={op.target.kind === "radial" ? op.target.ry : 0.35}
                                  defaultValue={0.35}
                                  min={0.05}
                                  max={1.2}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "radial") t.ry = v;
                                    }, `local.${op.id}.ry`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="径向羽化"
                                  value={op.target.kind === "radial" ? op.target.feather : 55}
                                  defaultValue={55}
                                  min={0}
                                  max={100}
                                  step={1}
                                  unit="%"
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "radial") t.feather = v;
                                    }, `local.${op.id}.rfeather`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                              </Show>

                              <Show when={op.target.kind === "linear"}>
                                <GradingSlider
                                  label="起点位置"
                                  value={op.target.kind === "linear" ? op.target.y0 : 0}
                                  defaultValue={0}
                                  min={0}
                                  max={1}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "linear") t.y0 = v;
                                    }, `local.${op.id}.y0`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="衰减终点"
                                  value={op.target.kind === "linear" ? op.target.y1 : 0.55}
                                  defaultValue={0.55}
                                  min={0}
                                  max={1}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "linear") t.y1 = v;
                                    }, `local.${op.id}.y1`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                              </Show>

                              <Show when={op.target.kind === "luma_range"}>
                                <GradingSlider
                                  label="亮度下限"
                                  value={op.target.kind === "luma_range" ? op.target.min : 0.55}
                                  defaultValue={0.55}
                                  min={0}
                                  max={1}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "luma_range") t.min = Math.min(v, t.max);
                                    }, `local.${op.id}.lmin`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="亮度上限"
                                  value={op.target.kind === "luma_range" ? op.target.max : 1.0}
                                  defaultValue={1.0}
                                  min={0}
                                  max={1}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "luma_range") t.max = Math.max(v, t.min);
                                    }, `local.${op.id}.lmax`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="过渡羽化"
                                  value={op.target.kind === "luma_range" ? op.target.feather : 0.15}
                                  defaultValue={0.15}
                                  min={0}
                                  max={0.5}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "luma_range") t.feather = v;
                                    }, `local.${op.id}.lf`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                              </Show>

                              <Show when={op.target.kind === "color_range"}>
                                <GradingSlider
                                  label="目标色相"
                                  value={op.target.kind === "color_range" ? op.target.hue : 215}
                                  defaultValue={215}
                                  min={0}
                                  max={359}
                                  step={1}
                                  unit="°"
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "color_range") t.hue = v;
                                    }, `local.${op.id}.chue`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="色相容差"
                                  value={op.target.kind === "color_range" ? op.target.hue_width : 45}
                                  defaultValue={45}
                                  min={5}
                                  max={180}
                                  step={1}
                                  unit="°"
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "color_range") t.hue_width = v;
                                    }, `local.${op.id}.cw`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                                <GradingSlider
                                  label="最低饱和"
                                  value={op.target.kind === "color_range" ? op.target.min_sat : 0.04}
                                  defaultValue={0.04}
                                  min={0}
                                  max={1}
                                  step={0.01}
                                  precision={2}
                                  disabled={disabled()}
                                  onChange={(v) =>
                                    patchRecipe((d) => {
                                      const t = d.local_ops[idx()].target;
                                      if (t.kind === "color_range") t.min_sat = v;
                                    }, `local.${op.id}.csat`)
                                  }
                                  onCommit={props.onCommitManualEdit}
                                />
                              </Show>

                              <div class="kr-sub-divider" />

                              <GradingSlider
                                label="不透明度"
                                value={op.opacity}
                                defaultValue={100}
                                min={0}
                                max={100}
                                step={1}
                                unit="%"
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].opacity = v;
                                  }, `local.${op.id}.opacity`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部曝光"
                                value={op.adjust.exposure}
                                defaultValue={0}
                                min={-4}
                                max={4}
                                step={0.05}
                                precision={2}
                                unit=" EV"
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.exposure = v;
                                  }, `local.${op.id}.exp`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部对比"
                                value={op.adjust.contrast}
                                defaultValue={0}
                                min={-100}
                                max={100}
                                step={1}
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.contrast = v;
                                  }, `local.${op.id}.con`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部高光"
                                value={op.adjust.highlights}
                                defaultValue={0}
                                min={-100}
                                max={100}
                                step={1}
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.highlights = v;
                                  }, `local.${op.id}.hl`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部阴影"
                                value={op.adjust.shadows}
                                defaultValue={0}
                                min={-100}
                                max={100}
                                step={1}
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.shadows = v;
                                  }, `local.${op.id}.sh`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部色温"
                                value={op.adjust.temp}
                                defaultValue={0}
                                min={-100}
                                max={100}
                                step={1}
                                variant="temp"
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.temp = v;
                                  }, `local.${op.id}.temp`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部色调"
                                value={op.adjust.tint}
                                defaultValue={0}
                                min={-100}
                                max={100}
                                step={1}
                                variant="tint"
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.tint = v;
                                  }, `local.${op.id}.tint`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部饱和"
                                value={op.adjust.saturation}
                                defaultValue={0}
                                min={-100}
                                max={100}
                                step={1}
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.saturation = v;
                                  }, `local.${op.id}.sat`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                              <GradingSlider
                                label="局部清晰"
                                value={op.adjust.clarity}
                                defaultValue={0}
                                min={-100}
                                max={100}
                                step={1}
                                disabled={disabled()}
                                onChange={(v) =>
                                  patchRecipe((d) => {
                                    d.local_ops[idx()].adjust.clarity = v;
                                  }, `local.${op.id}.clarity`)
                                }
                                onCommit={props.onCommitManualEdit}
                              />
                            </div>
                          </Show>
                        </div>
                      );
                    }}
                  </For>
                </div>
              </Show>
            </div>
          </Show>
        </section>

        {/* 6. 3-Way Color Grading Wheels */}
        <section class="kr-acc-section">
          <SectionHeader id="color_grading" title="三向色轮" />
          <Show when={props.openSections.has("color_grading")}>
            <div class="kr-acc-body">
              <ColorWheel
                value={props.recipe.color_grading}
                disabled={disabled()}
                highlightControlId={props.highlightControlId}
                focusZone={props.focusWheelZone}
                onChange={(cg) =>
                  patchRecipe((d) => {
                    d.color_grading = cg;
                  }, "color_grading")
                }
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* 7. Compact 8-Band OKLab HSL */}
        <section class="kr-acc-section">
          <SectionHeader id="hsl" title="分色 HSL" />
          <Show when={props.openSections.has("hsl")}>
            <div class="kr-acc-body">
              <div class="kr-hsl-dots" role="tablist" aria-label="8 通道分色">
                <For each={HSL_BANDS}>
                  {(band) => {
                    const vals = () => props.recipe.hsl[band.key];
                    const mod = () => vals().h !== 0 || vals().s !== 0 || vals().l !== 0;
                    return (
                      <button
                        type="button"
                        role="tab"
                        id={`ctrl-hsl-${band.key}`}
                        class="kr-hsl-dot-btn"
                        classList={{
                          "is-active": selectedHslBand() === band.key,
                          "is-modified": mod(),
                          "is-highlighted": props.highlightControlId === `ctrl-hsl-${band.key}`,
                        }}
                        aria-selected={selectedHslBand() === band.key}
                        aria-label={`${band.label}色通道`}
                        title={`${band.label}色`}
                        onClick={() => setSelectedHslBand(band.key)}
                      >
                        <span
                          class="kr-hsl-swatch"
                          style={{ background: `var(${band.tokenVar})` }}
                        />
                        <span class="kr-hsl-lbl">{band.label}</span>
                      </button>
                    );
                  }}
                </For>
              </div>
              <div class="kr-slider-stack">
                <GradingSlider
                  label="色相"
                  value={props.recipe.hsl[selectedHslBand()].h}
                  defaultValue={0}
                  min={-100}
                  max={100}
                  step={1}
                  disabled={disabled()}
                  onChange={(v) =>
                    patchRecipe((d) => {
                      d.hsl[selectedHslBand()].h = v;
                    }, `hsl.${selectedHslBand()}.h`)
                  }
                  onCommit={props.onCommitManualEdit}
                />
                <GradingSlider
                  label="饱和度"
                  value={props.recipe.hsl[selectedHslBand()].s}
                  defaultValue={0}
                  min={-100}
                  max={100}
                  step={1}
                  disabled={disabled()}
                  onChange={(v) =>
                    patchRecipe((d) => {
                      d.hsl[selectedHslBand()].s = v;
                    }, `hsl.${selectedHslBand()}.s`)
                  }
                  onCommit={props.onCommitManualEdit}
                />
                <GradingSlider
                  label="明度"
                  value={props.recipe.hsl[selectedHslBand()].l}
                  defaultValue={0}
                  min={-100}
                  max={100}
                  step={1}
                  disabled={disabled()}
                  onChange={(v) =>
                    patchRecipe((d) => {
                      d.hsl[selectedHslBand()].l = v;
                    }, `hsl.${selectedHslBand()}.l`)
                  }
                  onCommit={props.onCommitManualEdit}
                />
              </div>
            </div>
          </Show>
        </section>

        {/* 8. Tone Curve */}
        <section class="kr-acc-section">
          <SectionHeader id="curve" title="色调曲线" />
          <Show when={props.openSections.has("curve")}>
            <div class="kr-acc-body">
              <ToneCurve
                value={props.recipe.curve}
                telemetry={props.telemetry}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-curve-editor"}
                onChange={(curve) =>
                  patchRecipe((d) => {
                    d.curve = curve;
                  }, "curve")
                }
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* 9. Global Color */}
        <section class="kr-acc-section">
          <SectionHeader id="color" title="色彩微调" />
          <Show when={props.openSections.has("color")}>
            <div class="kr-acc-body kr-slider-stack">
              <GradingSlider
                id="ctrl-color-vibrance"
                label="自然饱和度"
                value={props.recipe.color.vibrance}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-color-vibrance"}
                onChange={(v) => patchRecipe((d) => { d.color.vibrance = v; }, "color.vibrance")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                id="ctrl-color-saturation"
                label="饱和度"
                value={props.recipe.color.saturation}
                defaultValue={0}
                min={-100}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-color-saturation"}
                onChange={(v) => patchRecipe((d) => { d.color.saturation = v; }, "color.saturation")}
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* 10. Detail (Sharpness & Denoise) */}
        <section class="kr-acc-section">
          <SectionHeader id="detail" title="细节与降噪" />
          <Show when={props.openSections.has("detail")}>
            <div class="kr-acc-body kr-slider-stack">
              <GradingSlider
                id="ctrl-detail-sharpness"
                label="锐化"
                value={props.recipe.detail.sharpness}
                defaultValue={0}
                min={0}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-detail-sharpness"}
                onChange={(v) => patchRecipe((d) => { d.detail.sharpness = v; }, "detail.sharpness")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                label="边缘蒙版"
                value={props.recipe.detail.sharpness_mask}
                defaultValue={0}
                min={0}
                max={100}
                step={1}
                disabled={disabled()}
                onChange={(v) => patchRecipe((d) => { d.detail.sharpness_mask = v; }, "detail.mask")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                label="亮度降噪"
                value={props.recipe.detail.denoise_luma}
                defaultValue={0}
                min={0}
                max={100}
                step={1}
                disabled={disabled()}
                onChange={(v) => patchRecipe((d) => { d.detail.denoise_luma = v; }, "detail.dnl")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                label="色彩降噪"
                value={props.recipe.detail.denoise_chroma}
                defaultValue={0}
                min={0}
                max={100}
                step={1}
                disabled={disabled()}
                onChange={(v) => patchRecipe((d) => { d.detail.denoise_chroma = v; }, "detail.dnc")}
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* 11. Independent Film Grain Section (`grain`) */}
        <section class="kr-acc-section">
          <SectionHeader id="grain" title="胶片颗粒" />
          <Show when={props.openSections.has("grain")}>
            <div class="kr-acc-body kr-slider-stack">
              <GradingSlider
                id="ctrl-grain-amount"
                label="颗粒强度"
                value={props.recipe.grain.amount}
                defaultValue={0}
                min={0}
                max={100}
                step={1}
                disabled={disabled()}
                highlighted={props.highlightControlId === "ctrl-grain-amount"}
                onChange={(v) => patchRecipe((d) => { d.grain.amount = v; }, "grain.amount")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                label="颗粒尺寸"
                value={props.recipe.grain.size}
                defaultValue={25}
                min={10}
                max={100}
                step={1}
                disabled={disabled() || props.recipe.grain.amount <= 0}
                onChange={(v) => patchRecipe((d) => { d.grain.size = v; }, "grain.size")}
                onCommit={props.onCommitManualEdit}
              />
              <GradingSlider
                label="粗糙度"
                value={props.recipe.grain.roughness}
                defaultValue={50}
                min={0}
                max={100}
                step={1}
                disabled={disabled() || props.recipe.grain.amount <= 0}
                onChange={(v) => patchRecipe((d) => { d.grain.roughness = v; }, "grain.rough")}
                onCommit={props.onCommitManualEdit}
              />
            </div>
          </Show>
        </section>

        {/* Bottom Reset All button (Shift+R) */}
        <div class="kr-panel-footer-reset">
          <button
            type="button"
            class="kr-ghost-btn kr-btn-full"
            disabled={disabled()}
            onClick={() => {
              props.onChangeRecipe(createDefaultRecipe());
              props.onCommitManualEdit();
            }}
          >
            <ResetIcon size={13} />
            <span>全部参数复位 (Shift+R)</span>
          </button>
        </div>
      </div>
    </aside>
  );
}
