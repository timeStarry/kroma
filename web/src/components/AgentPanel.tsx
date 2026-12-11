/**
 * Left AI Collaboration Panel (`DESIGN.md` Section 3)
 * - Global Taste Memory collapsible bar
 * - Reference Image attachment capsule
 * - Streaming SSE tool trace
 * - Parameter Diff Chips (top 5 + collapse toggle, region mask hover fade-in, old -> new tooltip, click cross-panel pulse)
 * - Variant Blind-Selection Cards (thumbnails blitted onto 2D canvas from the single WebGL2 context)
 * - Active Lock Bar (`生效锁定条`) pinned directly above composer with instant `×` unlock
 * - Running state `停止 (Esc)` with 250ms delayed Tier 0 loading guard
 */
import { createEffect, createSignal, For, Show } from "solid-js";
import type { AgentRunMode, CriticReport, VariantCandidate } from "../api/client";
import {
  formatLockLabel,
  type DiffChip,
  type EditRecipe,
  type LocalOp,
  type RegionKind,
} from "../engine/recipe";
import {
  AlertHexIcon,
  CheckCircleIcon,
  ChevronDownIcon,
  CloseIcon,
  GridIcon,
  ImageIcon,
  LockIcon,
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
  agentSummary: string;
  agentRecipe: EditRecipe;
  conflictingFields: string[];
}

export interface AgentTurn {
  id: string;
  role: "user" | "assistant";
  text: string;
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
  isError?: boolean;
  isSafeAbort?: boolean;
}

export interface AgentPanelProps {
  turns: readonly AgentTurn[];
  tasteSummary: string;
  lockedFields: readonly string[];
  localOps: readonly LocalOp[];
  isRunning: boolean;
  showRunningVisual: boolean; // delayed 250ms for Tier 0 anti-flash
  activeVariantIndex: number | null; // 0, 1, 2 or null
  multiUpMode: "off" | "2up" | "3up";
  hasActiveAsset: boolean;
  refImage: { name: string; thumbUrl: string; file?: File } | null;
  onOpenTaste: () => void;
  onQuickSaveTaste: (snippet: string) => void;
  onSubmitPrompt: (prompt: string, mode: AgentRunMode) => void;
  onCancelRun: () => void;
  onAttachRefImage: (file: File) => void;
  onClearRefImage: () => void;
  onUnlockField: (lockKey: string) => void;
  onRetryUnlocked: (blockedKeys: string[], promptText: string) => void;
  onHoverDiffChip: (region: RegionKind | null) => void;
  onClickDiffChip: (chip: DiffChip) => void;
  onPreviewVariant: (index: number | null) => void;
  onAdoptVariant: (variant: VariantCandidate) => void;
  onToggleMultiUp: (mode: "off" | "2up" | "3up") => void;
  onResolveConflict: (turnId: string, choice: "keep_mine" | "adopt_ai" | "branch") => void;
  renderVariantThumb: (recipe: EditRecipe, canvas: HTMLCanvasElement) => void;
}

const QUICK_INTENTS: { label: string; prompt: string; mode: AgentRunMode }[] = [
  { label: "通透杂志感", prompt: "调整为商业杂志通透干净风格，保留高光细节", mode: "auto" },
  { label: "富士胶片", prompt: "富士经典正片胶片风格，适度颗粒", mode: "auto" },
  { label: "天空压暗", prompt: "天空压暗拉出云层层次，主体保持通透", mode: "auto" },
  { label: "去黄保肤", prompt: "去掉画面泛黄，保持人像肤色自然红润", mode: "auto" },
  { label: "生成 3 方案", prompt: "根据当前画面生成 3 套不同情绪的调色方案", mode: "variants" },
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

  createEffect(() => {
    void props.turns.length;
    queueMicrotask(() => {
      feedEndRef?.scrollIntoView({ behavior: "smooth", block: "end" });
    });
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

  const handleSend = () => {
    const text = input().trim();
    if (!text || props.isRunning || !props.hasActiveAsset) return;
    const effectiveMode: AgentRunMode = props.refImage && mode() === "auto" ? "reference" : mode();
    props.onSubmitPrompt(text, effectiveMode);
    setInput("");
  };

  const lastUserPrompt = () => {
    for (let i = props.turns.length - 1; i >= 0; i--) {
      if (props.turns[i].role === "user") return props.turns[i].text;
    }
    return "重新调整当前画面";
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
                支持单维量化指令、语义区域精修、参考图高保真迁移与 3 方案盲选对比。全部参数完全透明可逆。
              </p>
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
                      <span class="kr-route-badge">
                        {turn.routeLabel ?? "暗房引擎"}
                      </span>
                      <Show when={turn.critic}>
                        {(c) => (
                          <span
                            class="kr-mini-critic kr-num"
                            classList={{
                              "is-pass": c().verdict === "PASS",
                              "is-warn": c().verdict === "WARN",
                              "is-fail": c().verdict === "FAIL",
                            }}
                          >
                            <Show when={c().verdict === "PASS"} fallback={<AlertHexIcon size={12} />}>
                              <CheckCircleIcon size={12} />
                            </Show>
                            <span>
                              {Math.round(c().score)} · {c().verdict}
                            </span>
                          </span>
                        )}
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
                          <span class="kr-num">
                            执行轨迹 ({turn.toolSteps!.length} 步)
                          </span>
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
                          onClick={() =>
                            props.onRetryUnlocked(turn.blockedLockedFields!, lastUserPrompt())
                          }
                        >
                          临时解锁重调
                        </button>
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

                    {/* Variant Blind-Selection Stack (Single WebGL2 Context -> 2D Canvas Blit) */}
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
                                        <span>Critic {Math.round(variant.critic.score)}</span>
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

        {/* Delayed Running Indicator */}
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
        {/* Pinned Active Lock Bar directly above input (`DESIGN.md` Section 3.3) */}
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
                <span class="kr-ref-label">参考风格图（肤色保护开启）</span>
                <span class="kr-truncate kr-muted">{refImg().name}</span>
              </div>
              <button
                type="button"
                class="kr-icon-btn kr-icon-btn-xs"
                onClick={props.onClearRefImage}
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
                ? "描述调色意图，例如：天空压暗、去黄保肤、富士负片感…"
                : "请先导入照片或点击右侧样片开始调色…"
            }
            value={input()}
            onInput={(e) => setInput(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey) {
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
                title="挂载参考风格图（自动切换至参考迁移模式）"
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
                  disabled={!props.hasActiveAsset || !input().trim()}
                  onClick={handleSend}
                >
                  <SendIcon size={13} />
                  <span>执行</span>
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
        </div>
      </div>
    </aside>
  );
}
