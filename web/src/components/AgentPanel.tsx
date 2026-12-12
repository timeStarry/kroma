/**
 * Left AI Collaboration Panel (`DESIGN.md` Section 3 · R2 Upgraded)
 * - Global Taste Memory collapsible bar
 * - Reference Image attachment capsule (real server upload when online)
 * - Streaming SSE tool trace + Chinese route badges
 * - Parameter Diff Chips (top 5 + collapse toggle, region mask hover, click cross-panel focus)
 * - NEW: Real-time AI Grading Blend Intensity Slider (0%–150%, 0ms WebGL2, 0 Token!)
 * - Variant Blind-Selection Cards (cover-cropped 2D Canvas blit from single WebGL2 context)
 * - Active Lock Bar (`生效锁定条`) + per-turn `sourcePrompt` retry & error retry
 * - IME composition-safe Enter handling (`!e.isComposing`)
 */
import { createEffect, createSignal, For, Show } from "solid-js";
import {
  resolveAutoCtaLabel,
  type AgentRunMode,
  type CriticReport,
  type QuotaStatus,
  type VariantCandidate,
} from "../api/client";
import {
  formatLockLabel,
  type DiffChip,
  type EditRecipe,
  type LocalOp,
  type RegionKind,
} from "../engine/recipe";
import { GradingSlider } from "./GradingSlider";
import {
  AlertHexIcon,
  CheckCircleIcon,
  ChevronDownIcon,
  CloseIcon,
  GridIcon,
  ImageIcon,
  LockIcon,
  ResetIcon,
  SendIcon,
  SlidersIcon,
  SparkleIcon,
  StopIcon,
} from "./Icons";

export interface AgentToolTraceItem {
  id: string;
  name: string;
  detail: string;
  status: "running" | "done" | "error";
  ms?: number;
}

export interface AgentConflictInfo {
  branchRevisionId: string;
  agentSummary: string;
  agentRecipe: EditRecipe;
  conflictingFields: string[];
}

export interface AgentTurn {
  id: string;
  assetId: string;
  role: "user" | "assistant";
  text: string;
  sourcePrompt?: string;
  mode?: AgentRunMode;
  routeLabel?: string;
  toolSteps?: AgentToolTraceItem[];
  diffChips?: DiffChip[];
  blockedLockedFields?: string[];
  critic?: CriticReport | null;
  variants?: VariantCandidate[];
  conflict?: AgentConflictInfo | null;
  tasteSuggestion?: string | null;
  refThumbUrl?: string | null;
  parentRevisionId?: string | null;
  resultRevisionId?: string | null;
  baseRecipe?: EditRecipe | null;
  committedRecipe?: EditRecipe | null;
  isError?: boolean;
  isQuotaError?: boolean;
  isSafeAbort?: boolean;
}

export interface AgentPanelProps {
  turns: readonly AgentTurn[];
  blendPctByTurnId: Readonly<Record<string, number>>;
  blendableTurnId: string | null;
  tasteSummary: string;
  lockedFields: readonly string[];
  localOps: readonly LocalOp[];
  serverOnline: boolean;
  quota: QuotaStatus | null;
  isRunning: boolean;
  showRunningVisual: boolean;
  activeVariantIndex: number | null;
  multiUpMode: "off" | "2up" | "3up";
  hasActiveAsset: boolean;
  refImage: {
    id: string;
    name: string;
    thumbUrl: string;
    uploading?: boolean;
    assetId?: string;
  } | null;
  onOpenTaste: () => void;
  onQuickSaveTaste: (snippet: string) => void;
  onSubmitPrompt: (prompt: string, mode: AgentRunMode) => void;
  onCancelRun: () => void;
  onAttachRefImage: (file: File) => void;
  onClearRefImage: () => void;
  onUnlockField: (lockKey: string) => void;
  onRetryUnlocked: (blockedKeys: string[], promptText: string, mode: AgentRunMode) => void;
  onBlendTurn: (turnId: string, percent: number) => void;
  onCommitBlend: () => void;
  onHoverDiffChip: (region: RegionKind | null) => void;
  onClickDiffChip: (chip: DiffChip) => void;
  onPreviewVariant: (index: number | null) => void;
  onAdoptVariant: (variant: VariantCandidate) => void;
  onToggleMultiUp: (mode: "off" | "2up" | "3up") => void;
  onResolveConflict: (turnId: string, choice: "keep_mine" | "adopt_ai" | "branch") => void;
  renderVariantThumb: (recipe: EditRecipe, canvas: HTMLCanvasElement) => void;
}

const QUICK_INTENTS: { label: string; prompt: string; mode: AgentRunMode }[] = [
  { label: "一键精修", prompt: "", mode: "auto" },
  { label: "光学纠偏 (0额度)", prompt: "光学自动纠偏", mode: "baseline" },
  { label: "通透杂志感", prompt: "调整为商业杂志通透干净风格，保留高光细节", mode: "auto" },
  { label: "富士胶片", prompt: "富士经典正片胶片风格，干净通透", mode: "auto" },
  { label: "天空压暗", prompt: "天空压暗拉出云层层次，主体保持通透", mode: "auto" },
  { label: "去黄保肤", prompt: "去掉画面泛黄，保持人像肤色自然红润", mode: "auto" },
  { label: "一键 3 方案", prompt: "", mode: "variants" },
];

function VariantThumb2D(props: {
  recipe: EditRecipe;
  renderThumb: (recipe: EditRecipe, canvas: HTMLCanvasElement) => void;
}) {
  let canvasRef: HTMLCanvasElement | undefined;
  createEffect(() => {
    const r = props.recipe;
    if (canvasRef) {
      queueMicrotask(() => {
        if (canvasRef) props.renderThumb(r, canvasRef);
      });
    }
  });
  return <canvas ref={canvasRef} class="kr-variant-thumb-canvas" width={160} height={106} />;
}

export function AgentPanel(props: AgentPanelProps) {
  const [input, setInput] = createSignal("");
  const [mode, setMode] = createSignal<AgentRunMode>("auto");
  const [tasteCollapsed, setTasteCollapsed] = createSignal(false);
  const [expandedChipsTurns, setExpandedChipsTurns] = createSignal<Set<string>>(new Set());
  const [expandedTraceTurns, setExpandedTraceTurns] = createSignal<Set<string>>(new Set());
  let refFileInput: HTMLInputElement | undefined;
  let feedEndRef: HTMLDivElement | undefined;
  let prevTurnsCount = 0;

  // Reset `reference` mode automatically when reference photo is removed
  createEffect(() => {
    if (!props.refImage && mode() === "reference") {
      setMode("auto");
    }
  });

  createEffect(() => {
    const len = props.turns.length;
    if (len > prevTurnsCount) {
      queueMicrotask(() => {
        feedEndRef?.scrollIntoView({ behavior: "smooth", block: "end" });
      });
    }
    prevTurnsCount = len;
  });

  const toggleTurnSet = (
    setter: (fn: (prev: Set<string>) => Set<string>) => void,
    turnId: string,
  ) => {
    setter((prev) => {
      const next = new Set(prev);
      if (next.has(turnId)) next.delete(turnId);
      else next.add(turnId);
      return next;
    });
  };

  const canSubmitComposer = () =>
    props.hasActiveAsset &&
    !props.isRunning &&
    !props.refImage?.uploading &&
    !(mode() === "reference" && !props.refImage);

  const primaryCtaLabel = () =>
    resolveAutoCtaLabel(input(), mode(), Boolean(props.refImage));

  const handleSend = () => {
    if (!canSubmitComposer()) return;
    const text = input().trim();
    const effectiveMode: AgentRunMode = props.refImage && mode() === "auto" ? "reference" : mode();
    props.onSubmitPrompt(text, effectiveMode);
    setInput("");
  };

  return (
    <aside class="kr-panel kr-panel-left" aria-label="AI 暗房调色协作">
      {/* Top Collapsible Global Taste Card */}
      <div class="kr-taste-bar">
        <div class="kr-taste-head">
          <button
            type="button"
            class="kr-taste-toggle"
            aria-expanded={!tasteCollapsed()}
            onClick={() => setTasteCollapsed((v) => !v)}
          >
            <SlidersIcon size={13} />
            <span>审美偏好记忆</span>
            <span class="kr-acc-chevron" classList={{ "is-open": !tasteCollapsed() }}>
              <ChevronDownIcon size={12} />
            </span>
          </button>
          <button type="button" class="kr-mini-btn" onClick={props.onOpenTaste}>
            编辑
          </button>
        </div>
        <Show when={!tasteCollapsed()}>
          <p class="kr-taste-summary">
            {props.tasteSummary || "未配置长期审美偏好，点击「编辑」写入项目或全局调色倾向。"}
          </p>
        </Show>
      </div>

      {/* Scrollable Agent Conversation & Trace Feed */}
      <div class="kr-agent-feed">
        <Show
          when={props.turns.length > 0}
          fallback={
            <div class="kr-agent-empty">
              <SparkleIcon size={18} />
              <div class="kr-agent-empty-title">暗房调色 Agent 就绪</div>
              <p class="kr-agent-empty-desc">
                无需输入提示词即可一键自动精修，也支持语义区域精修、参考图迁移与 3 方案盲选。全部参数透明可逆。
              </p>
              <Show when={props.hasActiveAsset}>
                <div class="kr-quickstart-deck">
                  <button
                    type="button"
                    class="kr-primary-btn kr-btn-full"
                    disabled={props.isRunning}
                    onClick={() => props.onSubmitPrompt("", "auto")}
                  >
                    <SparkleIcon size={14} />
                    <span>AI 一键自动精修</span>
                  </button>
                  <div class="kr-quickstart-row">
                    <button
                      type="button"
                      class="kr-control-btn"
                      disabled={props.isRunning}
                      onClick={() => props.onSubmitPrompt("光学自动纠偏", "baseline")}
                      title="仅使用确定性光学分析平衡曝光、白平衡与高 ISO 降噪，不消耗云端额度"
                    >
                      <span>光学自动纠偏 · 0 额度</span>
                    </button>
                    <button
                      type="button"
                      class="kr-control-btn"
                      disabled={props.isRunning}
                      onClick={() => props.onSubmitPrompt("", "variants")}
                    >
                      <span>一键出 3 方案</span>
                    </button>
                  </div>
                </div>
              </Show>
            </div>
          }
        >
          <For each={props.turns}>
            {(turn) => (
              <div
                class="kr-turn"
                classList={{
                  "is-user": turn.role === "user",
                  "is-assistant": turn.role === "assistant",
                  "is-error": Boolean(turn.isError),
                }}
              >
                <Show when={turn.role === "user"}>
                  <div class="kr-user-bubble">
                    <Show when={turn.refThumbUrl}>
                      <div class="kr-turn-ref-pill">
                        <img src={turn.refThumbUrl!} alt="参考图" class="kr-turn-ref-thumb" />
                        <span>已挂载参考图</span>
                      </div>
                    </Show>
                    <div>{turn.text}</div>
                  </div>
                </Show>

                <Show when={turn.role === "assistant"}>
                  <div class="kr-assistant-card">
                    {/* Header: Route Badge + Critic Pill */}
                    <div class="kr-assistant-head">
                      <span class="kr-route-badge">{turn.routeLabel ?? "暗房引擎"}</span>
                      <Show when={turn.critic && Number.isFinite(turn.critic.score)}>
                        <span
                          class="kr-mini-critic kr-num"
                          classList={{
                            "is-pass": turn.critic!.verdict === "PASS",
                            "is-warn": turn.critic!.verdict === "WARN",
                            "is-fail": turn.critic!.verdict === "FAIL",
                          }}
                        >
                          <Show
                            when={turn.critic!.verdict === "PASS"}
                            fallback={<AlertHexIcon size={12} />}
                          >
                            <CheckCircleIcon size={12} />
                          </Show>
                          <span>
                            {Math.round(turn.critic!.score)} · {turn.critic!.verdict}
                          </span>
                        </span>
                      </Show>
                    </div>

                    {/* Streaming Tool Trace */}
                    <Show when={turn.toolSteps && turn.toolSteps.length > 0}>
                      <div class="kr-trace-box">
                        <button
                          type="button"
                          class="kr-trace-toggle"
                          aria-expanded={expandedTraceTurns().has(turn.id)}
                          onClick={() => toggleTurnSet(setExpandedTraceTurns, turn.id)}
                        >
                          <span>执行轨迹 ({turn.toolSteps!.length} 步)</span>
                          <ChevronDownIcon size={12} />
                        </button>
                        <Show when={expandedTraceTurns().has(turn.id)}>
                          <ul class="kr-trace-list">
                            <For each={turn.toolSteps}>
                              {(step) => (
                                <li class="kr-trace-item">
                                  <span class="kr-trace-name">{step.name}</span>
                                  <span class="kr-trace-detail">{step.detail}</span>
                                  <Show when={step.ms !== undefined}>
                                    <span class="kr-num kr-muted">{step.ms}ms</span>
                                  </Show>
                                </li>
                              )}
                            </For>
                          </ul>
                        </Show>
                      </div>
                    </Show>

                    <p class="kr-assistant-text">{turn.text}</p>

                    <Show when={turn.isQuotaError}>
                      <div class="kr-quota-error-hint">
                        月度额度已用尽（HTTP 402）。您仍可零额度使用单维规则指令（Tier 0a）或右侧全部实时 WebGL2 手调控件。
                      </div>
                    </Show>

                    {/* Retry Action on Failed / Safe-Aborted Turns */}
                    <Show
                      when={
                        (turn.isError || turn.isSafeAbort) &&
                        !turn.isQuotaError &&
                        turn.sourcePrompt !== undefined
                      }
                    >
                      <div class="kr-retry-row">
                        <button
                          type="button"
                          class="kr-control-btn kr-btn-sm"
                          disabled={props.isRunning}
                          onClick={() =>
                            props.onSubmitPrompt(turn.sourcePrompt!, turn.mode ?? "auto")
                          }
                        >
                          <ResetIcon size={12} />
                          <span>重新执行此指令</span>
                        </button>
                      </div>
                    </Show>

                    {/* Blocked Locked Modules Notice */}
                    <Show when={turn.blockedLockedFields && turn.blockedLockedFields.length > 0}>
                      <div class="kr-blocked-lock-notice">
                        <div class="kr-blocked-lock-line">
                          <LockIcon size={12} />
                          <span>
                            已保留锁定模块：
                            {turn
                              .blockedLockedFields!.map((k) => formatLockLabel(k, props.localOps))
                              .join("、")}
                          </span>
                        </div>
                        <button
                          type="button"
                          class="kr-mini-btn"
                          disabled={props.isRunning}
                          onClick={() =>
                            props.onRetryUnlocked(
                              turn.blockedLockedFields!,
                              turn.sourcePrompt ?? "重新调整当前画面",
                              turn.mode ?? "auto",
                            )
                          }
                        >
                          解锁并重试
                        </button>
                      </div>
                    </Show>

                    {/* Real-time AI Grading Blend Intensity Slider (strictly bound to latest committed turn of active asset; external signal map prevents DOM remount & scroll jump!) */}
                    <Show
                      when={
                        turn.id === props.blendableTurnId &&
                        turn.baseRecipe &&
                        turn.committedRecipe
                      }
                    >
                      <div class="kr-blend-box">
                        <GradingSlider
                          label="AI 调色混合强度"
                          value={props.blendPctByTurnId[turn.id] ?? 100}
                          defaultValue={100}
                          min={0}
                          max={150}
                          step={1}
                          unit="%"
                          disabled={props.isRunning}
                          onChange={(pct) => props.onBlendTurn(turn.id, pct)}
                          onCommit={props.onCommitBlend}
                        />
                      </div>
                    </Show>

                    {/* Parameter Diff Chips (Top 5 default + collapse) */}
                    <Show when={turn.diffChips && turn.diffChips.length > 0}>
                      {(() => {
                        const allChips = () => turn.diffChips ?? [];
                        const expanded = () => expandedChipsTurns().has(turn.id);
                        const visible = () => (expanded() ? allChips() : allChips().slice(0, 5));
                        const hiddenCount = () => Math.max(0, allChips().length - 5);

                        return (
                          <div class="kr-diff-chips">
                            <For each={visible()}>
                              {(chip) => (
                                <button
                                  type="button"
                                  class="kr-diff-chip"
                                  classList={{ "is-region": Boolean(chip.region) }}
                                  title={`${chip.beforeText} → ${chip.afterText}（点击定位右侧滑块）`}
                                  onMouseEnter={() => {
                                    if (chip.region) props.onHoverDiffChip(chip.region);
                                  }}
                                  onMouseLeave={() => props.onHoverDiffChip(null)}
                                  onClick={() => props.onClickDiffChip(chip)}
                                >
                                  <span class="kr-diff-chip-label">{chip.label}</span>
                                </button>
                              )}
                            </For>

                            <Show when={hiddenCount() > 0}>
                              <button
                                type="button"
                                class="kr-diff-chip is-more"
                                onClick={() => toggleTurnSet(setExpandedChipsTurns, turn.id)}
                              >
                                {expanded() ? "收起参数" : `+${hiddenCount()} 项参数`}
                              </button>
                            </Show>
                          </div>
                        );
                      })()}
                    </Show>

                    {/* Variant Blind-Selection Stack */}
                    <Show when={turn.variants && turn.variants.length > 0}>
                      <div class="kr-variants-block">
                        <div class="kr-variants-bar">
                          <span class="kr-muted">按 1/2/3 瞬切预览（0 原片）</span>
                          <div class="kr-btn-group">
                            <button
                              type="button"
                              class="kr-mini-btn"
                              classList={{ "is-active": props.multiUpMode === "2up" }}
                              onClick={() =>
                                props.onToggleMultiUp(props.multiUpMode === "2up" ? "off" : "2up")
                              }
                            >
                              <GridIcon size={12} />
                              <span>2-Up</span>
                            </button>
                            <button
                              type="button"
                              class="kr-mini-btn"
                              classList={{ "is-active": props.multiUpMode === "3up" }}
                              onClick={() =>
                                props.onToggleMultiUp(props.multiUpMode === "3up" ? "off" : "3up")
                              }
                            >
                              <span>3-Up</span>
                            </button>
                          </div>
                        </div>

                        <div class="kr-variant-stack">
                          <For each={turn.variants}>
                            {(variant, vIdx) => {
                              const isPreviewing = () => props.activeVariantIndex === vIdx();
                              return (
                                <div
                                  class="kr-variant-card"
                                  classList={{ "is-previewing": isPreviewing() }}
                                >
                                  <button
                                    type="button"
                                    class="kr-variant-preview-btn"
                                    onClick={() =>
                                      props.onPreviewVariant(isPreviewing() ? null : vIdx())
                                    }
                                    aria-pressed={isPreviewing()}
                                  >
                                    <div class="kr-variant-thumb-wrap">
                                      <VariantThumb2D
                                        recipe={variant.recipe}
                                        renderThumb={props.renderVariantThumb}
                                      />
                                      <span class="kr-variant-key kr-num">{vIdx() + 1}</span>
                                    </div>
                                    <div class="kr-variant-info">
                                      <div class="kr-variant-title">{variant.label}</div>
                                      <div class="kr-variant-hint">{variant.style_hint}</div>
                                      <div class="kr-variant-meta kr-num">
                                        <Show when={variant.critic && Number.isFinite(variant.critic.score)}>
                                          <span>Critic {Math.round(variant.critic!.score)}</span>
                                        </Show>
                                        <Show when={isPreviewing()}>
                                          <span class="kr-variant-live-tag">预览中</span>
                                        </Show>
                                      </div>
                                    </div>
                                  </button>
                                  <div class="kr-variant-actions">
                                    <button
                                      type="button"
                                      class="kr-primary-btn kr-btn-sm kr-btn-full"
                                      onClick={() => props.onAdoptVariant(variant)}
                                    >
                                      采用并提交分支
                                    </button>
                                  </div>
                                </div>
                              );
                            }}
                          </For>
                        </div>
                      </div>
                    </Show>

                    {/* Concurrent Edit Conflict Resolution */}
                    <Show when={turn.conflict}>
                      {(cf) => (
                        <div class="kr-conflict-card">
                          <div class="kr-conflict-title">检测到并发手调冲突</div>
                          <p class="kr-conflict-desc">
                            冲突字段：{cf().conflictingFields.join("、")}
                          </p>
                          <div class="kr-conflict-actions">
                            <button
                              type="button"
                              class="kr-control-btn"
                              onClick={() => props.onResolveConflict(turn.id, "keep_mine")}
                            >
                              保留我的手调
                            </button>
                            <button
                              type="button"
                              class="kr-primary-btn kr-btn-sm"
                              onClick={() => props.onResolveConflict(turn.id, "adopt_ai")}
                            >
                              采纳 AI 方案
                            </button>
                            <button
                              type="button"
                              class="kr-ghost-btn"
                              onClick={() => props.onResolveConflict(turn.id, "branch")}
                            >
                              保留平行分支
                            </button>
                          </div>
                        </div>
                      )}
                    </Show>

                    {/* Explicit User-Confirmed Taste Memory Capsule */}
                    <Show when={turn.tasteSuggestion}>
                      {(sug) => (
                        <div class="kr-taste-suggest">
                          <span class="kr-truncate">记住偏好：{sug()}</span>
                          <button
                            type="button"
                            class="kr-mini-btn"
                            onClick={() => props.onQuickSaveTaste(sug())}
                          >
                            写入偏好卡
                          </button>
                        </div>
                      )}
                    </Show>
                  </div>
                </Show>
              </div>
            )}
          </For>
        </Show>

        <Show when={props.showRunningVisual}>
          <div class="kr-running-indicator">
            <span class="kr-pulse-dot" />
            <span>正在沙箱渲染并校验 Critic 物理门禁…</span>
          </div>
        </Show>

        <div ref={feedEndRef} />
      </div>

      {/* Bottom Composer Dock */}
      <div class="kr-composer-dock">
        {/* Pinned Active Lock Bar directly above input */}
        <Show when={props.lockedFields.length > 0}>
          <div class="kr-lock-bar" role="region" aria-label="生效锁定条">
            <div class="kr-lock-bar-title">
              <LockIcon size={12} />
              <span>防 AI 覆写已锁定</span>
            </div>
            <div class="kr-lock-bar-chips">
              <For each={props.lockedFields}>
                {(key) => (
                  <button
                    type="button"
                    class="kr-lock-chip"
                    title="点击当场解除该模块防 AI 覆写锁"
                    onClick={() => props.onUnlockField(key)}
                  >
                    <span>{formatLockLabel(key, props.localOps)}</span>
                    <CloseIcon size={11} />
                  </button>
                )}
              </For>
            </div>
          </div>
        </Show>

        {/* Attached Reference Image Capsule */}
        <Show when={props.refImage}>
          {(refImg) => (
            <div class="kr-ref-capsule">
              <img src={refImg().thumbUrl} alt="参考风格图" class="kr-ref-thumb" />
              <div class="kr-ref-meta">
                <span class="kr-ref-label">
                  {refImg().uploading ? "正在上传参考图…" : "参考风格图（按住 R 对比）"}
                </span>
                <span class="kr-truncate kr-muted">{refImg().name}</span>
              </div>
              <button
                type="button"
                class="kr-icon-btn kr-icon-btn-xs"
                onClick={() => {
                  if (mode() === "reference") setMode("auto");
                  props.onClearRefImage();
                }}
                aria-label="移除参考图"
              >
                <CloseIcon size={13} />
              </button>
            </div>
          )}
        </Show>

        {/* Quick Intent Capsules */}
        <div class="kr-quick-intents">
          <For each={QUICK_INTENTS}>
            {(item) => (
              <button
                type="button"
                class="kr-intent-pill"
                disabled={props.isRunning || !props.hasActiveAsset}
                onClick={() => props.onSubmitPrompt(item.prompt, item.mode)}
              >
                {item.label}
              </button>
            )}
          </For>
        </div>

        {/* Input Card */}
        <div class="kr-composer-box">
          <textarea
            class="kr-composer-input"
            rows={2}
            disabled={!props.hasActiveAsset}
            placeholder={
              props.hasActiveAsset
                ? "可直接点「一键精修」免输入自动调色，或输入具体要求（如：天空压暗、去黄保肤、电影质感）…"
                : "请先导入照片或点击中央样片开始调色…"
            }
            value={input()}
            onInput={(e) => setInput(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
                e.preventDefault();
                handleSend();
              }
            }}
          />

          <div class="kr-composer-bar">
            <div class="kr-composer-left">
              <input
                ref={refFileInput}
                type="file"
                accept="image/jpeg,image/png,image/webp"
                class="kr-sr-only"
                onChange={(e) => {
                  const f = e.currentTarget.files?.[0];
                  if (f) {
                    props.onAttachRefImage(f);
                    setMode("reference");
                    e.currentTarget.value = "";
                  }
                }}
              />
              <button
                type="button"
                class="kr-icon-btn"
                classList={{ "is-active": Boolean(props.refImage) }}
                disabled={!props.hasActiveAsset || props.isRunning}
                title="挂载参考风格图（自动上传并切换至参考迁移模式）"
                aria-label="挂载参考风格图"
                onClick={() => refFileInput?.click()}
              >
                <ImageIcon size={15} />
              </button>

              <div class="kr-segmented kr-segmented-xs" role="group" aria-label="运行模式">
                {(
                  [
                    ["auto", "自动"],
                    ["variants", "3 方案"],
                    ["reference", "参考"],
                  ] as const
                ).map(([m, lbl]) => (
                  <button
                    type="button"
                    class="kr-seg-btn"
                    classList={{ "is-active": mode() === m }}
                    disabled={props.isRunning}
                    onClick={() => setMode(m)}
                  >
                    {lbl}
                  </button>
                ))}
              </div>
            </div>

            <Show
              when={props.isRunning}
              fallback={
                <button
                  type="button"
                  class="kr-primary-btn kr-btn-sm"
                  disabled={!canSubmitComposer()}
                  onClick={handleSend}
                >
                  <Show
                    when={input().trim().length > 0}
                    fallback={<SparkleIcon size={13} />}
                  >
                    <SendIcon size={13} />
                  </Show>
                  <span>{primaryCtaLabel()}</span>
                </button>
              }
            >
              <button
                type="button"
                class="kr-danger-btn kr-btn-sm"
                onClick={props.onCancelRun}
                title="停止当前 Agent 运行 (Esc)"
              >
                <StopIcon size={12} />
                <span>停止 (Esc)</span>
              </button>
            </Show>
          </div>
          <div class="kr-composer-cost-hint">
            <Show
              when={props.serverOnline}
              fallback={<span>本地暗房模式：规则直通 Tier 0a 与全部 WebGL2 控件均消耗 0 额度</span>}
            >
              <span>单维规则 Tier 0a 消耗 0 额度 · 视觉精修 / 多方案 / 参考迁移按次计费</span>
              <Show when={props.quota}>
                {(q) => (
                  <span class="kr-num">
                    余 {new Intl.NumberFormat("en-US").format(q().remaining_quota_units)}
                  </span>
                )}
              </Show>
            </Show>
          </div>
        </div>
      </div>
    </aside>
  );
}
