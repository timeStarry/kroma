/**
 * Global / Project Aesthetic Taste Memory Dialog (`<dialog>` + `showModal()`, `closedby="any"`)
 * Strictly user-confirmed writes to `PUT /api/v1/taste` (<= 600 chars), never auto-poisoned by LLM.
 */
import { createEffect, createSignal, onCleanup, onMount } from "solid-js";
import { CloseIcon } from "./Icons";

export interface TasteDialogProps {
  open: boolean;
  initialContent: string;
  scope: "tenant" | "project";
  onClose: () => void;
  onSave: (content: string, scope: "tenant" | "project") => void;
}

const MAX_CHARS = 600;

const PRESET_SNIPPETS = [
  "保留肤色真实通透，绝不过度磨皮或泛黄",
  "暗部保留 5% 细节，避免死黑断层",
  "偏好克制胶片低饱和与柔和暖高光",
  "建筑与静物保持中性冷灰，突出几何反差",
];

export function TasteDialog(props: TasteDialogProps) {
  const [content, setContent] = createSignal(props.initialContent);
  const [scope, setScope] = createSignal<"tenant" | "project">(props.scope);
  let dialogRef: HTMLDialogElement | undefined;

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
      setContent(props.initialContent);
      setScope(props.scope);
      el.showModal();
    } else if (!props.open && el.open) {
      el.close();
    }
  });

  const appendSnippet = (s: string) => {
    const cur = content().trim();
    if (cur.includes(s)) return;
    const next = cur ? `${cur}；${s}` : s;
    setContent(next.slice(0, MAX_CHARS));
  };

  return (
    <dialog
      ref={dialogRef}
      class="kr-dialog"
      aria-labelledby="kr-taste-title"
      onClose={() => {
        if (props.open) props.onClose();
      }}
      {...({ closedby: "any" } as Record<string, string>)}
    >
      <form
        class="kr-dialog-form"
        onSubmit={(e) => {
          e.preventDefault();
          props.onSave(content().trim().slice(0, MAX_CHARS), scope());
          props.onClose();
        }}
      >
        <div class="kr-dialog-head">
          <div>
            <h2 id="kr-taste-title" class="kr-dialog-title">
              审美偏好记忆卡
            </h2>
            <p class="kr-dialog-sub">
              自动注入每次 Agent 预诊断上下文，仅支持人工显式编辑
            </p>
          </div>
          <button type="button" class="kr-icon-btn" onClick={props.onClose} aria-label="关闭弹窗">
            <CloseIcon size={16} />
          </button>
        </div>

        <div class="kr-dialog-body">
          <div class="kr-field-block">
            <span class="kr-field-label">生效范围</span>
            <div class="kr-segmented" role="radiogroup" aria-label="偏好生效范围">
              <button
                type="button"
                role="radio"
                aria-checked={scope() === "project"}
                class="kr-seg-btn"
                classList={{ "is-active": scope() === "project" }}
                onClick={() => setScope("project")}
              >
                当前项目
              </button>
              <button
                type="button"
                role="radio"
                aria-checked={scope() === "tenant"}
                class="kr-seg-btn"
                classList={{ "is-active": scope() === "tenant" }}
                onClick={() => setScope("tenant")}
              >
                全局默认
              </button>
            </div>
          </div>

          <div class="kr-field-block">
            <div class="kr-field-label-row">
              <label for="kr-taste-textarea" class="kr-field-label">
                偏好描述
              </label>
              <span class="kr-num kr-muted">
                {content().length} / {MAX_CHARS}
              </span>
            </div>
            <textarea
              id="kr-taste-textarea"
              class="kr-textarea"
              rows={4}
              maxLength={MAX_CHARS}
              placeholder="例如：偏好柯达胶片柔和暖高光，人像肤色保持净透不发黄，天空不过度压暗…"
              value={content()}
              onInput={(e) => setContent(e.currentTarget.value)}
            />
          </div>

          <div class="kr-field-block">
            <span class="kr-field-label">快捷注入条目</span>
            <div class="kr-pill-wrap">
              {PRESET_SNIPPETS.map((s) => (
                <button type="button" class="kr-chip-btn" onClick={() => appendSnippet(s)}>
                  + {s}
                </button>
              ))}
            </div>
          </div>
        </div>

        <div class="kr-dialog-foot">
          <button type="button" class="kr-ghost-btn" onClick={() => setContent("")}>
            清空
          </button>
          <div class="kr-dialog-foot-right">
            <button type="button" class="kr-control-btn" onClick={props.onClose}>
              取消
            </button>
            <button type="submit" class="kr-primary-btn">
              保存审美偏好
            </button>
          </div>
        </div>
      </form>
    </dialog>
  );
}
