/**
 * Production Darkroom Password Login Dialog (`<dialog>` + `showModal()`)
 * Strictly zero-chroma achromatic darkroom styling using `--kr-*` tokens only.
 */
import { createEffect, createSignal, Show } from "solid-js";
import { CloseIcon, KromaLogoIcon } from "./Icons";

export interface LoginDialogProps {
  open: boolean;
  initialError?: string | null;
  onClose: () => void;
  onLogin: (email: string, password: string) => Promise<void>;
}

export function LoginDialog(props: LoginDialogProps) {
  const [email, setEmail] = createSignal("");
  const [password, setPassword] = createSignal("");
  const [submitting, setSubmitting] = createSignal(false);
  const [errorMsg, setErrorMsg] = createSignal<string | null>(null);
  let dialogRef: HTMLDialogElement | undefined;
  let emailInputRef: HTMLInputElement | undefined;

  createEffect(() => {
    const el = dialogRef;
    if (!el) return;
    if (props.open && !el.open) {
      setErrorMsg(props.initialError ?? null);
      el.showModal();
      queueMicrotask(() => emailInputRef?.focus());
    } else if (!props.open && el.open) {
      el.close();
    }
  });

  const handleSubmit = async (e: SubmitEvent) => {
    e.preventDefault();
    const trimmedEmail = email().trim();
    if (!trimmedEmail || !password()) {
      setErrorMsg("请输入账号邮箱与密码");
      return;
    }
    setSubmitting(true);
    setErrorMsg(null);
    try {
      await props.onLogin(trimmedEmail, password());
      setPassword("");
    } catch (err) {
      setErrorMsg(err instanceof Error ? err.message : "登录失败，请检查账号或密码");
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <dialog
      ref={dialogRef}
      class="kr-dialog kr-dialog-sm"
      aria-labelledby="kr-login-title"
      onCancel={(e) => {
        if (submitting()) e.preventDefault();
      }}
      onClose={() => {
        if (props.open) props.onClose();
      }}
    >
      <form class="kr-dialog-form" onSubmit={(e) => void handleSubmit(e)}>
        <div class="kr-dialog-head">
          <div class="kr-login-brand-row">
            <KromaLogoIcon size={18} />
            <div>
              <h2 id="kr-login-title" class="kr-dialog-title">
                登录 Kroma 暗房工作台
              </h2>
              <p class="kr-dialog-sub">服务端已启用生产认证，请使用账号密码登录云端工作区</p>
            </div>
          </div>
          <button
            type="button"
            class="kr-icon-btn"
            disabled={submitting()}
            onClick={props.onClose}
            aria-label="暂不登录，进入本地预览"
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
            <label for="kr-login-email" class="kr-field-label">
              账号邮箱
            </label>
            <input
              ref={emailInputRef}
              id="kr-login-email"
              type="email"
              autocomplete="username"
              required
              class="kr-input"
              placeholder="name@studio.com"
              disabled={submitting()}
              value={email()}
              onInput={(e) => setEmail(e.currentTarget.value)}
            />
          </div>

          <div class="kr-field-block">
            <label for="kr-login-password" class="kr-field-label">
              密码
            </label>
            <input
              id="kr-login-password"
              type="password"
              autocomplete="current-password"
              required
              class="kr-input"
              placeholder="输入登录密码"
              disabled={submitting()}
              value={password()}
              onInput={(e) => setPassword(e.currentTarget.value)}
            />
          </div>
        </div>

        <div class="kr-dialog-foot">
          <button
            type="button"
            class="kr-ghost-btn"
            disabled={submitting()}
            onClick={props.onClose}
          >
            仅使用本地 WebGL2
          </button>
          <div class="kr-dialog-foot-right">
            <button type="submit" class="kr-primary-btn" disabled={submitting()}>
              <span>{submitting() ? "正在验证…" : "登录工作区"}</span>
            </button>
          </div>
        </div>
      </form>
    </dialog>
  );
}
