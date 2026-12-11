/**
 * Export Dialog (`<dialog>` + `showModal()`, `closedby="any"` + fallback backdrop dismiss)
 * Remembers last export config in localStorage; supports JPEG/PNG/XMP/CUBE/JSON;
 * honestly discloses Lightroom `.xmp` mapping coverage.
 */
import { createEffect, createSignal, onCleanup, onMount, Show } from "solid-js";
import type { ExportAssetParams } from "../api/client";
import type { EditRecipe } from "../engine/recipe";
import { GradingSlider } from "./GradingSlider";
import { CloseIcon, DownloadIcon } from "./Icons";

export interface ExportDialogProps {
  open: boolean;
  filename: string;
  recipe: EditRecipe;
  exporting: boolean;
  degradedLocalRaster?: boolean;
  onClose: () => void;
  onExport: (params: ExportAssetParams) => void;
}

const STORAGE_KEY = "kroma_export_prefs_v1";

interface SavedExportPrefs {
  format: ExportAssetParams["format"];
  quality: number;
  maxEdge: number | null;
  colorSpace: NonNullable<ExportAssetParams["color_space"]>;
  preserveExif: boolean;
}

const DEFAULT_PREFS: SavedExportPrefs = {
  format: "jpeg",
  quality: 94,
  maxEdge: null,
  colorSpace: "srgb",
  preserveExif: true,
};

function loadPrefs(): SavedExportPrefs {
  try {
    const raw = localStorage.getItem(STORAGE_KEY);
    if (!raw) return DEFAULT_PREFS;
    return { ...DEFAULT_PREFS, ...(JSON.parse(raw) as Partial<SavedExportPrefs>) };
  } catch {
    return DEFAULT_PREFS;
  }
}

export function ExportDialog(props: ExportDialogProps) {
  const initial = loadPrefs();
  const [format, setFormat] = createSignal<ExportAssetParams["format"]>(initial.format);
  const [quality, setQuality] = createSignal(initial.quality);
  const [maxEdge, setMaxEdge] = createSignal<number | null>(initial.maxEdge);
  const [colorSpace, setColorSpace] = createSignal<NonNullable<ExportAssetParams["color_space"]>>(
    initial.colorSpace,
  );
  const [preserveExif, setPreserveExif] = createSignal(initial.preserveExif);

  let dialogRef: HTMLDialogElement | undefined;

  // Fallback light-dismiss for Safari using pointerdown+pointerup to prevent accidental drag-out close
  onMount(() => {
    const el = dialogRef;
    if (!el) return;
    let downOnBackdrop = false;
    const isOutside = (ev: PointerEvent) => {
      if (ev.target !== el) return false;
      const rect = el.getBoundingClientRect();
      return !(
        rect.top <= ev.clientY &&
        ev.clientY <= rect.top + rect.height &&
        rect.left <= ev.clientX &&
        ev.clientX <= rect.left + rect.width
      );
    };
    const onDown = (ev: PointerEvent) => {
      if ("closedBy" in HTMLDialogElement.prototype) return;
      downOnBackdrop = isOutside(ev);
    };
    const onUp = (ev: PointerEvent) => {
      if ("closedBy" in HTMLDialogElement.prototype) return;
      if (downOnBackdrop && isOutside(ev)) el.close();
      downOnBackdrop = false;
    };
    el.addEventListener("pointerdown", onDown);
    el.addEventListener("pointerup", onUp);
    onCleanup(() => {
      el.removeEventListener("pointerdown", onDown);
      el.removeEventListener("pointerup", onUp);
    });
  });

  createEffect(() => {
    const el = dialogRef;
    if (!el) return;
    if (props.open && !el.open) {
      el.showModal();
    } else if (!props.open && el.open) {
      el.close();
    }
  });

  const persist = () => {
    try {
      const data: SavedExportPrefs = {
        format: format(),
        quality: quality(),
        maxEdge: maxEdge(),
        colorSpace: colorSpace(),
        preserveExif: preserveExif(),
      };
      localStorage.setItem(STORAGE_KEY, JSON.stringify(data));
    } catch {
      // ignore storage errors
    }
  };

  const resetDefaults = () => {
    setFormat(DEFAULT_PREFS.format);
    setQuality(DEFAULT_PREFS.quality);
    setMaxEdge(DEFAULT_PREFS.maxEdge);
    setColorSpace(DEFAULT_PREFS.colorSpace);
    setPreserveExif(DEFAULT_PREFS.preserveExif);
    persist();
  };

  const handleSubmit = (e: SubmitEvent) => {
    e.preventDefault();
    persist();
    props.onExport({
      format: format(),
      quality: quality(),
      max_edge: maxEdge(),
      color_space: colorSpace(),
      preserve_exif: preserveExif(),
      recipe: props.recipe,
    });
  };

  const isRaster = () => format() === "jpeg" || format() === "png";

  return (
    <dialog
      ref={dialogRef}
      class="kr-dialog"
      aria-labelledby="kr-export-title"
      onClose={() => {
        if (props.open) props.onClose();
      }}
      {...({ closedby: "any" } as Record<string, string>)}
    >
      <form class="kr-dialog-form" onSubmit={handleSubmit}>
        <div class="kr-dialog-head">
          <div>
            <h2 id="kr-export-title" class="kr-dialog-title">
              导出成片与调色资产
            </h2>
            <p class="kr-dialog-sub kr-truncate">{props.filename}</p>
          </div>
          <button
            type="button"
            class="kr-icon-btn"
            onClick={props.onClose}
            aria-label="关闭导出弹窗"
          >
            <CloseIcon size={16} />
          </button>
        </div>

        <div class="kr-dialog-body">
          <div class="kr-field-block">
            <span class="kr-field-label">导出格式</span>
            <div class="kr-segmented kr-segmented-wrap" role="radiogroup" aria-label="导出格式">
              {(
                [
                  ["jpeg", "JPEG"],
                  ["png", "PNG"],
                  ["xmp", "Lightroom .xmp"],
                  ["cube", "33³ .cube LUT"],
                  ["json", "配方 JSON"],
                ] as const
              ).map(([fmt, lbl]) => (
                <button
                  type="button"
                  role="radio"
                  aria-checked={format() === fmt}
                  class="kr-seg-btn"
                  classList={{ "is-active": format() === fmt }}
                  onClick={() => setFormat(fmt)}
                >
                  {lbl}
                </button>
              ))}
            </div>
          </div>

          <Show when={isRaster()}>
            <Show when={format() === "jpeg"}>
              <GradingSlider
                label="JPEG 品质"
                value={quality()}
                defaultValue={94}
                min={60}
                max={100}
                step={1}
                unit="%"
                onChange={setQuality}
              />
            </Show>

            <div class="kr-field-block">
              <span class="kr-field-label">长边分辨率</span>
              <div class="kr-segmented" role="radiogroup" aria-label="导出尺寸">
                {(
                  [
                    [null, "原尺寸"],
                    [4096, "4096px"],
                    [2048, "2048px"],
                    [1200, "1200px"],
                  ] as const
                ).map(([edge, lbl]) => (
                  <button
                    type="button"
                    role="radio"
                    aria-checked={maxEdge() === edge}
                    class="kr-seg-btn"
                    classList={{ "is-active": maxEdge() === edge }}
                    onClick={() => setMaxEdge(edge)}
                  >
                    {lbl}
                  </button>
                ))}
              </div>
            </div>

            <div class="kr-field-block">
              <span class="kr-field-label">输出色彩空间 (ICC v2.1)</span>
              <div class="kr-segmented" role="radiogroup" aria-label="色彩空间">
                {(
                  [
                    ["srgb", "sRGB"],
                    ["display_p3", "Display P3"],
                    ["adobe_rgb", "Adobe RGB"],
                  ] as const
                ).map(([cs, lbl]) => (
                  <button
                    type="button"
                    role="radio"
                    aria-checked={colorSpace() === cs}
                    class="kr-seg-btn"
                    classList={{ "is-active": colorSpace() === cs }}
                    onClick={() => setColorSpace(cs)}
                  >
                    {lbl}
                  </button>
                ))}
              </div>
            </div>

            <div class="kr-field-block">
              <span class="kr-field-label">EXIF 元数据策略</span>
              <div class="kr-segmented" role="radiogroup" aria-label="EXIF 元数据策略">
                <button
                  type="button"
                  role="radio"
                  aria-checked={preserveExif()}
                  class="kr-seg-btn"
                  classList={{ "is-active": preserveExif() }}
                  onClick={() => setPreserveExif(true)}
                >
                  仅保留光学参数（脱敏 GPS）
                </button>
                <button
                  type="button"
                  role="radio"
                  aria-checked={!preserveExif()}
                  class="kr-seg-btn"
                  classList={{ "is-active": !preserveExif() }}
                  onClick={() => setPreserveExif(false)}
                >
                  全部清除
                </button>
              </div>
            </div>
          </Show>

          <Show when={isRaster() && props.degradedLocalRaster}>
            <div class="kr-dialog-error" role="alert">
              当前 GPU 已降级为 8-bit 预览且未连接云端引擎，已禁止本地光栅导出以防止色彩精度失真；可连接服务端导出或选择 XMP / .cube / JSON。
            </div>
          </Show>

          <Show when={format() === "xmp"}>
            <div class="kr-info-box">
              <div class="kr-info-title">Lightroom 兼容参数映射说明</div>
              <p class="kr-info-line">
                <strong>完整映射：</strong>白平衡、曝光/对比/高光/阴影/白黑场、清晰度、去雾、自然饱和度、8 通道 HSL、锐化与颗粒。
              </p>
              <p class="kr-info-line">
                <strong>边界提示：</strong>
                {props.recipe.look.look_id
                  ? "当前包含 3D LUT 风格 Look，标准 .xmp 无法无损内嵌三维查找表；语义局部蒙版亦不写入 .xmp，如需 100% 像素一致请导出栅格成片。"
                  : "语义局部蒙版不写入标准 .xmp，如需 100% 像素一致请导出栅格成片。"}
              </p>
            </div>
          </Show>

          <Show when={format() === "cube"}>
            <div class="kr-info-box">
              <div class="kr-info-title">标准 33³ 3D LUT (.cube)</div>
              <p class="kr-info-line">
                烘焙全部全局色彩分级（白平衡、色调、曲线、三向色轮、HSL 与风格 Look）为行业通用 33³ .cube，可直接导入 DaVinci Resolve、Premiere 或相机监看。
              </p>
              <p class="kr-info-line">
                <strong>边界提示：</strong>3D LUT 仅记录全局色彩查找映射，不包含空间局部蒙版、裁剪旋转、降噪锐化与胶片颗粒。
              </p>
            </div>
          </Show>
        </div>

        <div class="kr-dialog-foot">
          <button type="button" class="kr-ghost-btn" onClick={resetDefaults}>
            恢复默认配置
          </button>
          <div class="kr-dialog-foot-right">
            <button type="button" class="kr-control-btn" onClick={props.onClose}>
              取消
            </button>
            <button
              type="submit"
              class="kr-primary-btn"
              disabled={props.exporting || (isRaster() && Boolean(props.degradedLocalRaster))}
            >
              <DownloadIcon size={14} />
              <span>{props.exporting ? "导出处理中…" : "确认导出"}</span>
            </button>
          </div>
        </div>
      </form>
    </dialog>
  );
}
