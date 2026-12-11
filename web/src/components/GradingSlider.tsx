/**
 * Precision Darkroom Grading Slider (`DESIGN.md` Section 4 · R2 Hardened)
 * - 36px total height on native <input type="range">
 * - Resolves single-click inline edit vs double-click reset conflict cleanly
 * - Supports Shift+drag AND Shift+Arrow 0.1x precision, native keyboard stepping + onCommit
 * - Resting neutral silver-gray fill; amber ONLY while dragging / focused / pulsing
 */
import { createSignal, onCleanup, Show } from "solid-js";
import { clamp } from "../engine/recipe";

export interface GradingSliderProps {
  id?: string;
  label: string;
  value: number;
  defaultValue: number;
  min: number;
  max: number;
  step?: number;
  precision?: number;
  unit?: string;
  variant?: "default" | "temp" | "tint";
  disabled?: boolean;
  highlighted?: boolean;
  onChange: (next: number) => void;
  onCommit?: () => void;
}

export function GradingSlider(props: GradingSliderProps) {
  const [dragging, setDragging] = createSignal(false);
  const [editing, setEditing] = createSignal(false);
  const [draftText, setDraftText] = createSignal("");
  const [shiftHeld, setShiftHeld] = createSignal(false);
  let editRef: HTMLInputElement | undefined;
  let lastRawVal: number | null = null;
  let shiftAnchorVal: number | null = null;
  let shiftAnchorRaw: number | null = null;
  let singleClickTimer: number | undefined;

  onCleanup(() => {
    window.clearTimeout(singleClickTimer);
  });

  const baseStep = () => props.step ?? 1;
  const digits = () => props.precision ?? (baseStep() < 1 ? 2 : 0);
  const isBidirectional = () => props.min < 0 && props.max > 0;
  const isModified = () => Math.abs(props.value - props.defaultValue) > baseStep() * 0.25;

  const formatVal = (v: number) => {
    const d = digits();
    const fixed = v.toFixed(d);
    const prefix = isBidirectional() && v > 0 ? "+" : "";
    return `${prefix}${fixed}${props.unit ?? ""}`;
  };

  const pct = (v: number) =>
    ((clamp(v, props.min, props.max) - props.min) / (props.max - props.min)) * 100;

  const fillStyle = () => {
    const cur = pct(props.value);
    const def = isBidirectional() ? pct(0) : pct(props.min);
    const left = Math.min(cur, def);
    const width = Math.abs(cur - def);
    return {
      left: `${left}%`,
      width: `${width}%`,
    };
  };

  const centerTickPct = () => (isBidirectional() ? pct(0) : pct(props.defaultValue));

  const handleInput = (e: InputEvent & { currentTarget: HTMLInputElement }) => {
    const raw = Number.parseFloat(e.currentTarget.value);
    if (!Number.isFinite(raw)) return;

    const nativeEv = e as unknown as { shiftKey?: boolean };
    const fineMode = Boolean(nativeEv.shiftKey) || globalShiftKeyHeld || shiftHeld();
    if (dragging() && fineMode) {
      if (shiftAnchorVal === null || shiftAnchorRaw === null) {
        shiftAnchorVal = lastRawVal ?? props.value;
        shiftAnchorRaw = raw;
      }
      const fine = clamp(shiftAnchorVal + (raw - shiftAnchorRaw) * 0.1, props.min, props.max);
      const fineStep = baseStep() * 0.1;
      const quantized = Math.round(fine / fineStep) * fineStep;
      props.onChange(Number(quantized.toFixed(Math.max(digits() + 1, 2))));
    } else {
      shiftAnchorVal = null;
      shiftAnchorRaw = null;
      lastRawVal = raw;
      props.onChange(raw);
    }
  };

  const openInlineEditor = () => {
    if (props.disabled) return;
    setDraftText(props.value.toFixed(digits()));
    setEditing(true);
    queueMicrotask(() => {
      editRef?.focus();
      editRef?.select();
    });
  };

  const handleReadoutClick = () => {
    if (props.disabled) return;
    window.clearTimeout(singleClickTimer);
    singleClickTimer = window.setTimeout(() => {
      openInlineEditor();
    }, 210);
  };

  const commitInlineEdit = () => {
    const parsed = Number.parseFloat(draftText().replace(/[^\d.+-]/g, ""));
    if (Number.isFinite(parsed)) {
      props.onChange(clamp(parsed, props.min, props.max));
      props.onCommit?.();
    }
    setEditing(false);
  };

  const resetValue = () => {
    window.clearTimeout(singleClickTimer);
    if (props.disabled) return;
    setEditing(false);
    props.onChange(props.defaultValue);
    props.onCommit?.();
  };

  return (
    <div
      id={props.id}
      class="kr-slider"
      classList={{
        "is-dragging": dragging(),
        "is-modified": isModified(),
        "is-highlighted": Boolean(props.highlighted),
        "is-disabled": Boolean(props.disabled),
        "is-temp": props.variant === "temp",
        "is-tint": props.variant === "tint",
      }}
    >
      <div class="kr-slider-head">
        <button
          type="button"
          class="kr-slider-label"
          onDblClick={resetValue}
          title="双击复位默认值，Shift + 拖动或方向键进入 0.1× 精调"
          disabled={props.disabled}
        >
          {props.label}
        </button>

        <Show
          when={editing()}
          fallback={
            <button
              type="button"
              class="kr-slider-readout"
              onClick={handleReadoutClick}
              onDblClick={resetValue}
              title="单击直接输入数值，双击复位"
              disabled={props.disabled}
              aria-label={`${props.label}当前值 ${formatVal(props.value)}，单击编辑，双击复位`}
            >
              {formatVal(props.value)}
            </button>
          }
        >
          <input
            ref={editRef}
            type="text"
            inputmode="decimal"
            class="kr-slider-inline-input"
            value={draftText()}
            aria-label={`输入${props.label}数值`}
            onInput={(e) => setDraftText(e.currentTarget.value)}
            onBlur={commitInlineEdit}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.isComposing) {
                e.preventDefault();
                commitInlineEdit();
              } else if (e.key === "Escape") {
                e.preventDefault();
                setEditing(false);
              }
            }}
          />
        </Show>
      </div>

      <div class="kr-slider-track-wrap">
        <div class="kr-slider-track-bg" />
        <Show when={isBidirectional() || props.variant === "temp"}>
          <div class="kr-slider-center-tick" style={{ left: `${centerTickPct()}%` }} />
        </Show>
        <div class="kr-slider-fill" style={fillStyle()} />
        <input
          type="range"
          class="kr-slider-input"
          min={props.min}
          max={props.max}
          step={shiftHeld() || globalShiftKeyHeld ? baseStep() * 0.1 : baseStep()}
          value={props.value}
          disabled={props.disabled}
          aria-label={props.label}
          aria-valuemin={props.min}
          aria-valuemax={props.max}
          aria-valuenow={props.value}
          aria-valuetext={formatVal(props.value)}
          onInput={handleInput}
          onChange={() => props.onCommit?.()}
          onKeyDown={(e) => {
            if (e.key === "Shift") setShiftHeld(true);
            if (e.key === "Backspace" || e.key === "Delete") {
              e.preventDefault();
              resetValue();
            }
          }}
          onKeyUp={(e) => {
            if (e.key === "Shift") setShiftHeld(false);
            if (["ArrowLeft", "ArrowRight", "ArrowUp", "ArrowDown", "Home", "End"].includes(e.key)) {
              props.onCommit?.();
            }
          }}
          onPointerDown={(e) => {
            setDragging(true);
            lastRawVal = props.value;
            globalShiftKeyHeld = e.shiftKey;
            setShiftHeld(e.shiftKey);
            shiftAnchorVal = null;
            shiftAnchorRaw = null;
          }}
          onPointerMove={(e) => {
            globalShiftKeyHeld = e.shiftKey;
            if (shiftHeld() !== e.shiftKey) setShiftHeld(e.shiftKey);
          }}
          onPointerUp={() => {
            setDragging(false);
            shiftAnchorVal = null;
            shiftAnchorRaw = null;
            props.onCommit?.();
          }}
          onDblClick={resetValue}
        />
      </div>
    </div>
  );
}

let globalShiftKeyHeld = false;
if (typeof window !== "undefined") {
  window.addEventListener("keydown", (e) => {
    if (e.key === "Shift") globalShiftKeyHeld = true;
  });
  window.addEventListener("keyup", (e) => {
    if (e.key === "Shift") globalShiftKeyHeld = false;
  });
}
