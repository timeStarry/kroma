/**
 * Global / Project Aesthetic Taste Memory Dialog (`<dialog>` + `showModal()`, `closedby="any"`)
 * - Separates inherited tenant preference display from editable project/tenant target
 * - Awaits `onSave` before closing and surfaces errors inline inside the dialog
 */
import { createEffect, createSignal, onCleanup, onMount, Show } from "solid-js";
import { CloseIcon } from "./Icons";

export interface TasteDialogProps {
  open: boolean;
  tenantContent: string;
  projectContent: string;
  scope: "tenant" | "project";
  onClose: () => void;
  onSave: (content: string, scope: "tenant" | "project") => Promise<void>;
}

const MAX_CHARS = 600;

const PRESET_SNIPPETS = [
  "保留肤色真实通透，绝不过度磨皮或泛黄",
  "暗部保留 5% 细节，避免死黑断层",
  "偏好克制胶片低饱和与柔和暖高光",
  "建筑与静物保持中性冷灰，突出几何反差",
];

export function TasteDialog(props: TasteDialogProps) {
  const [scope, setScope] = createSignal<"tenant" | "project">(props.scope);
  const [tenantDraft, setTenantDraft] = createSignal(props.tenantContent);
  const [projectDraft, setProjectDraft] = createSignal(props.projectContent);
  const [saving, setSaving] = createSignal(false);
  const [errorMsg, setErrorMsg] = createSignal<string | null>(null);
  let dialogRef: HTMLDialogElement | undefined;

  const activeDraft = () => (scope() === "tenant" ? tenantDraft() : projectDraft());
  const setActiveDraft = (val: string) => {
    if (scope() === "tenant") setTenantDraft(val);
    else setProjectDraft(val);
  };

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
      if (!saving() && downOnBackdrop && isOutside(ev)) el.close();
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
      setScope(props.scope);
      setTenantDraft(props.tenantContent);
      setProjectDraft(props.projectContent);
      setErrorMsg(null);
      el.showModal();
    } else if (!props.open && el.open) {
      el.close();
    }
  });

  const appendSnippet = (s: string) => {
    const cur = activeDraft().trim();
    if (cur.includes(s)) return;
    const next = cur ? `${cur}；${s}` : s;
    setActiveDraft(next.slice(0, MAX_CHARS));
  };

  const handleSubmit = async (e: SubmitEvent) => {
    e.preventDefault();
    if (saving()) return;
    setSaving(true);
    setErrorMsg(null);
    try {
      await props.onSave(activeDraft().trim().slice(0, MAX_CHARS), scope());
      props.onClose();
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : "保存审美偏好失败，请稍后重试");
    } finally {
      setSaving(false);
    }
  };

  return (
    <dialog
      ref={dialogRef}
      class="kr-dialog"
      aria-labelledby="kr-taste-title"
      onCancel={(e) => {
        if (saving()) e.preventDefault();
      }}
      onClose={() => {
        if (props.open) props.onClose();
      }}
      {...({ closedby: "any" } as Record<string, string>)}
    >
      <form class="kr-dialog-form" onSubmit={(e) => void handleSubmit(e)}>
        <div class="kr-dialog-head">
          <div>
            <h2 id="kr-taste-title" class="kr-dialog-title">
              审美偏好记忆卡
            </h2>
            <p class="kr-dialog-sub">
              自动注入每次 Agent 预诊断上下文，仅支持人工显式编辑
            </p>
          </div>
          <button
            type="button"
            class="kr-icon-btn"
            disabled={saving()}
            onClick={props.onClose}
            aria-label="关闭弹窗"
          >
            <CloseIcon size={16} />
          </button>
        </div>

        <div class="kr-dialog-body">
          <Show when={errorMsg()}>
            {(msg) => (
              <div class="kr-dialog-error" role="alert">
                {msg()}
              </div>
            )}
          </Show>

          <div class="kr-field-block">
            <span class="kr-field-label">编辑目标范围</span>
            <div class="kr-segmented" role="radiogroup" aria-label="偏好生效范围">
              <button
                type="button"
                role="radio"
                aria-checked={scope() === "project"}
                class="kr-seg-btn"
                classList={{ "is-active": scope() === "project" }}
                disabled={saving()}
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
                disabled={saving()}
                onClick={() => setScope("tenant")}
              >
                全局默认
              </button>
            </div>
          </div>

          <Show when={scope() === "project" && tenantDraft().trim().length > 0}>
            <div class="kr-info-box">
              <div class="kr-info-title">继承自全局默认（只读参考）</div>
              <p class="kr-info-line">{tenantDraft().trim()}</p>
            </div>
          </Show>

          <div class="kr-field-block">
            <div class="kr-field-label-row">
              <label for="kr-taste-textarea" class="kr-field-label">
                {scope() === "project" ? "当前项目专属偏好" : "全局默认偏好"}
              </label>
              <span class="kr-num kr-muted">
                {activeDraft().length} / {MAX_CHARS}
              </span>
            </div>
            <textarea
              id="kr-taste-textarea"
              class="kr-textarea"
              rows={4}
              maxLength={MAX_CHARS}
              disabled={saving()}
              placeholder={
                scope() === "project"
                  ? "填写仅作用于当前项目的补充偏好（留空则直接继承全局默认）…"
                  : "例如：偏好柯达胶片柔和暖高光，人像肤色保持净透不发黄，天空不过度压暗…"
              }
              value={activeDraft()}
              onInput={(e) => setActiveDraft(e.currentTarget.value)}
            />
          </div>

          <div class="kr-field-block">
            <span class="kr-field-label">快捷注入条目</span>
            <div class="kr-pill-wrap">
              {PRESET_SNIPPETS.map((s) => (
                <button
                  type="button"
                  class="kr-chip-btn"
                  disabled={saving()}
                  onClick={() => appendSnippet(s)}
                >
                  + {s}
                </button>
              ))}
            </div>
          </div>
        </div>

        <div class="kr-dialog-foot">
          <button
            type="button"
            class="kr-ghost-btn"
            disabled={saving()}
            onClick={() => setActiveDraft("")}
          >
            清空当前范围
          </button>
          <div class="kr-dialog-foot-right">
            <button
              type="button"
              class="kr-control-btn"
              disabled={saving()}
              onClick={props.onClose}
            >
              取消
            </button>
            <button type="submit" class="kr-primary-btn" disabled={saving()}>
              {saving() ? "正在保存…" : "保存审美偏好"}
            </button>
          </div>
        </div>
      </form>
    </dialog>
  );
}
