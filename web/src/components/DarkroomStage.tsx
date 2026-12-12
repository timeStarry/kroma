/**
 * Center Darkroom Stage (`DESIGN.md` Sections 2 & 3 · R2 Hardened)
 * - Persistent hidden upload <input> outside empty-state <Show> so filmstrip "+ 导入" always works!
 * - Multi-Up overlay includes explicit "退出并排对比" button
 * - Revision DAG displays `↳ vN` parent-branch badge on forked/conflict branches
 * - Supports hold-`R` Reference Image flash comparison overlay
 */
import { createSignal, For, Show } from "solid-js";
import type { AssetSummary, RevisionNode, VariantCandidate } from "../api/client";
import {
  clamp,
  computeAspectCropRect,
  REGION_LABELS,
  type GeometryRecipe,
  type RegionKind,
} from "../engine/recipe";
import { BUILTIN_SAMPLES } from "../engine/samples";
import type { MaskOverlayStyle, SplitMode } from "../engine/webgl";
import { GradingSlider } from "./GradingSlider";
import {
  BackArrowIcon,
  BranchIcon,
  CloseIcon,
  CropIcon,
  EyeIcon,
  FilmstripIcon,
  FlipHIcon,
  FlipVIcon,
  LayersIcon,
  PlusIcon,
  RotateCcwIcon,
  RotateCwIcon,
  SplitHorizontalIcon,
  SplitVerticalIcon,
  SwapIcon,
  UploadIcon,
  ZebraIcon,
  ZoomIcon,
} from "./Icons";

export type StageBackdropTone = "dark" | "mid" | "gray18";
export type BottomTrayTab = "revisions" | "filmstrip";

export interface DarkroomStageProps {
  canvasRef: (el: HTMLCanvasElement) => void;
  hasAsset: boolean;
  assets: readonly AssetSummary[];
  activeAssetId: string | null;
  revisions: readonly RevisionNode[];
  headRevisionId: string | null;
  beforeRevisionId: string | null;
  isLocallyModified: boolean;
  agentRunning: boolean;
  showBatchReturn: boolean;
  refOverlayUrl: string | null;
  showRefHold: boolean;
  // Viewport state
  zoom: number;
  panX: number;
  panY: number;
  splitMode: SplitMode;
  splitPos: number;
  splitSwap: boolean;
  showOriginalHold: boolean;
  showZebra: boolean;
  maskOverlayActive: boolean;
  activeMaskRegion: RegionKind | null;
  maskOverlayStyle: MaskOverlayStyle;
  backdropTone: StageBackdropTone;
  cropMode: boolean;
  geometry: GeometryRecipe;
  // Variants multi-up
  activeVariants: readonly VariantCandidate[];
  activeVariantIndex: number | null;
  multiUpMode: "off" | "2up" | "3up";
  // Bottom tray
  trayOpen: boolean;
  trayTab: BottomTrayTab;
  // Callbacks
  onUploadFiles: (files: FileList) => void;
  onLoadSample: (sampleId: string) => void;
  onSelectAsset: (assetId: string) => void;
  onSwitchRevision: (revisionId: string) => void;
  onSetBeforeRevision: (revisionId: string | null) => void;
  onReturnToBatch: () => void;
  onSetZoomPan: (zoom: number, panX: number, panY: number) => void;
  onToggleSplit: () => void;
  onSetSplitMode: (mode: SplitMode) => void;
  onSetSplitPos: (pos: number) => void;
  onToggleSplitSwap: () => void;
  onSetOriginalHold: (hold: boolean) => void;
  onToggleZebra: () => void;
  onToggleMaskOverlay: () => void;
  onCycleMaskStyle: () => void;
  onSetBackdropTone: (tone: StageBackdropTone) => void;
  onToggleCropMode: () => void;
  onChangeGeometry: (geo: GeometryRecipe) => void;
  onCommitGeometry: () => void;
  onSelectMultiUpVariant: (index: number) => void;
  onExitMultiUp: () => void;
  onAdoptVariant: (variant: VariantCandidate) => void;
  onToggleTray: () => void;
  onSetTrayTab: (tab: BottomTrayTab) => void;
}

const ASPECT_PRESETS: { key: string | null; label: string; ratio: number | null }[] = [
  { key: null, label: "自由", ratio: null },
  { key: "1:1", label: "1:1", ratio: 1 },
  { key: "4:5", label: "4:5", ratio: 4 / 5 },
  { key: "4:3", label: "4:3", ratio: 4 / 3 },
  { key: "3:2", label: "3:2", ratio: 3 / 2 },
  { key: "16:9", label: "16:9", ratio: 16 / 9 },
  { key: "9:16", label: "9:16", ratio: 9 / 16 },
];

export function DarkroomStage(props: DarkroomStageProps) {
  const [dragOver, setDragOver] = createSignal(false);
  let stageViewportRef: HTMLDivElement | undefined;
  let stageUploadInputRef: HTMLInputElement | undefined;
  let panPointerId: number | null = null;
  let wipePointerId: number | null = null;
  let panStartX = 0;
  let panStartY = 0;
  let panOriginX = 0;
  let panOriginY = 0;

  const headRev = () => props.revisions.find((r) => r.id === props.headRevisionId) ?? null;
  const beforeRevLabel = () => {
    if (!props.beforeRevisionId) return "原片";
    const idx = props.revisions.findIndex((r) => r.id === props.beforeRevisionId);
    return idx >= 0 ? `v${idx + 1}` : "基准版";
  };
  const currentBreadcrumb = () => {
    if (!props.hasAsset) return "未加载照片";
    if (props.activeVariantIndex !== null && props.activeVariants[props.activeVariantIndex]) {
      return `方案 ${props.activeVariantIndex + 1} 预览`;
    }
    const idx = props.revisions.findIndex((r) => r.id === props.headRevisionId);
    const rev = headRev();
    const tag =
      rev?.author_type === "agent"
        ? "Agent"
        : rev?.author_type === "auto"
          ? "Auto"
          : "User";
    const base = idx >= 0 ? `v${idx + 1} · ${tag}` : "原片";
    return props.isLocallyModified ? `${base} · 微调中` : base;
  };

  const parentBranchTag = (rev: RevisionNode, idx: number): string | null => {
    if (!rev.parent_id || idx === 0) return null;
    const prev = props.revisions[idx - 1];
    if (prev && prev.id === rev.parent_id && !rev.is_branch_conflict) return null;
    const pIdx = props.revisions.findIndex((r) => r.id === rev.parent_id);
    if (pIdx >= 0) return `↳ v${pIdx + 1}`;
    return rev.is_branch_conflict ? "↳ 分支" : null;
  };

  const activeAssetDims = () => {
    const cur = props.assets.find((a) => a.id === props.activeAssetId);
    return {
      w: cur && cur.width > 0 ? cur.width : 1500,
      h: cur && cur.height > 0 ? cur.height : 1000,
    };
  };

  const applyAspectPreset = (presetKey: string | null, ratio: number | null) => {
    const g = structuredClone(props.geometry);
    g.aspect_preset = presetKey;
    const { w, h } = activeAssetDims();
    g.crop = computeAspectCropRect(w, h, g.rotate_90, ratio);
    props.onChangeGeometry(g);
    props.onCommitGeometry();
  };

  const applyRotate90 = (delta: -90 | 90) => {
    const g = structuredClone(props.geometry);
    g.rotate_90 = (((g.rotate_90 + delta) % 360) + 360) % 360 as 0 | 90 | 180 | 270;
    if (g.aspect_preset) {
      const preset = ASPECT_PRESETS.find((p) => p.key === g.aspect_preset);
      if (preset) {
        const { w, h } = activeAssetDims();
        g.crop = computeAspectCropRect(w, h, g.rotate_90, preset.ratio);
      }
    }
    props.onChangeGeometry(g);
    props.onCommitGeometry();
  };

  const updateWipeFromPointer = (clientX: number, clientY: number) => {
    const el = stageViewportRef;
    if (!el) return;
    const rect = el.getBoundingClientRect();
    const pos =
      props.splitMode === "horizontal"
        ? clamp((clientY - rect.top) / Math.max(rect.height, 1), 0.04, 0.96)
        : clamp((clientX - rect.left) / Math.max(rect.width, 1), 0.04, 0.96);
    props.onSetSplitPos(pos);
  };

  const multiUpTiles = () => {
    if (props.multiUpMode === "off" || props.activeVariants.length === 0) return [];
    const n = props.multiUpMode === "2up" ? 2 : 3;
    return props.activeVariants.slice(0, n);
  };

  return (
    <main
      class="kr-stage-column"
      classList={{
        "is-bg-dark": props.backdropTone === "dark",
        "is-bg-mid": props.backdropTone === "mid",
        "is-bg-gray18": props.backdropTone === "gray18",
      }}
      aria-label="暗房预览舞台"
    >
      {/* Persistent hidden file input (ALWAYS mounted so filmstrip '+ 导入' never fails!) */}
      <input
        ref={stageUploadInputRef}
        type="file"
        accept="image/jpeg,image/png,image/webp,image/tiff"
        multiple
        class="kr-sr-only"
        onChange={(e) => {
          if (e.currentTarget.files && e.currentTarget.files.length > 0) {
            props.onUploadFiles(e.currentTarget.files);
            e.currentTarget.value = "";
          }
        }}
      />

      {/* Top 2px Amber Progress Hairline during Agent Tier 1/2 Execution */}
      <Show when={props.agentRunning}>
        <div class="kr-stage-progress" role="progressbar" aria-label="AI 调色运行中">
          <div class="kr-stage-progress-bar" />
        </div>
      </Show>

      {/* Optional Batch Wall Return Banner */}
      <Show when={props.showBatchReturn}>
        <div class="kr-batch-return-bar">
          <button type="button" class="kr-ghost-btn" onClick={props.onReturnToBatch}>
            <BackArrowIcon size={14} />
            <span>返回批量一致性墙</span>
          </button>
          <span class="kr-muted">单图精修模式 · 修改将同步回对应批次</span>
        </div>
      </Show>

      {/* Main WebGL2 Viewport Cavity */}
      <div
        ref={stageViewportRef}
        class="kr-stage-viewport"
        classList={{
          "is-drag-over": dragOver(),
          "is-zoomed": props.zoom > 1.01,
        }}
        onDragOver={(e) => {
          e.preventDefault();
          setDragOver(true);
        }}
        onDragLeave={() => setDragOver(false)}
        onDrop={(e) => {
          e.preventDefault();
          setDragOver(false);
          if (e.dataTransfer?.files && e.dataTransfer.files.length > 0) {
            props.onUploadFiles(e.dataTransfer.files);
          }
        }}
        onWheel={(e) => {
          if (!props.hasAsset || props.multiUpMode !== "off") return;
          e.preventDefault();
          const factor = e.deltaY < 0 ? 1.12 : 0.89;
          const nextZoom = clamp(props.zoom * factor, 1, 6);
          if (nextZoom <= 1.01) {
            props.onSetZoomPan(1, 0, 0);
          } else {
            props.onSetZoomPan(nextZoom, props.panX, props.panY);
          }
        }}
        onPointerDown={(e) => {
          if (!props.hasAsset || props.multiUpMode !== "off" || props.cropMode) return;
          if (wipePointerId !== null || panPointerId !== null) return;
          if (props.zoom > 1.01 && e.button === 0) {
            panPointerId = e.pointerId;
            panStartX = e.clientX;
            panStartY = e.clientY;
            panOriginX = props.panX;
            panOriginY = props.panY;
            e.currentTarget.setPointerCapture(e.pointerId);
          }
        }}
        onPointerMove={(e) => {
          if (wipePointerId === e.pointerId) {
            updateWipeFromPointer(e.clientX, e.clientY);
          } else if (panPointerId === e.pointerId) {
            const dpr = Math.min(window.devicePixelRatio || 1, 2);
            const dx = (e.clientX - panStartX) * dpr;
            const dy = (panStartY - e.clientY) * dpr;
            props.onSetZoomPan(props.zoom, panOriginX + dx, panOriginY + dy);
          }
        }}
        onPointerUp={(e) => {
          if (wipePointerId === e.pointerId) wipePointerId = null;
          if (panPointerId === e.pointerId) {
            panPointerId = null;
            try {
              if (e.currentTarget.hasPointerCapture(e.pointerId)) {
                e.currentTarget.releasePointerCapture(e.pointerId);
              }
            } catch {
              // ignore
            }
          }
        }}
        onPointerCancel={(e) => {
          if (wipePointerId === e.pointerId) wipePointerId = null;
          if (panPointerId === e.pointerId) panPointerId = null;
        }}
        onLostPointerCapture={() => {
          panPointerId = null;
        }}
      >
        {/* Single Persistent WebGL2 Canvas */}
        <canvas
          ref={props.canvasRef}
          class="kr-webgl-canvas"
          classList={{ "is-hidden": !props.hasAsset }}
          aria-label="Kroma WebGL2 实时校色画布"
        />

        {/* Hold-R Reference Style Photo Flash Overlay */}
        <Show when={props.showRefHold && props.refOverlayUrl}>
          <div class="kr-ref-flash-overlay">
            <img src={props.refOverlayUrl!} alt="参考图对比" class="kr-ref-flash-img" />
            <div class="kr-stage-status-pill">参考图对比中（松开 R 返回）</div>
          </div>
        </Show>

        {/* Empty State with 3 One-Click Studio Samples */}
        <Show when={!props.hasAsset}>
          <div class="kr-empty-stage">
            <div class="kr-empty-card">
              <div class="kr-empty-title">精密暗房参数化调色工作台</div>
              <p class="kr-empty-desc">
                拖入照片文件或直接载入内置校准样片，体验 60fps WebGL2 14 阶线性光管线与语义蒙版精修。
              </p>
              <button
                type="button"
                class="kr-primary-btn"
                onClick={() => stageUploadInputRef?.click()}
              >
                <UploadIcon size={14} />
                <span>从本地导入照片</span>
              </button>

              <div class="kr-sample-divider">或一键体验内置暗房样片</div>
              <div class="kr-sample-grid">
                <For each={BUILTIN_SAMPLES}>
                  {(sample) => (
                    <button
                      type="button"
                      class="kr-sample-btn"
                      onClick={() => props.onLoadSample(sample.id)}
                    >
                      <span class="kr-sample-title">{sample.title}</span>
                      <span class="kr-sample-sub">{sample.subtitle}</span>
                      <span class="kr-sample-meta kr-num">{sample.cameraMeta}</span>
                    </button>
                  )}
                </For>
              </div>
            </div>
          </div>
        </Show>

        {/* Split Compare Wipe Handle Overlay (1:1 screen-aligned with DISPLAY_FS) */}
        <Show
          when={
            props.hasAsset &&
            props.splitMode !== "off" &&
            props.multiUpMode === "off" &&
            !props.cropMode
          }
        >
          <div
            class="kr-wipe-line"
            classList={{
              "is-vertical": props.splitMode === "vertical",
              "is-horizontal": props.splitMode === "horizontal",
            }}
            style={
              props.splitMode === "vertical"
                ? { left: `${props.splitPos * 100}%` }
                : { top: `${props.splitPos * 100}%` }
            }
          >
            <button
              type="button"
              class="kr-wipe-handle"
              aria-label="拖动分屏对比线"
              onPointerDown={(e) => {
                if (e.button !== 0 || wipePointerId !== null) return;
                e.stopPropagation();
                wipePointerId = e.pointerId;
                e.currentTarget.setPointerCapture(e.pointerId);
              }}
              onPointerMove={(e) => {
                if (wipePointerId !== e.pointerId) return;
                e.stopPropagation();
                updateWipeFromPointer(e.clientX, e.clientY);
              }}
              onPointerUp={(e) => {
                if (wipePointerId !== e.pointerId) return;
                wipePointerId = null;
                e.stopPropagation();
                try {
                  if (e.currentTarget.hasPointerCapture(e.pointerId)) {
                    e.currentTarget.releasePointerCapture(e.pointerId);
                  }
                } catch {
                  // ignore
                }
              }}
              onPointerCancel={(e) => {
                if (wipePointerId !== e.pointerId) return;
                wipePointerId = null;
                e.stopPropagation();
              }}
              onLostPointerCapture={() => {
                wipePointerId = null;
              }}
            >
              <SwapIcon size={12} />
            </button>
          </div>
          <div class="kr-split-pill is-start">
            {props.splitSwap ? "当前效果" : beforeRevLabel()}
          </div>
          <div class="kr-split-pill is-end">
            {props.splitSwap ? beforeRevLabel() : "当前效果"}
          </div>
        </Show>

        {/* Hold Original / Mask Active Micro Badge */}
        <Show when={props.hasAsset && props.showOriginalHold && !props.showRefHold}>
          <div class="kr-stage-status-pill">原片基准预览（松开 \ 返回）</div>
        </Show>
        <Show
          when={
            props.hasAsset &&
            props.activeMaskRegion &&
            !props.showOriginalHold &&
            !props.showRefHold
          }
        >
          <div class="kr-stage-status-pill">
            语义蒙版：{REGION_LABELS[props.activeMaskRegion!]} ·{" "}
            {props.maskOverlayStyle === 0
              ? "宝石红"
              : props.maskOverlayStyle === 1
                ? "翠绿"
                : "轮廓线"}
          </div>
        </Show>

        {/* 2-Up / 3-Up Multi-Variant Overlay Badges + Explicit Exit Button */}
        <Show when={props.hasAsset && multiUpTiles().length > 0}>
          <div class="kr-multiup-overlay">
            <For each={multiUpTiles()}>
              {(variant, idx) => (
                <div class="kr-multiup-slot">
                  <div class="kr-multiup-top">
                    <span class="kr-multiup-tag kr-num">
                      {idx() + 1} · {variant.label}
                    </span>
                    <button
                      type="button"
                      class="kr-primary-btn kr-btn-xs"
                      onClick={() => props.onAdoptVariant(variant)}
                    >
                      采用
                    </button>
                  </div>
                </div>
              )}
            </For>
            <button
              type="button"
              class="kr-multiup-exit-btn"
              onClick={props.onExitMultiUp}
              title="退出并排对比返回单图舞台"
            >
              <CloseIcon size={12} />
              <span>退出并排对比</span>
            </button>
          </div>
        </Show>

        {/* Interactive Crop & Straighten Overlay (`C`) */}
        <Show when={props.hasAsset && props.cropMode}>
          <div class="kr-crop-bar" role="region" aria-label="裁剪与拉直控制条">
            <div class="kr-crop-row">
              <div class="kr-segmented kr-segmented-xs" role="group" aria-label="画幅比例">
                {ASPECT_PRESETS.map((p) => (
                  <button
                    type="button"
                    class="kr-seg-btn"
                    classList={{ "is-active": props.geometry.aspect_preset === p.key }}
                    onClick={() => applyAspectPreset(p.key, p.ratio)}
                  >
                    {p.label}
                  </button>
                ))}
              </div>
              <div class="kr-btn-group">
                <button
                  type="button"
                  class="kr-icon-btn"
                  title="逆时针旋转 90°"
                  aria-label="逆时针旋转 90 度"
                  onClick={() => applyRotate90(-90)}
                >
                  <RotateCcwIcon size={14} />
                </button>
                <button
                  type="button"
                  class="kr-icon-btn"
                  title="顺时针旋转 90°"
                  aria-label="顺时针旋转 90 度"
                  onClick={() => applyRotate90(90)}
                >
                  <RotateCwIcon size={14} />
                </button>
                <button
                  type="button"
                  class="kr-icon-btn"
                  classList={{ "is-active": props.geometry.flip_h }}
                  title="水平翻转"
                  aria-label="水平翻转"
                  onClick={() => {
                    const g = structuredClone(props.geometry);
                    g.flip_h = !g.flip_h;
                    props.onChangeGeometry(g);
                    props.onCommitGeometry();
                  }}
                >
                  <FlipHIcon size={14} />
                </button>
                <button
                  type="button"
                  class="kr-icon-btn"
                  classList={{ "is-active": props.geometry.flip_v }}
                  title="垂直翻转"
                  aria-label="垂直翻转"
                  onClick={() => {
                    const g = structuredClone(props.geometry);
                    g.flip_v = !g.flip_v;
                    props.onChangeGeometry(g);
                    props.onCommitGeometry();
                  }}
                >
                  <FlipVIcon size={14} />
                </button>
              </div>
              <div class="kr-crop-angle-wrap">
                <GradingSlider
                  label="水平拉直"
                  value={props.geometry.angle}
                  defaultValue={0}
                  min={-45}
                  max={45}
                  step={0.1}
                  precision={1}
                  unit="°"
                  onChange={(angle) => {
                    const g = structuredClone(props.geometry);
                    g.angle = angle;
                    props.onChangeGeometry(g);
                  }}
                  onCommit={props.onCommitGeometry}
                />
              </div>
              <button
                type="button"
                class="kr-primary-btn kr-btn-sm"
                onClick={props.onToggleCropMode}
              >
                完成裁剪
              </button>
            </div>
          </div>
        </Show>
      </div>

      {/* 36px Stage Bottom Control Bar (STRICTLY OUTSIDE Canvas) */}
      <div class="kr-stage-bar" role="toolbar" aria-label="暗房舞台视口控制">
        <div class="kr-stage-bar-left">
          <button
            type="button"
            class="kr-stage-tool-btn kr-num"
            classList={{ "is-active": props.zoom > 1.01 }}
            disabled={!props.hasAsset}
            title="切换适应窗口 / 100% 检视 (Z)"
            onClick={() =>
              props.zoom > 1.01 ? props.onSetZoomPan(1, 0, 0) : props.onSetZoomPan(2, 0, 0)
            }
          >
            <ZoomIcon size={13} />
            <span>{props.zoom <= 1.01 ? "Fit" : `${Math.round(props.zoom * 100)}%`}</span>
          </button>

          <div class="kr-divider-v" />

          <button
            type="button"
            class="kr-stage-tool-btn"
            classList={{ "is-active": props.splitMode !== "off" }}
            disabled={!props.hasAsset}
            title="分屏对比开关 (Y)"
            onClick={props.onToggleSplit}
          >
            <Show
              when={props.splitMode === "horizontal"}
              fallback={<SplitVerticalIcon size={13} />}
            >
              <SplitHorizontalIcon size={13} />
            </Show>
            <span>分屏</span>
          </button>

          <Show when={props.splitMode !== "off"}>
            <button
              type="button"
              class="kr-icon-btn kr-icon-btn-xs"
              title="切换横/竖分屏方向"
              aria-label="切换横竖分屏方向"
              onClick={() =>
                props.onSetSplitMode(props.splitMode === "vertical" ? "horizontal" : "vertical")
              }
            >
              <Show
                when={props.splitMode === "vertical"}
                fallback={<SplitVerticalIcon size={13} />}
              >
                <SplitHorizontalIcon size={13} />
              </Show>
            </button>
            <button
              type="button"
              class="kr-icon-btn kr-icon-btn-xs"
              classList={{ "is-active": props.splitSwap }}
              title="交换前后画面位置"
              aria-label="交换分屏前后"
              onClick={props.onToggleSplitSwap}
            >
              <SwapIcon size={13} />
            </button>
          </Show>

          <button
            type="button"
            class="kr-stage-tool-btn"
            classList={{ "is-active": props.showOriginalHold }}
            disabled={!props.hasAsset}
            title="按住查看原片 (\)"
            onPointerDown={(e) => {
              if (e.button !== 0) return;
              props.onSetOriginalHold(true);
            }}
            onPointerUp={() => props.onSetOriginalHold(false)}
            onPointerCancel={() => props.onSetOriginalHold(false)}
            onLostPointerCapture={() => props.onSetOriginalHold(false)}
            onPointerLeave={() => {
              if (props.showOriginalHold) props.onSetOriginalHold(false);
            }}
          >
            <EyeIcon size={13} />
            <span>原图</span>
          </button>

          <button
            type="button"
            class="kr-stage-tool-btn"
            classList={{ "is-active": props.showZebra }}
            disabled={!props.hasAsset}
            title="高光/暗部溢出斑马纹 (J)"
            aria-pressed={props.showZebra}
            onClick={props.onToggleZebra}
          >
            <ZebraIcon size={13} />
            <span>溢出</span>
          </button>

          <button
            type="button"
            class="kr-stage-tool-btn"
            classList={{ "is-active": props.maskOverlayActive }}
            disabled={!props.hasAsset}
            title="语义蒙版叠加 (O 开关 · Shift+O 循环三色)"
            aria-pressed={props.maskOverlayActive}
            onClick={(e) => {
              if (e.shiftKey) props.onCycleMaskStyle();
              else props.onToggleMaskOverlay();
            }}
          >
            <LayersIcon size={13} />
            <span>蒙版</span>
          </button>

          <button
            type="button"
            class="kr-stage-tool-btn"
            classList={{ "is-active": props.cropMode }}
            disabled={!props.hasAsset}
            title="裁剪与水平拉直 (C)"
            aria-pressed={props.cropMode}
            onClick={props.onToggleCropMode}
          >
            <CropIcon size={13} />
            <span>裁剪</span>
          </button>

          <div class="kr-divider-v" />

          <div class="kr-backdrop-swatches" role="radiogroup" aria-label="校色灰阶背景">
            {(
              [
                ["dark", "极暗 #0d0d0d"],
                ["mid", "暗灰 #1e1e1e"],
                ["gray18", "18%中灰 #4a4a4a"],
              ] as const
            ).map(([tone, title]) => (
              <button
                type="button"
                role="radio"
                aria-checked={props.backdropTone === tone}
                aria-label={title}
                title={title}
                class={`kr-bg-swatch is-${tone}`}
                classList={{ "is-active": props.backdropTone === tone }}
                onClick={() => props.onSetBackdropTone(tone)}
              />
            ))}
          </div>
        </div>

        <div class="kr-stage-bar-right">
          <span class="kr-rev-breadcrumb kr-num">{currentBreadcrumb()}</span>
          <button
            type="button"
            class="kr-stage-tool-btn"
            classList={{ "is-active": props.trayOpen }}
            aria-expanded={props.trayOpen}
            onClick={props.onToggleTray}
            title="展开或收起底部版本树 / 胶片带托盘 (M / N)"
          >
            <Show when={props.trayTab === "revisions"} fallback={<FilmstripIcon size={13} />}>
              <BranchIcon size={13} />
            </Show>
            <span>{props.trayTab === "revisions" ? "版本树" : "胶片带"}</span>
          </button>
        </div>
      </div>

      {/* Collapsible 84px Bottom Tray: [版本树 (M) | 胶片带 (N)] */}
      <Show when={props.trayOpen}>
        <section class="kr-bottom-tray" aria-label="版本历史与胶片带托盘">
          <div class="kr-tray-tabs" role="tablist" aria-label="托盘视图切换">
            <button
              type="button"
              role="tab"
              class="kr-tray-tab"
              classList={{ "is-active": props.trayTab === "revisions" }}
              aria-selected={props.trayTab === "revisions"}
              onClick={() => props.onSetTrayTab("revisions")}
            >
              <BranchIcon size={13} />
              <span>版本树</span>
            </button>
            <button
              type="button"
              role="tab"
              class="kr-tray-tab"
              classList={{ "is-active": props.trayTab === "filmstrip" }}
              aria-selected={props.trayTab === "filmstrip"}
              onClick={() => props.onSetTrayTab("filmstrip")}
            >
              <FilmstripIcon size={13} />
              <span>胶片带</span>
            </button>
          </div>

          <div class="kr-tray-content">
            <Show
              when={props.trayTab === "revisions"}
              fallback={
                <div class="kr-filmstrip">
                  <For each={props.assets}>
                    {(asset) => (
                      <button
                        type="button"
                        class="kr-film-tile"
                        classList={{ "is-active": asset.id === props.activeAssetId }}
                        onClick={() => props.onSelectAsset(asset.id)}
                      >
                        <img src={asset.thumb_url} alt={asset.filename} class="kr-film-thumb" />
                        <span class="kr-film-name kr-truncate">{asset.filename}</span>
                      </button>
                    )}
                  </For>
                  <button
                    type="button"
                    class="kr-film-add"
                    onClick={() => stageUploadInputRef?.click()}
                    title="导入更多照片"
                  >
                    <PlusIcon size={16} />
                    <span>导入</span>
                  </button>
                </div>
              }
            >
              <div class="kr-rev-strip">
                <Show
                  when={props.revisions.length > 0}
                  fallback={<div class="kr-muted">尚无历史版本节点</div>}
                >
                  <For each={props.revisions}>
                    {(rev, idx) => {
                      const isHead = () => rev.id === props.headRevisionId;
                      const isBefore = () => rev.id === props.beforeRevisionId;
                      const forkTag = () => parentBranchTag(rev, idx());
                      return (
                        <div class="kr-rev-node-wrap">
                          <Show when={idx() > 0}>
                            <div class="kr-rev-connector" />
                          </Show>
                          <div
                            class="kr-rev-card"
                            classList={{ "is-head": isHead(), "is-before": isBefore() }}
                          >
                            <button
                              type="button"
                              class="kr-rev-select"
                              onClick={() => props.onSwitchRevision(rev.id)}
                              title={`切换至 v${idx() + 1}: ${rev.summary}`}
                            >
                              <span
                                class="kr-rev-geom"
                                classList={{
                                  "is-auto": rev.author_type === "auto",
                                  "is-agent": rev.author_type === "agent",
                                  "is-user": rev.author_type === "user",
                                  "has-pass": rev.critic?.verdict === "PASS",
                                  "has-warn": rev.critic?.verdict === "WARN",
                                  "has-fail": rev.critic?.verdict === "FAIL",
                                }}
                              />
                              <div class="kr-rev-meta">
                                <div class="kr-rev-id kr-num">
                                  <span>
                                    v{idx() + 1} ·{" "}
                                    {rev.author_type === "agent"
                                      ? "Agent"
                                      : rev.author_type === "auto"
                                        ? "Auto"
                                        : "User"}
                                  </span>
                                  <Show when={forkTag()}>
                                    <span class="kr-rev-fork-tag">{forkTag()}</span>
                                  </Show>
                                </div>
                                <div class="kr-rev-summary kr-truncate">{rev.summary}</div>
                              </div>
                            </button>
                            <button
                              type="button"
                              class="kr-rev-before-btn"
                              classList={{ "is-active": isBefore() }}
                              title={isBefore() ? "取消作为分屏基准" : "设为分屏基准 (Set Before)"}
                              onClick={() => props.onSetBeforeRevision(isBefore() ? null : rev.id)}
                            >
                              {isBefore() ? "基准中" : "设为基准"}
                            </button>
                          </div>
                        </div>
                      );
                    }}
                  </For>
                </Show>
              </div>
            </Show>
          </div>
        </section>
      </Show>
    </main>
  );
}
