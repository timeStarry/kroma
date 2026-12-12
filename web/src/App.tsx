/**
 * Kroma Darkroom Workbench Root Orchestrator (`web/src/App.tsx` · R4 Hardened)
 * Single WebGL2 Context · 1280px Dual-Pane Responsive Darkroom · Production Auth · Race-Free Sync
 */
import { createEffect, createMemo, createSignal, onCleanup, onMount, Show } from "solid-js";
import {
  ApiError,
  formatZeroPromptUserLabel,
  KromaApiClient,
  normalizeCritic,
  normalizeQuota,
  type AgentRunMode,
  type AssetSummary,
  type AuthSession,
  type BatchCluster,
  type BatchState,
  type CriticReport,
  type ExportAssetParams,
  type ExportJobStatus,
  type ProjectSummary,
  type QuotaStatus,
  type RevisionNode,
  type VariantCandidate,
} from "./api/client";
import { AgentPanel, type AgentTurn } from "./components/AgentPanel";
import { BatchWall } from "./components/BatchWall";
import type { WheelZone } from "./components/ColorWheel";
import {
  DarkroomStage,
  type BottomTrayTab,
  type StageBackdropTone,
} from "./components/DarkroomStage";
import { ExportDialog } from "./components/ExportDialog";
import { GradingPanel } from "./components/GradingPanel";
import { PanelLeftIcon, PanelRightIcon } from "./components/Icons";
import { LoginDialog } from "./components/LoginDialog";
import { TasteDialog } from "./components/TasteDialog";
import { TopBar, type WorkspaceMode } from "./components/TopBar";
import { runLocalDeterministicAgent } from "./engine/localAgent";
import {
  generateClientCubeText,
  generateClientXmpText,
  parseCubeLut,
} from "./engine/looks";
import {
  blendRecipes,
  BUILTIN_LOOKS,
  canonicalizeRecipe,
  cloneRecipe,
  createDefaultRecipe,
  diffRecipes,
  RecipeHistory,
  toggleFieldLock,
  type DiffChip,
  type EditRecipe,
  type GradingSectionId,
  type HslBandKey,
  type LookCatalogItem,
  type RegionKind,
} from "./engine/recipe";
import { BUILTIN_SAMPLES, generateSamplePhoto } from "./engine/samples";
import {
  DarkroomWebGLEngine,
  type HistogramTelemetry,
  type MaskOverlayStyle,
  type SplitMode,
} from "./engine/webgl";

const STAGE_BG_RGB: Record<StageBackdropTone, [number, number, number]> = {
  dark: [13 / 255, 13 / 255, 13 / 255],
  mid: [30 / 255, 30 / 255, 30 / 255],
  gray18: [74 / 255, 74 / 255, 74 / 255],
};

type MobileDrawerTab = "agent" | "grading" | "revisions";

function tasteStorageKey(tenantId: string, scope: "tenant" | "project", projectId?: string): string {
  const safeTenant = tenantId || "local";
  return scope === "tenant"
    ? `kroma_taste_v2:${safeTenant}:tenant`
    : `kroma_taste_v2:${safeTenant}:project:${projectId || "default"}`;
}

function readStoredTaste(tenantId: string, scope: "tenant" | "project", projectId?: string): string {
  try {
    return localStorage.getItem(tasteStorageKey(tenantId, scope, projectId)) ?? "";
  } catch {
    return "";
  }
}

function writeStoredTaste(
  tenantId: string,
  scope: "tenant" | "project",
  content: string,
  projectId?: string,
): void {
  try {
    localStorage.setItem(tasteStorageKey(tenantId, scope, projectId), content);
  } catch {
    // ignore storage errors
  }
}

function formatRouteLabel(route?: string, tier?: string, mode?: AgentRunMode): string {
  const key = (route || tier || "").toLowerCase();
  if (key.includes("auto_baseline") || key.includes("baseline") || (mode === "baseline" && key.includes("rule_fast"))) {
    return "Tier 0a · 光学自动纠偏 (0 额度)";
  }
  if (key.includes("rule_fast") || key === "tier_0a") return "Tier 0a · 规则直通 (0 额度)";
  if (key.includes("fast_delta") || key === "tier_0b") return "Tier 0b · 极速微调";
  if (key.includes("reference")) return "Tier 1 · 参考迁移";
  if (key.includes("variant")) return "Tier 1 · 多方案盲选";
  if (key.includes("standard") || key === "tier_1") return "Tier 1 · 视觉精修";
  if (key.includes("batch")) return "Tier 2 · 批量抽检";
  return route || tier || "暗房引擎";
}

function triggerDownload(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/**
 * Only silence single-key darkroom shortcuts inside actual text inputs/textareas/contenteditable.
 * Range sliders, buttons, checkboxes, radios, and file inputs do NOT block `\`, `Y`, `J`, `O`, `Ctrl+Z`!
 */
function isTextEditableFocus(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  if (target.isContentEditable) return true;
  if (target.tagName === "TEXTAREA") return true;
  if (target.tagName === "INPUT") {
    const type = ((target as HTMLInputElement).type || "text").toLowerCase();
    const nonText = ["range", "button", "checkbox", "radio", "file", "submit", "reset"];
    return !nonText.includes(type);
  }
  return false;
}

export function App() {
  const api = new KromaApiClient();
  const history = new RecipeHistory(createDefaultRecipe());

  // ---- Auth & Core Workspace State ----
  const [serverOnline, setServerOnline] = createSignal(false);
  const [serverReachable, setServerReachable] = createSignal(false);
  const [authSession, setAuthSession] = createSignal<AuthSession | null>(null);
  const [quota, setQuota] = createSignal<QuotaStatus | null>(null);
  const [loginDialogOpen, setLoginDialogOpen] = createSignal(false);
  const [loginInitialError, setLoginInitialError] = createSignal<string | null>(null);

  const [workspaceMode, setWorkspaceMode] = createSignal<WorkspaceMode>("single");
  const [openedFromBatch, setOpenedFromBatch] = createSignal(false);
  const [projects, setProjects] = createSignal<ProjectSummary[]>([
    {
      id: "proj_local_default",
      name: "默认暗房项目",
      created_at: new Date().toISOString(),
      asset_count: 0,
    },
  ]);
  const [activeProjectId, setActiveProjectId] = createSignal("proj_local_default");
  const [assets, setAssets] = createSignal<AssetSummary[]>([]);
  const [activeAssetId, setActiveAssetId] = createSignal<string | null>(null);
  const [looks, setLooks] = createSignal<LookCatalogItem[]>([...BUILTIN_LOOKS]);

  // ---- Active Editing & Revision State ----
  const [recipe, setRecipe] = createSignal<EditRecipe>(createDefaultRecipe());
  const [historyTick, setHistoryTick] = createSignal(0);
  const [isLocallyModified, setIsLocallyModified] = createSignal(false);
  const [beforeRevisionId, setBeforeRevisionId] = createSignal<string | null>(null);
  const [telemetry, setTelemetry] = createSignal<HistogramTelemetry | null>(null);
  const [degradedWebGL, setDegradedWebGL] = createSignal(false);

  // ---- Viewport & Darkroom Controls ----
  const [zoom, setZoom] = createSignal(1);
  const [panX, setPanX] = createSignal(0);
  const [panY, setPanY] = createSignal(0);
  const [splitMode, setSplitMode] = createSignal<SplitMode>("off");
  const [splitPos, setSplitPos] = createSignal(0.5);
  const [splitSwap, setSplitSwap] = createSignal(false);
  const [showOriginalHold, setShowOriginalHold] = createSignal(false);
  const [showRefHold, setShowRefHold] = createSignal(false);
  const [showZebra, setShowZebra] = createSignal(false);
  const [maskOverlayActive, setMaskOverlayActive] = createSignal(false);
  const [hoveredMaskRegion, setHoveredMaskRegion] = createSignal<RegionKind | null>(null);
  const [maskOverlayStyle, setMaskOverlayStyle] = createSignal<MaskOverlayStyle>(0);
  const [backdropTone, setBackdropTone] = createSignal<StageBackdropTone>("dark");
  const [cropMode, setCropMode] = createSignal(false);

  // ---- Panels, 1280px Dual-Pane Responsive Breakpoints & Tray ----
  const initialW = typeof window !== "undefined" ? window.innerWidth : 1440;
  const [viewportWidth, setViewportWidth] = createSignal(initialW);
  const [leftOpen, setLeftOpen] = createSignal(true);
  // Dual-pane begins at >= 1280px (272 + stage >= 57.5% + 272); 960–1279px uses mutually exclusive 296px drawer!
  const [rightOpen, setRightOpen] = createSignal(!(initialW >= 960 && initialW < 1280));
  const [mobileTab, setMobileTab] = createSignal<MobileDrawerTab>("agent");
  const [trayOpen, setTrayOpen] = createSignal(
    typeof window !== "undefined" ? window.innerHeight >= 820 : true,
  );
  const [trayTab, setTrayTab] = createSignal<BottomTrayTab>("revisions");

  // ---- Grading Accordion & Diff Chip Cross-Panel Focus ----
  const [openSections, setOpenSections] = createSignal<Set<GradingSectionId>>(
    new Set<GradingSectionId>(["look", "tone", "wb"]),
  );
  const [highlightControlId, setHighlightControlId] = createSignal<string | null>(null);
  const [focusWheelZone, setFocusWheelZone] = createSignal<WheelZone | null>(null);
  const [focusHslBand, setFocusHslBand] = createSignal<HslBandKey | null>(null);
  const [focusLocalOpId, setFocusLocalOpId] = createSignal<string | null>(null);
  let highlightTimer: number | undefined;

  // ---- Agent Collaboration, Isolated Blend Map & Variants ----
  const [turns, setTurns] = createSignal<AgentTurn[]>([]);
  const [blendPctByTurnId, setBlendPctByTurnId] = createSignal<Record<string, number>>({});
  const [agentRunning, setAgentRunning] = createSignal(false);
  const [showRunningVisual, setShowRunningVisual] = createSignal(false);
  const [activeVariants, setActiveVariants] = createSignal<VariantCandidate[]>([]);
  const [activeVariantIndex, setActiveVariantIndex] = createSignal<number | null>(null);
  const [multiUpMode, setMultiUpMode] = createSignal<"off" | "2up" | "3up">("off");
  const [refImage, setRefImage] = createSignal<{
    id: string;
    name: string;
    thumbUrl: string;
    uploading?: boolean;
    file?: File;
    assetId?: string;
  } | null>(null);

  // Monotonic tokens & sequence numbers preventing async races
  let projectLoadSeq = 0;
  let assetLoadSeq = 0;
  let activeRunSeq = 0;
  let currentRunToken: number | null = null;
  let currentRunCommitted = false;
  let activeRunAbort: AbortController | null = null;
  let activeRunId: string | null = null;
  let activeRunBaseRecipe: EditRecipe | null = null;
  let runningDelayTimer: number | undefined;

  // ---- Taste (Separated Inherited Tenant vs Project), Export & Batch ----
  const [tasteTenantContent, setTasteTenantContent] = createSignal<string>(
    readStoredTaste("local", "tenant"),
  );
  const [tasteProjectContent, setTasteProjectContent] = createSignal<string>(
    readStoredTaste("local", "project", "proj_local_default"),
  );
  const [tasteScope, setTasteScope] = createSignal<"tenant" | "project">("project");
  const [tasteDialogOpen, setTasteDialogOpen] = createSignal(false);
  const [exportDialogOpen, setExportDialogOpen] = createSignal(false);
  const [exporting, setExporting] = createSignal(false);
  const [batchState, setBatchState] = createSignal<BatchState | null>(null);
  const [batchBusy, setBatchBusy] = createSignal(false);
  const [batchExportJob, setBatchExportJob] = createSignal<ExportJobStatus | null>(null);
  const [toast, setToast] = createSignal<string | null>(null);
  let toastTimer: number | undefined;
  let batchExportPollTimer: number | undefined;

  // ---- Single WebGL2 Context Engine, Cached Sources/Masks & Offline Drafts ----
  let stageCanvasEl: HTMLCanvasElement | undefined;
  let engine: DarkroomWebGLEngine | null = null;
  let rafHandle: number | null = null;
  let forceNextTelemetry = false;
  const localSources = new Map<
    string,
    {
      image: HTMLCanvasElement | ImageBitmap | HTMLImageElement;
      masks: Partial<Record<RegionKind, { width: number; height: number; data: Uint8Array }>>;
      bitmaps: Partial<Record<RegionKind, ImageBitmap>>;
    }
  >();
  // Preserve unsaved offline manual tweaks cleanly across asset switches!
  const localDraftRecipes = new Map<string, EditRecipe>();

  const showToast = (msg: string) => {
    setToast(msg);
    window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(() => setToast(null), 3200);
  };

  // ---- Derived Memos ----
  const currentTenantId = () => authSession()?.tenant_id || "local";

  const tasteDisplaySummary = createMemo(() =>
    [tasteTenantContent().trim(), tasteProjectContent().trim()].filter(Boolean).join(" · "),
  );

  const activeAsset = createMemo(
    () => assets().find((a) => a.id === activeAssetId()) ?? null,
  );
  const activeRevisions = createMemo(() => activeAsset()?.revisions ?? []);
  const headRevision = createMemo(() => {
    const a = activeAsset();
    if (!a || !a.head_revision_id) return null;
    return a.revisions.find((r) => r.id === a.head_revision_id) ?? null;
  });
  const activeLockedFields = createMemo(() => activeAsset()?.locked_fields ?? []);

  // Isolate Agent turns strictly to the currently active asset so A never mutates B!
  const activeAssetTurns = createMemo(() => {
    const aid = activeAssetId();
    if (!aid) return [];
    return turns().filter((t) => t.assetId === aid);
  });

  // Strictly bind AI Blend Slider to the current asset's latest committed turn matching head revision
  const blendableTurnId = createMemo<string | null>(() => {
    const asset = activeAsset();
    if (!asset) return null;
    const list = activeAssetTurns();
    for (let i = list.length - 1; i >= 0; i--) {
      const t = list[i];
      if (t.role === "assistant" && t.baseRecipe && t.committedRecipe && t.resultRevisionId) {
        return asset.head_revision_id === t.resultRevisionId ? t.id : null;
      }
    }
    return null;
  });

  const previewingVariant = createMemo(() => {
    const idx = activeVariantIndex();
    const vars = activeVariants();
    return idx !== null && vars[idx] ? vars[idx] : null;
  });

  const displayedRecipe = createMemo(() => previewingVariant()?.recipe ?? recipe());

  const activeCritic = createMemo<CriticReport | null>(() => {
    const pv = previewingVariant();
    if (pv) return pv.critic;
    return headRevision()?.critic ?? null;
  });

  const beforeRecipe = createMemo(() => {
    const bid = beforeRevisionId();
    if (!bid) return createDefaultRecipe();
    const rev = activeRevisions().find((r) => r.id === bid);
    return rev ? rev.recipe : createDefaultRecipe();
  });

  const activeMaskRegion = createMemo<RegionKind | null>(() => {
    if (hoveredMaskRegion()) return hoveredMaskRegion();
    if (!maskOverlayActive()) return null;
    const ops = displayedRecipe().local_ops;
    const regionOp = ops.find((o) => o.enabled && o.target.kind === "region");
    if (regionOp && regionOp.target.kind === "region") return regionOp.target.region;
    return activeAsset()?.regions[0]?.id ?? "sky";
  });

  const isDrawerBreakpoint = () => viewportWidth() >= 960 && viewportWidth() < 1280;
  const isMobileBreakpoint = () => viewportWidth() < 960;

  const canUndo = createMemo(() => {
    void historyTick();
    return history.canUndo;
  });
  const canRedo = createMemo(() => {
    void historyTick();
    return history.canRedo;
  });

  // ---- WebGL2 Render Scheduler ----
  const scheduleRender = (withTelemetry = false) => {
    if (withTelemetry) forceNextTelemetry = true;
    if (rafHandle !== null) return;
    rafHandle = requestAnimationFrame(() => {
      rafHandle = null;
      if (!engine || !engine.hasSource()) return;

      const mUp = multiUpMode();
      const vars = activeVariants();
      if (mUp !== "off" && vars.length > 0) {
        const count = mUp === "2up" ? 2 : 3;
        engine.renderMultiUp(
          vars.slice(0, count).map((v) => v.recipe),
          STAGE_BG_RGB[backdropTone()],
        );
        if (engine.capabilities.degraded !== degradedWebGL()) {
          setDegradedWebGL(engine.capabilities.degraded);
        }
        return;
      }

      const tel = engine.render(
        displayedRecipe(),
        beforeRecipe(),
        {
          splitMode: splitMode(),
          splitPos: splitPos(),
          splitSwap: splitSwap(),
          showOriginalHold: showOriginalHold(),
          showZebra: showZebra(),
          overlayRegion: activeMaskRegion(),
          overlayStyle: maskOverlayStyle(),
          zoom: zoom(),
          panX: panX(),
          panY: panY(),
          stageBgRgb: STAGE_BG_RGB[backdropTone()],
          cropPreviewMode: cropMode(),
        },
        forceNextTelemetry,
      );
      forceNextTelemetry = false;
      if (engine.capabilities.degraded !== degradedWebGL()) {
        setDegradedWebGL(engine.capabilities.degraded);
      }
      if (tel) setTelemetry(tel);
    });
  };

  createEffect(() => {
    void displayedRecipe();
    void beforeRecipe();
    void splitMode();
    void splitPos();
    void splitSwap();
    void showOriginalHold();
    void showZebra();
    void activeMaskRegion();
    void maskOverlayStyle();
    void zoom();
    void panX();
    void panY();
    void backdropTone();
    void cropMode();
    void multiUpMode();
    void activeVariants();
    scheduleRender(false);
  });

  createEffect(() => {
    const lookId = displayedRecipe().look.look_id;
    if (!lookId || !serverOnline() || !engine) return;
    void api.fetchLookTexture(lookId).then((lut) => {
      if (lut && engine) {
        engine.registerLookLut(lookId, lut);
        scheduleRender(true);
      }
    });
  });

  // ---- Cloud Workspace Hydration (Race-Guarded by Monotonic Sequence) ----
  const loadProjectWorkspace = async (projectId: string) => {
    const seq = ++projectLoadSeq;
    // Invalidate any in-flight single-asset bind
    assetLoadSeq++;
    setActiveProjectId(projectId);
    setBatchState(null);
    setBatchExportJob(null);
    setActiveVariants([]);
    setActiveVariantIndex(null);
    setMultiUpMode("off");

    const tid = currentTenantId();
    setTasteTenantContent(readStoredTaste(tid, "tenant"));
    setTasteProjectContent(readStoredTaste(tid, "project", projectId));

    if (!serverOnline()) return;
    try {
      const [assetList, taste] = await Promise.all([
        api.listProjectAssets(projectId),
        api.getTaste(projectId).catch(() => null),
      ]);
      if (seq !== projectLoadSeq) return;

      if (taste) {
        setTasteTenantContent(taste.tenant_content);
        setTasteProjectContent(taste.project_content);
        setTasteScope(taste.scope);
        writeStoredTaste(tid, "tenant", taste.tenant_content);
        writeStoredTaste(tid, "project", taste.project_content, projectId);
      }
      if (assetList.length === 0) {
        setAssets([]);
        setActiveAssetId(null);
        setTelemetry(null);
        return;
      }
      const fullFirst = await api.getAsset(assetList[0].id).catch(() => assetList[0]);
      if (seq !== projectLoadSeq) return;

      const hydrated = assetList.map((a) => (a.id === fullFirst.id ? fullFirst : a));
      setAssets(hydrated);
      setActiveAssetId(fullFirst.id);
      await bindAssetToWebGL(fullFirst);
    } catch (err) {
      if (seq !== projectLoadSeq) return;
      showToast(err instanceof Error ? `加载项目失败：${err.message}` : "加载项目失败");
    }
  };

  const bootstrapCloudWorkspace = async (session: AuthSession) => {
    setAuthSession(session);
    setQuota(session.quota ?? null);
    setServerOnline(true);
    try {
      const [projList, lookList, meFresh] = await Promise.all([
        api.listProjects(),
        api.listLooks(),
        session.quota ? Promise.resolve(null) : api.getMe().catch(() => null),
      ]);
      if (meFresh?.quota) setQuota(meFresh.quota);
      let activePid: string;
      if (projList.length > 0) {
        setProjects(projList);
        activePid = projList[0].id;
      } else {
        const created = await api.createProject("默认暗房项目");
        setProjects([created]);
        activePid = created.id;
      }
      if (lookList.length > 0) setLooks(lookList);
      await loadProjectWorkspace(activePid);
    } catch (err) {
      showToast(err instanceof Error ? `云端工作区初始化失败：${err.message}` : "云端初始化失败");
    }
  };

  const handlePasswordLogin = async (email: string, password: string) => {
    const sess = await api.loginWithPassword(email, password);
    setLoginDialogOpen(false);
    setLoginInitialError(null);
    await bootstrapCloudWorkspace(sess);
    showToast(`已登录云端暗房：${sess.email ?? email}`);
  };

  const handleLogout = async () => {
    if (agentRunning()) cancelAgentRun();
    window.clearTimeout(batchExportPollTimer);
    await api.logoutSession();
    projectLoadSeq++;
    assetLoadSeq++;
    setAuthSession(null);
    setQuota(null);
    setServerOnline(false);
    setAssets([]);
    setActiveAssetId(null);
    setBatchState(null);
    setBatchExportJob(null);
    setTurns([]);
    setBlendPctByTurnId({});
    setActiveVariants([]);
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    setTelemetry(null);
    setProjects([
      {
        id: "proj_local_default",
        name: "默认暗房项目",
        created_at: new Date().toISOString(),
        asset_count: 0,
      },
    ]);
    setActiveProjectId("proj_local_default");
    setTasteTenantContent(readStoredTaste("local", "tenant"));
    setTasteProjectContent(readStoredTaste("local", "project", "proj_local_default"));
    showToast("已安全退出当前登录会话");
    if (serverReachable()) {
      setLoginDialogOpen(true);
    }
  };

  /**
   * Ensure pending manual tweaks are persisted as a `user` revision before AI run, export, or batch propagation.
   * Propagates errors instead of silently continuing on stale head!
   */
  const ensureManualRevisionSynced = async (summary = "手动微调快照"): Promise<string | null> => {
    const asset = activeAsset();
    if (!asset) return null;
    if (!isLocallyModified()) {
      return asset.head_revision_id;
    }
    if (!serverOnline() || asset.status === "local_sample") {
      localDraftRecipes.set(asset.id, cloneRecipe(recipe()));
      return asset.head_revision_id;
    }
    const committed = await api.createRevision(asset.id, {
      expected_head_revision_id: asset.head_revision_id,
      recipe: cloneRecipe(recipe()),
      summary,
      author_type: "user",
    });
    appendRevisionLocally(asset.id, committed, true);
    localDraftRecipes.delete(asset.id);
    setIsLocallyModified(false);
    return committed.id;
  };

  // ---- Mount WebGL2 Single Context, ResizeObserver, Session & Keyboard Shortcuts ----
  onMount(() => {
    if (stageCanvasEl) {
      try {
        engine = new DarkroomWebGLEngine(stageCanvasEl);
        setDegradedWebGL(engine.capabilities.degraded);
      } catch (err) {
        showToast(err instanceof Error ? err.message : "WebGL2 初始化失败");
      }
    }

    const resizeCanvas = () => {
      const c = stageCanvasEl;
      if (!c || !c.parentElement) return;
      const rect = c.parentElement.getBoundingClientRect();
      if (rect.width < 2 || rect.height < 2) return;
      const dpr = Math.min(window.devicePixelRatio || 1, 2);
      const targetW = Math.round(rect.width * dpr);
      const targetH = Math.round(rect.height * dpr);
      if (c.width !== targetW || c.height !== targetH) {
        c.width = targetW;
        c.height = targetH;
        scheduleRender(false);
      }
    };

    const ro = new ResizeObserver(resizeCanvas);
    if (stageCanvasEl?.parentElement) {
      ro.observe(stageCanvasEl.parentElement);
    }
    resizeCanvas();

    const onWinResize = () => {
      const w = window.innerWidth;
      setViewportWidth(w);
      if (w >= 960 && w < 1280 && leftOpen() && rightOpen()) {
        setRightOpen(false);
      }
      resizeCanvas();
    };
    window.addEventListener("resize", onWinResize);

    // Release hold keys (`\` / `R`) cleanly if browser window loses focus!
    const onWinBlur = () => {
      if (showOriginalHold()) setShowOriginalHold(false);
      if (showRefHold()) setShowRefHold(false);
    };
    window.addEventListener("blur", onWinBlur);

    // Global Darkroom Keyboard Shortcuts — NEVER hijacks native Tab navigation!
    const onKeyDown = (e: KeyboardEvent) => {
      if (exportDialogOpen() || tasteDialogOpen() || loginDialogOpen()) return;
      if (e.isComposing || e.defaultPrevented) return;

      if (e.key === "Escape") {
        if (agentRunning()) {
          e.preventDefault();
          cancelAgentRun();
        } else if (cropMode()) {
          e.preventDefault();
          setCropMode(false);
        } else if (multiUpMode() !== "off") {
          e.preventDefault();
          setMultiUpMode("off");
        }
        return;
      }

      if (isTextEditableFocus(e.target)) return;

      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "z") {
        e.preventDefault();
        if (e.shiftKey) handleRedo();
        else handleUndo();
        return;
      }

      if (e.ctrlKey || e.metaKey || e.altKey) return;

      const key = e.key;
      const lower = key.toLowerCase();

      if (key === "\\") {
        if (activeAsset()) {
          e.preventDefault();
          setShowOriginalHold(true);
        }
      } else if (lower === "r") {
        if (!activeAsset()) return;
        if (e.shiftKey) {
          if (!agentRunning()) {
            e.preventDefault();
            applyManualRecipe(createDefaultRecipe());
            commitManualEdit();
            showToast("已复位当前照片全部参数");
          }
        } else if (refImage()) {
          e.preventDefault();
          setShowRefHold(true);
        }
      } else if (lower === "y") {
        if (activeAsset()) {
          e.preventDefault();
          setSplitMode((m) => (m === "off" ? "vertical" : "off"));
        }
      } else if (lower === "j") {
        if (activeAsset()) {
          e.preventDefault();
          setShowZebra((v) => !v);
        }
      } else if (lower === "o") {
        if (activeAsset()) {
          e.preventDefault();
          if (e.shiftKey) {
            setMaskOverlayActive(true);
            setMaskOverlayStyle((s) => ((s + 1) % 3) as MaskOverlayStyle);
          } else {
            setMaskOverlayActive((v) => !v);
          }
        }
      } else if (lower === "z") {
        if (activeAsset()) {
          e.preventDefault();
          if (zoom() > 1.01) {
            setZoom(1);
            setPanX(0);
            setPanY(0);
          } else {
            setZoom(2);
          }
        }
      } else if (lower === "c") {
        if (activeAsset()) {
          e.preventDefault();
          setCropMode((v) => !v);
        }
      } else if (lower === "f") {
        // Focus / Zen stage toggle via `F` (leaves native Tab/Shift+Tab 100% accessible!)
        e.preventDefault();
        if (leftOpen() || rightOpen()) {
          setLeftOpen(false);
          setRightOpen(false);
        } else {
          setLeftOpen(true);
          if (!isDrawerBreakpoint()) setRightOpen(true);
        }
      } else if (key === "[") {
        e.preventDefault();
        toggleLeftPanel();
      } else if (key === "]") {
        e.preventDefault();
        toggleRightPanel();
      } else if (lower === "m") {
        e.preventDefault();
        setTrayTab("revisions");
        setTrayOpen(true);
      } else if (lower === "n") {
        e.preventDefault();
        setTrayTab("filmstrip");
        setTrayOpen(true);
      } else if (["0", "1", "2", "3"].includes(key) && activeVariants().length > 0) {
        e.preventDefault();
        if (key === "0") {
          setActiveVariantIndex(null);
          setShowOriginalHold(true);
        } else {
          const idx = Number.parseInt(key, 10) - 1;
          if (idx < activeVariants().length) {
            setShowOriginalHold(false);
            setMultiUpMode("off");
            setActiveVariantIndex(idx);
          }
        }
      }
    };

    const onKeyUp = (e: KeyboardEvent) => {
      if (e.key === "\\" || e.key === "0") {
        if (showOriginalHold()) setShowOriginalHold(false);
      } else if (e.key.toLowerCase() === "r") {
        if (showRefHold()) setShowRefHold(false);
      }
    };

    window.addEventListener("keydown", onKeyDown);
    window.addEventListener("keyup", onKeyUp);

    // Initialize session with strict production auth awareness
    void (async () => {
      const init = await api.initSession();
      setServerReachable(init.serverReachable);
      if (init.authenticated && init.session) {
        await bootstrapCloudWorkspace(init.session);
      } else if (init.serverReachable) {
        if (!init.authMode.dev_auth_enabled) {
          setLoginInitialError(init.error ?? null);
          setLoginDialogOpen(true);
        } else if (init.error) {
          showToast(`服务端认证暂不可用：${init.error}`);
        }
      }
    })();

    onCleanup(() => {
      ro.disconnect();
      window.removeEventListener("resize", onWinResize);
      window.removeEventListener("blur", onWinBlur);
      window.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("keyup", onKeyUp);
      window.clearTimeout(batchExportPollTimer);
      window.clearTimeout(toastTimer);
      window.clearTimeout(highlightTimer);
      window.clearTimeout(runningDelayTimer);
      if (rafHandle !== null) cancelAnimationFrame(rafHandle);
      activeRunAbort?.abort();
      engine?.dispose();
    });
  });

  // ---- Panel Toggle Handlers ----
  const toggleLeftPanel = () => {
    setLeftOpen((prev) => {
      const next = !prev;
      if (next && isDrawerBreakpoint()) setRightOpen(false);
      return next;
    });
  };
  const toggleRightPanel = () => {
    setRightOpen((prev) => {
      const next = !prev;
      if (next && isDrawerBreakpoint()) setLeftOpen(false);
      return next;
    });
  };

  // ---- Asset & Sample Loading (Monotonic Sequence Guard + Cached Masks + Offline Draft Restoration) ----
  const bindAssetToWebGL = async (asset: AssetSummary) => {
    if (!engine) return;
    const seq = ++assetLoadSeq;

    let cached = localSources.get(asset.id);
    if (cached) {
      engine.setSourceImage(cached.image);
      for (const [reg, buf] of Object.entries(cached.masks)) {
        if (buf) engine.setRegionMaskRaw(reg as RegionKind, buf.width, buf.height, buf.data);
      }
      for (const [reg, bmp] of Object.entries(cached.bitmaps)) {
        if (bmp) engine.setRegionMaskImage(reg as RegionKind, bmp);
      }
    } else if (asset.work_url) {
      const img = new Image();
      img.crossOrigin = "anonymous";
      await new Promise<void>((resolve, reject) => {
        img.onload = () => resolve();
        img.onerror = () => reject(new Error("工作底图加载失败"));
        img.src = asset.work_url;
      });
      if (seq !== assetLoadSeq) return;
      engine.setSourceImage(img);
      cached = { image: img, masks: {}, bitmaps: {} };
      localSources.set(asset.id, cached);
    }

    if (seq !== assetLoadSeq) return;

    // Fetch missing server semantic masks asynchronously and cache ImageBitmaps!
    if (serverOnline() && asset.status !== "local_sample" && asset.regions.length > 0 && cached) {
      for (const r of asset.regions) {
        if (cached.bitmaps[r.id]) continue;
        void api.fetchRegionMaskBitmap(asset.id, r.id).then((bmp) => {
          if (!bmp) return;
          const entry = localSources.get(asset.id);
          if (entry) entry.bitmaps[r.id] = bmp;
          if (engine && activeAssetId() === asset.id && seq === assetLoadSeq) {
            engine.setRegionMaskImage(r.id, bmp);
            scheduleRender(false);
          }
        });
      }
    }

    const savedDraft = localDraftRecipes.get(asset.id);
    const head = asset.revisions.find((r) => r.id === asset.head_revision_id);
    const initialRecipe = savedDraft
      ? cloneRecipe(savedDraft)
      : head
        ? cloneRecipe(head.recipe)
        : createDefaultRecipe();
    setRecipe(initialRecipe);
    history.reset(initialRecipe);
    setHistoryTick((t) => t + 1);
    setIsLocallyModified(Boolean(savedDraft));
    setBeforeRevisionId(null);
    setActiveVariants([]);
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    setZoom(1);
    setPanX(0);
    setPanY(0);
    setCropMode(false);
    scheduleRender(true);
  };

  const selectAssetById = async (id: string) => {
    if (id === activeAssetId()) return;
    if (agentRunning()) {
      showToast("AI 调色任务运行中，请先停止后再切换照片");
      return;
    }

    try {
      await ensureManualRevisionSynced("切换照片前自动保存");
    } catch (err) {
      showToast(err instanceof Error ? `切换前保存手调失败：${err.message}` : "切换前保存手调失败");
      return;
    }

    const seq = ++assetLoadSeq;
    let target = assets().find((a) => a.id === id);
    if (!target) return;
    if (serverOnline() && target.status !== "local_sample" && target.revisions.length === 0) {
      try {
        const full = await api.getAsset(id);
        if (seq !== assetLoadSeq) return;
        setAssets((prev) => prev.map((a) => (a.id === id ? full : a)));
        target = full;
      } catch (err) {
        if (seq !== assetLoadSeq) return;
        showToast(err instanceof Error ? `加载照片详情失败：${err.message}` : "加载照片详情失败");
      }
    }
    setActiveAssetId(id);
    await bindAssetToWebGL(target);
  };

  const handleLoadSample = async (sampleId: string) => {
    if (serverOnline()) {
      try {
        const imported = await api.importProjectSamples(activeProjectId());
        if (imported.length > 0) {
          const idx = BUILTIN_SAMPLES.findIndex((s) => s.id === sampleId);
          const pick = imported[idx >= 0 && idx < imported.length ? idx : 0];
          const full = await api.getAsset(pick.id).catch(() => pick);
          const merged = imported.map((a) => (a.id === full.id ? full : a));
          setAssets((prev) => {
            const ids = new Set(prev.map((x) => x.id));
            return [...prev, ...merged.filter((m) => !ids.has(m.id))];
          });
          setActiveAssetId(full.id);
          await bindAssetToWebGL(full);
          showToast(`已从服务端导入暗房样片并载入：${full.filename}`);
          return;
        }
      } catch (err) {
        showToast(
          `服务端样片导入失败，已载入本地样片：${err instanceof Error ? err.message : ""}`,
        );
      }
    }

    const existing = assets().find((a) => a.sample_id === sampleId);
    if (existing) {
      await selectAssetById(existing.id);
      return;
    }

    const bundle = generateSamplePhoto(sampleId);
    const assetId = `asset_${sampleId}`;
    const rootRev: RevisionNode = {
      id: `rev_${sampleId}_root`,
      parent_id: null,
      author_type: "auto",
      summary: "原片基准",
      created_at: new Date().toISOString(),
      recipe: createDefaultRecipe(),
      // Honest: no fabricated Critic score before real evaluation!
      critic: null,
    };

    const asset: AssetSummary = {
      id: assetId,
      project_id: activeProjectId(),
      filename: `${bundle.spec.title}.jpg`,
      width: bundle.imageCanvas.width,
      height: bundle.imageCanvas.height,
      status: "local_sample",
      thumb_url: bundle.thumbDataUrl,
      work_url: "",
      head_revision_id: rootRev.id,
      locked_fields: [],
      regions: bundle.regions,
      revisions: [rootRev],
      camera_meta: bundle.spec.cameraMeta,
      iso: bundle.spec.iso,
      ev_bias: bundle.spec.evBias,
      cct: bundle.spec.cct,
      sample_id: sampleId,
    };

    localSources.set(assetId, {
      image: bundle.imageCanvas,
      masks: bundle.masks,
      bitmaps: {},
    });
    setAssets((prev) => [...prev, asset]);
    setActiveAssetId(assetId);
    await bindAssetToWebGL(asset);
    showToast(`已载入本地校准样片：${bundle.spec.title}`);
  };

  const handleUploadFiles = async (files: FileList) => {
    const list = Array.from(files);
    for (const file of list) {
      if (serverOnline()) {
        try {
          const uploaded = await api.uploadAsset(activeProjectId(), file);
          setAssets((prev) => [...prev, uploaded]);
          setActiveAssetId(uploaded.id);
          await bindAssetToWebGL(uploaded);
          showToast(`已导入：${uploaded.filename}`);
          continue;
        } catch (err) {
          showToast(
            `服务端上传失败，已切换本地暗房载入：${err instanceof Error ? err.message : ""}`,
          );
        }
      }

      try {
        const bmp = await createImageBitmap(file);
        const thumbCanvas = document.createElement("canvas");
        const scale = Math.min(1, 256 / Math.max(bmp.width, bmp.height));
        thumbCanvas.width = Math.max(16, Math.round(bmp.width * scale));
        thumbCanvas.height = Math.max(16, Math.round(bmp.height * scale));
        thumbCanvas.getContext("2d")?.drawImage(bmp, 0, 0, thumbCanvas.width, thumbCanvas.height);

        const assetId = `local_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 6)}`;
        const rootRev: RevisionNode = {
          id: `rev_${assetId}_0`,
          parent_id: null,
          author_type: "auto",
          summary: "原片导入",
          created_at: new Date().toISOString(),
          recipe: createDefaultRecipe(),
          critic: null,
        };
        const asset: AssetSummary = {
          id: assetId,
          project_id: activeProjectId(),
          filename: file.name,
          width: bmp.width,
          height: bmp.height,
          status: "work_ready",
          thumb_url: thumbCanvas.toDataURL("image/jpeg", 0.82),
          work_url: "",
          head_revision_id: rootRev.id,
          locked_fields: [],
          regions: [],
          revisions: [rootRev],
        };
        localSources.set(assetId, { image: bmp, masks: {}, bitmaps: {} });
        setAssets((prev) => [...prev, asset]);
        setActiveAssetId(assetId);
        await bindAssetToWebGL(asset);
        showToast(`已载入照片：${file.name}`);
      } catch {
        showToast(`无法解码图像文件：${file.name}`);
      }
    }
  };

  // ---- Manual Editing, Undo/Redo, Revision Commit & Field Locks ----
  const applyManualRecipe = (next: EditRecipe, coalesceKey?: string) => {
    const clean = canonicalizeRecipe(next);
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    setRecipe(clean);
    setIsLocallyModified(true);
    const aid = activeAssetId();
    if (aid) localDraftRecipes.set(aid, cloneRecipe(clean));
    history.push(clean, coalesceKey);
    setHistoryTick((t) => t + 1);
  };

  const commitManualEdit = () => {
    scheduleRender(true);
  };

  const handleUndo = () => {
    const prev = history.undo();
    if (!prev) return;
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    setRecipe(prev);
    setIsLocallyModified(true);
    const aid = activeAssetId();
    if (aid) localDraftRecipes.set(aid, cloneRecipe(prev));
    setHistoryTick((t) => t + 1);
    scheduleRender(true);
  };

  const handleRedo = () => {
    const next = history.redo();
    if (!next) return;
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    setRecipe(next);
    setIsLocallyModified(true);
    const aid = activeAssetId();
    if (aid) localDraftRecipes.set(aid, cloneRecipe(next));
    setHistoryTick((t) => t + 1);
    scheduleRender(true);
  };

  const appendRevisionLocally = (assetId: string, rev: RevisionNode, setAsHead = true) => {
    setAssets((prev) =>
      prev.map((a) => {
        if (a.id !== assetId) return a;
        const exists = a.revisions.some((r) => r.id === rev.id);
        return {
          ...a,
          head_revision_id: setAsHead ? rev.id : a.head_revision_id,
          revisions: exists ? a.revisions : [...a.revisions, rev],
        };
      }),
    );
  };

  const handleSaveLocalRevision = async () => {
    const asset = activeAsset();
    if (!asset) return;
    const current = cloneRecipe(recipe());
    const parentId = asset.head_revision_id;
    let committed: RevisionNode;

    if (serverOnline() && asset.status !== "local_sample") {
      try {
        committed = await api.createRevision(asset.id, {
          expected_head_revision_id: parentId,
          recipe: current,
          summary: "手动精修",
          author_type: "user",
        });
      } catch (err) {
        showToast(err instanceof Error ? err.message : "保存版本失败");
        return;
      }
    } else {
      committed = {
        id: `rev_user_${Date.now().toString(36)}`,
        parent_id: parentId,
        author_type: "user",
        summary: "手动精修",
        created_at: new Date().toISOString(),
        recipe: current,
        // Honest: local manual snapshot has no server Critic verdict!
        critic: null,
      };
    }

    appendRevisionLocally(asset.id, committed, true);
    localDraftRecipes.delete(asset.id);
    setIsLocallyModified(false);
    showToast("已保存为新的手动修订版本");
  };

  const handleSwitchRevision = async (revisionId: string) => {
    const asset = activeAsset();
    if (!asset) return;
    const target = asset.revisions.find((r) => r.id === revisionId);
    if (!target) return;

    if (serverOnline() && asset.status !== "local_sample") {
      try {
        await api.switchHead(asset.id, { revision_id: revisionId });
      } catch (err) {
        showToast(err instanceof Error ? `切换版本失败：${err.message}` : "切换版本失败");
        return;
      }
    }

    setAssets((prev) =>
      prev.map((a) => (a.id === asset.id ? { ...a, head_revision_id: revisionId } : a)),
    );
    const next = cloneRecipe(target.recipe);
    localDraftRecipes.delete(asset.id);
    setRecipe(next);
    setIsLocallyModified(false);
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    history.push(next);
    setHistoryTick((t) => t + 1);
    scheduleRender(true);
  };

  // Roll back optimistic lock toggle if server persistence fails!
  const handleToggleLock = async (lockKey: string) => {
    const asset = activeAsset();
    if (!asset) return;
    const prevLocks = [...asset.locked_fields];
    const nextLocks = toggleFieldLock(prevLocks, lockKey);
    setAssets((prev) =>
      prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: nextLocks } : a)),
    );
    if (serverOnline() && asset.status !== "local_sample") {
      try {
        const persisted = await api.updateLocks(asset.id, nextLocks);
        setAssets((prev) =>
          prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: persisted } : a)),
        );
      } catch (err) {
        setAssets((prev) =>
          prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: prevLocks } : a)),
        );
        showToast(err instanceof Error ? `锁定状态保存失败：${err.message}` : "锁定状态保存失败");
      }
    }
  };

  const handleResetSection = (section: GradingSectionId) => {
    const def = createDefaultRecipe();
    const next = cloneRecipe(recipe());
    (next as unknown as Record<string, unknown>)[section] = structuredClone(
      (def as unknown as Record<string, unknown>)[section],
    );
    applyManualRecipe(next);
    commitManualEdit();
  };

  const handleImportCustomCube = async (file: File) => {
    if (file.size > 4 * 1024 * 1024) {
      showToast("自定义 .cube 文件不能超过 4 MB");
      return;
    }
    try {
      const text = await file.text();
      const parsed = parseCubeLut(text);
      const baseName = file.name.replace(/\.cube$/i, "");
      let newLook: LookCatalogItem;

      if (serverOnline()) {
        newLook = await api.createCustomLook({
          name: baseName,
          description: `导入的 ${parsed.size}³ 3D LUT`,
          cube_file: file,
        });
      } else {
        newLook = {
          id: `custom:${baseName}_${Date.now().toString(36)}`,
          name: baseName,
          category: "自定义",
          mood_tags: ["自定义", `${parsed.size}³`],
          description: `导入的 ${parsed.size}³ 3D LUT`,
          is_monochrome: false,
          lut_size: parsed.size,
          is_custom: true,
        };
      }

      engine?.registerLookLut(newLook.id, parsed);
      setLooks((prev) => [newLook, ...prev.filter((l) => l.id !== newLook.id)]);

      const next = cloneRecipe(recipe());
      next.look = { look_id: newLook.id, strength: 100 };
      applyManualRecipe(next);
      commitManualEdit();
      showToast(`已导入 3D LUT：${newLook.name} (${parsed.size}³)`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : "解析或上传 .cube 失败");
    }
  };

  const handleDeleteCustomLook = async (lookId: string) => {
    if (serverOnline()) {
      try {
        await api.deleteCustomLook(lookId);
      } catch (err) {
        showToast(err instanceof Error ? err.message : "删除自定义 Look 失败");
        return;
      }
    }
    setLooks((prev) => prev.filter((l) => l.id !== lookId));
    if (recipe().look.look_id === lookId) {
      const next = cloneRecipe(recipe());
      next.look.look_id = null;
      applyManualRecipe(next);
      commitManualEdit();
    }
    showToast("已删除自定义 3D LUT");
  };

  // ---- Cross-Panel Diff Chip Focus + 1200ms Amber Pulse ----
  const handleClickDiffChip = (chip: DiffChip) => {
    setOpenSections((prev) => {
      const next = new Set(prev);
      next.add(chip.section);
      return next;
    });
    if (chip.wheelZone) setFocusWheelZone(chip.wheelZone);
    if (chip.hslBand) setFocusHslBand(chip.hslBand);
    if (chip.localOpId) setFocusLocalOpId(chip.localOpId);

    if (isMobileBreakpoint()) {
      setMobileTab("grading");
    } else if (!rightOpen()) {
      setRightOpen(true);
      if (isDrawerBreakpoint()) setLeftOpen(false);
    }

    setHighlightControlId(chip.controlId);
    window.clearTimeout(highlightTimer);
    highlightTimer = window.setTimeout(() => setHighlightControlId(null), 1200);

    queueMicrotask(() => {
      const el = document.getElementById(chip.controlId);
      el?.scrollIntoView({ behavior: "smooth", block: "center" });
    });
  };

  // ---- Reference Image Attachment (Bound to Unique Attachment ID) ----
  const handleAttachRefImage = async (file: File) => {
    const prev = refImage();
    if (prev?.thumbUrl.startsWith("blob:")) URL.revokeObjectURL(prev.thumbUrl);

    const attachId = `ref_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 6)}`;
    const url = URL.createObjectURL(file);
    setRefImage({
      id: attachId,
      name: file.name,
      thumbUrl: url,
      file,
      uploading: serverOnline(),
    });

    if (serverOnline()) {
      try {
        const uploaded = await api.uploadAsset(activeProjectId(), file, "reference");
        setRefImage((cur) =>
          cur && cur.id === attachId ? { ...cur, assetId: uploaded.id, uploading: false } : cur,
        );
        if (refImage()?.id === attachId) {
          showToast(`参考风格图已上传：${file.name}`);
        }
      } catch (err) {
        setRefImage((cur) =>
          cur && cur.id === attachId ? { ...cur, uploading: false } : cur,
        );
        if (refImage()?.id === attachId) {
          showToast(
            `参考图服务端上传失败，已仅本地挂载：${err instanceof Error ? err.message : ""}`,
          );
        }
      }
    }
  };

  // ---- Real-Time AI Grading Blend Slider (External Map -> Zero DOM Remount / Scroll Snap!) ----
  const handleBlendTurn = (turnId: string, percent: number) => {
    if (turnId !== blendableTurnId()) return;
    const turn = activeAssetTurns().find((t) => t.id === turnId);
    if (!turn?.baseRecipe || !turn.committedRecipe) return;
    setBlendPctByTurnId((prev) => ({ ...prev, [turnId]: percent }));
    const blended = blendRecipes(turn.baseRecipe, turn.committedRecipe, percent / 100);
    applyManualRecipe(blended, `ai.blend.${turnId}`);
  };

  // ---- Agent Execution (Single `activeRunToken` + Safe Rollback Guard) ----
  const cancelAgentRun = () => {
    const hadRun = currentRunToken !== null || agentRunning();
    currentRunToken = null;
    activeRunAbort?.abort();
    activeRunAbort = null;
    if (activeRunId && serverOnline()) {
      void api.cancelAgentRun(activeRunId).catch(() => {});
    }
    activeRunId = null;
    if (activeRunBaseRecipe && !currentRunCommitted) {
      setRecipe(cloneRecipe(activeRunBaseRecipe));
      scheduleRender(true);
    }
    activeRunBaseRecipe = null;
    currentRunCommitted = false;
    window.clearTimeout(runningDelayTimer);
    setAgentRunning(false);
    setShowRunningVisual(false);
    if (hadRun) showToast("已停止当前 Agent 任务并恢复原画面");
  };

  const handleSubmitPrompt = async (prompt: string, mode: AgentRunMode) => {
    const asset = activeAsset();
    if (!asset || agentRunning() || currentRunToken !== null) return;

    // Acquire run token & lock BEFORE first await so concurrent submissions cannot race!
    const runToken = ++activeRunSeq;
    currentRunToken = runToken;
    currentRunCommitted = false;
    setAgentRunning(true);
    setActiveVariantIndex(null);
    setMultiUpMode("off");

    let syncedHeadId: string | null = asset.head_revision_id;
    try {
      syncedHeadId = await ensureManualRevisionSynced("AI 调色前手调快照");
    } catch (err) {
      if (currentRunToken === runToken) {
        currentRunToken = null;
        setAgentRunning(false);
        setShowRunningVisual(false);
      }
      showToast(err instanceof Error ? `同步手调版本失败，已中止：${err.message}` : "同步手调版本失败");
      return;
    }

    if (currentRunToken !== runToken || activeAssetId() !== asset.id) {
      if (currentRunToken === runToken) {
        currentRunToken = null;
        setAgentRunning(false);
        setShowRunningVisual(false);
      }
      return;
    }

    const cleanPrompt = prompt.trim();
    const displayUserText = formatZeroPromptUserLabel(cleanPrompt, mode);
    const userTurn: AgentTurn = {
      id: `turn_u_${Date.now().toString(36)}`,
      assetId: asset.id,
      role: "user",
      text: displayUserText,
      mode,
      refThumbUrl: refImage()?.thumbUrl ?? null,
    };
    const assistantId = `turn_a_${Date.now().toString(36)}`;
    setTurns((prev) => [...prev, userTurn]);

    window.clearTimeout(runningDelayTimer);
    runningDelayTimer = window.setTimeout(() => {
      if (currentRunToken === runToken) setShowRunningVisual(true);
    }, 250);

    const baseBefore = cloneRecipe(recipe());
    activeRunBaseRecipe = baseBefore;

    if (serverOnline() && asset.status !== "local_sample") {
      const abort = new AbortController();
      activeRunAbort = abort;

      const assistantTurn: AgentTurn = {
        id: assistantId,
        assetId: asset.id,
        role: "assistant",
        sourcePrompt: cleanPrompt,
        mode,
        text: "正在分析光学特征并规划参数…",
        routeLabel: "连接中",
        toolSteps: [],
      };
      setTurns((prev) => [...prev, assistantTurn]);

      const patchTurn = (fn: (t: AgentTurn) => AgentTurn) => {
        setTurns((prev) => prev.map((t) => (t.id === assistantId ? fn(t) : t)));
      };

      let committedOrWaiting = false;

      try {
        const started = await api.startAgentRun(asset.id, {
          prompt: cleanPrompt,
          mode,
          base_revision_id: syncedHeadId,
          ref_asset_id: refImage()?.assetId ?? null,
        });
        if (currentRunToken !== runToken) return;
        activeRunId = started.run_id;
        if (started.route || started.tier) {
          patchTurn((t) => ({
            ...t,
            routeLabel: formatRouteLabel(started.route, started.tier, mode),
          }));
        }

        await api.streamAgentRun(started.run_id, {
          signal: abort.signal,
          onEvent: (ev) => {
            if (currentRunToken !== runToken) return;
            const d = ev.data;
            if (ev.event === "route") {
              patchTurn((t) => ({
                ...t,
                routeLabel: formatRouteLabel(
                  typeof d.route === "string" ? d.route : undefined,
                  typeof d.tier === "string" ? d.tier : undefined,
                  mode,
                ),
              }));
            } else if (ev.event === "preview_candidate" && d.recipe) {
              const previewRec = canonicalizeRecipe(d.recipe);
              setRecipe(previewRec);
              scheduleRender(true);
            } else if (ev.event === "tool_start") {
              patchTurn((t) => ({
                ...t,
                toolSteps: [
                  ...(t.toolSteps ?? []),
                  {
                    id: String(d.step_id ?? `${Date.now()}`),
                    name: String(d.tool ?? "tool"),
                    detail: String(d.detail ?? "执行中…"),
                    status: "running",
                  },
                ],
              }));
            } else if (ev.event === "tool_result") {
              patchTurn((t) => ({
                ...t,
                toolSteps: (t.toolSteps ?? []).map((s, i, arr) =>
                  i === arr.length - 1
                    ? {
                        ...s,
                        detail: String(d.summary ?? d.detail ?? s.detail),
                        status: "done",
                        ms: typeof d.ms === "number" ? d.ms : s.ms,
                      }
                    : s,
                ),
                blockedLockedFields: Array.isArray(d.blocked_locked_fields)
                  ? (d.blocked_locked_fields as string[])
                  : t.blockedLockedFields,
              }));
            } else if (ev.event === "critic") {
              const crit = normalizeCritic(d.critic ?? d);
              if (crit) {
                patchTurn((t) => ({ ...t, critic: crit }));
              }
            } else if (ev.event === "variants_ready" && Array.isArray(d.variants)) {
              committedOrWaiting = true;
              const vars: VariantCandidate[] = (d.variants as Record<string, unknown>[]).map(
                (v, i) => ({
                  candidate_id: String(v.candidate_id ?? `var_${i}`),
                  label: String(v.label ?? `方案 ${i + 1}`),
                  style_hint: String(v.style_hint ?? ""),
                  recipe: canonicalizeRecipe(v.recipe),
                  critic: normalizeCritic(v.critic),
                }),
              );
              setActiveVariants(vars);
              setActiveVariantIndex(0);
              patchTurn((t) => ({
                ...t,
                text: String(d.summary ?? "已生成多组候选方案，点击或按 1/2/3 预览对比。"),
                variants: vars,
              }));
            } else if (ev.event === "committed") {
              committedOrWaiting = true;
              currentRunCommitted = true;
              const revRecipe = canonicalizeRecipe(d.recipe);
              const chips = diffRecipes(baseBefore, revRecipe, looks());
              const crit = normalizeCritic(d.critic);
              const parentId =
                typeof d.parent_revision_id === "string" ? d.parent_revision_id : syncedHeadId;
              const revId = String(d.revision_id ?? `rev_agent_${Date.now().toString(36)}`);
              const newRev: RevisionNode = {
                id: revId,
                parent_id: parentId,
                author_type: "agent",
                summary: String(d.summary ?? displayUserText),
                created_at: new Date().toISOString(),
                recipe: revRecipe,
                critic: crit,
                diff_chips: chips,
              };
              appendRevisionLocally(asset.id, newRev, true);
              localDraftRecipes.delete(asset.id);
              setRecipe(revRecipe);
              history.push(revRecipe);
              setHistoryTick((k) => k + 1);
              setIsLocallyModified(false);
              if (chips[0]) {
                setOpenSections((prev) => new Set([...prev, chips[0].section]));
              }
              setBlendPctByTurnId((prev) => ({ ...prev, [assistantId]: 100 }));
              patchTurn((t) => ({
                ...t,
                text: newRev.summary,
                diffChips: chips,
                critic: crit ?? t.critic,
                parentRevisionId: parentId,
                resultRevisionId: revId,
                baseRecipe: baseBefore,
                committedRecipe: revRecipe,
                blockedLockedFields: Array.isArray(d.blocked_locked_fields)
                  ? (d.blocked_locked_fields as string[])
                  : t.blockedLockedFields,
              }));
              scheduleRender(true);
            } else if (ev.event === "conflict") {
              committedOrWaiting = true;
              const agentRec = canonicalizeRecipe(d.recipe);
              const branchId = String(
                d.branch_revision_id ?? `rev_branch_${Date.now().toString(36)}`,
              );
              const crit = normalizeCritic(d.critic);
              appendRevisionLocally(
                asset.id,
                {
                  id: branchId,
                  parent_id: syncedHeadId,
                  author_type: "agent",
                  summary: `${displayUserText.slice(0, 18)}（平行分支）`,
                  created_at: new Date().toISOString(),
                  recipe: agentRec,
                  critic: crit,
                  is_branch_conflict: true,
                },
                false,
              );
              setRecipe(cloneRecipe(baseBefore));
              patchTurn((t) => ({
                ...t,
                text: String(d.message ?? "检测到同字段并发手调修改，AI 方案已存为平行分支。"),
                critic: crit ?? t.critic,
                conflict: {
                  branchRevisionId: branchId,
                  agentSummary: displayUserText,
                  agentRecipe: agentRec,
                  conflictingFields: Array.isArray(d.conflicting_fields)
                    ? (d.conflicting_fields as string[])
                    : ["tone"],
                },
              }));
            } else if (ev.event === "safe_abort") {
              const reason = String(
                d.reason ?? d.message ?? "物理门禁未通过，已安全中止且未污染版本历史。",
              );
              if (!currentRunCommitted) {
                setRecipe(cloneRecipe(baseBefore));
                scheduleRender(true);
              }
              patchTurn((t) => ({
                ...t,
                text: reason,
                critic: normalizeCritic(d.critic) ?? t.critic,
                isSafeAbort: true,
              }));
            } else if (ev.event === "done") {
              const doneQuota = normalizeQuota(d.quota ?? d);
              if (doneQuota) {
                setQuota(doneQuota);
              } else if (serverOnline()) {
                void api.getMe().then((me) => {
                  if (me.quota) setQuota(me.quota);
                }).catch(() => {});
              }
              const status = String(d.status ?? "");
              if (status === "failed" || (!committedOrWaiting && status === "cancelled")) {
                if (!currentRunCommitted) {
                  setRecipe(cloneRecipe(baseBefore));
                  scheduleRender(true);
                }
                if (status === "failed") {
                  const errText = String(d.error ?? "服务端处理异常");
                  const isQuotaErr = /quota|额度|402|insufficient/i.test(errText);
                  patchTurn((t) => ({
                    ...t,
                    text: isQuotaErr ? `月度额度不足：${errText}` : `执行失败：${errText}`,
                    isError: true,
                    isQuotaError: isQuotaErr,
                  }));
                }
              }
            }
          },
        });
      } catch (err) {
        // NEVER roll back recipe if SSE dropped AFTER `committed` was already received!
        if (!abort.signal.aborted && currentRunToken === runToken) {
          const isQuota402 =
            (err instanceof ApiError && err.status === 402) ||
            (err instanceof Error && /quota|额度|402|insufficient/i.test(err.message));
          if (isQuota402) {
            void api.getMe().then((me) => {
              if (me.quota) setQuota(me.quota);
            }).catch(() => {});
          }
          if (!currentRunCommitted) {
            setRecipe(cloneRecipe(baseBefore));
            scheduleRender(true);
            const msg = err instanceof Error ? err.message : "连接错误";
            patchTurn((t) => ({
              ...t,
              text: isQuota402 ? `月度额度不足（HTTP 402）：${msg}` : `执行中断：${msg}`,
              isError: true,
              isQuotaError: isQuota402,
            }));
            if (isQuota402) {
              showToast(`月度额度不足（HTTP 402）：${msg}`);
            }
          } else {
            showToast("调色结果已提交，流式连接已关闭");
          }
        }
      } finally {
        // Only clean up if this run is STILL the active run!
        if (currentRunToken === runToken) {
          currentRunToken = null;
          currentRunCommitted = false;
          activeRunAbort = null;
          activeRunId = null;
          activeRunBaseRecipe = null;
          window.clearTimeout(runningDelayTimer);
          setAgentRunning(false);
          setShowRunningVisual(false);
        }
      }
      return;
    }

    // Offline / Standalone Deterministic Tier 0a Fallback (checks cancellation token!)
    try {
      await new Promise((r) => setTimeout(r, 90));
      if (currentRunToken !== runToken || activeAssetId() !== asset.id) return;

      const res = runLocalDeterministicAgent(cleanPrompt, mode, baseBefore, activeLockedFields());
      if (res.variants && res.variants.length > 0) {
        setActiveVariants(res.variants);
        setActiveVariantIndex(0);
        setTurns((prev) => [
          ...prev,
          {
            id: assistantId,
            assetId: asset.id,
            role: "assistant",
            sourcePrompt: cleanPrompt,
            mode,
            text: res.summary,
            routeLabel: "Tier 1 · 多方案盲选",
            toolSteps: res.toolSteps.map((s, idx) => ({
              id: `st_${idx}`,
              name: s.name,
              detail: s.detail,
              status: "done",
              ms: s.ms,
            })),
            variants: res.variants,
            blockedLockedFields: res.blockedLockedFields,
            critic: res.critic,
          },
        ]);
        scheduleRender(true);
        return;
      }

      if (res.recipe) {
        const revId = `rev_agent_${Date.now().toString(36)}`;
        const newRev: RevisionNode = {
          id: revId,
          parent_id: asset.head_revision_id,
          author_type: "agent",
          summary: res.summary,
          created_at: new Date().toISOString(),
          recipe: res.recipe,
          critic: res.critic,
          diff_chips: res.diffChips,
        };
        appendRevisionLocally(asset.id, newRev, true);
        localDraftRecipes.delete(asset.id);
        setRecipe(res.recipe);
        history.push(res.recipe);
        setHistoryTick((k) => k + 1);
        setIsLocallyModified(false);
        if (res.diffChips[0]) {
          setOpenSections((prev) => new Set([...prev, res.diffChips[0].section]));
        }
        setBlendPctByTurnId((prev) => ({ ...prev, [assistantId]: 100 }));
        setTurns((prev) => [
          ...prev,
          {
            id: assistantId,
            assetId: asset.id,
            role: "assistant",
            sourcePrompt: cleanPrompt,
            mode,
            text: res.summary,
            routeLabel:
              mode === "baseline"
                ? "Tier 0a · 光学自动纠偏 (0 额度)"
                : "Tier 0a · 本地直通 (0 额度)",
            toolSteps: res.toolSteps.map((s, idx) => ({
              id: `st_${idx}`,
              name: s.name,
              detail: s.detail,
              status: "done",
              ms: s.ms,
            })),
            diffChips: res.diffChips,
            blockedLockedFields: res.blockedLockedFields,
            critic: res.critic,
            parentRevisionId: asset.head_revision_id,
            resultRevisionId: revId,
            baseRecipe: baseBefore,
            committedRecipe: res.recipe,
            tasteSuggestion: cleanPrompt.length >= 6 && cleanPrompt.length <= 28 ? cleanPrompt : null,
          },
        ]);
        scheduleRender(true);
      }
    } finally {
      if (currentRunToken === runToken) {
        currentRunToken = null;
        currentRunCommitted = false;
        activeRunBaseRecipe = null;
        window.clearTimeout(runningDelayTimer);
        setAgentRunning(false);
        setShowRunningVisual(false);
      }
    }
  };

  const handleAdoptVariant = async (variant: VariantCandidate) => {
    const asset = activeAsset();
    if (!asset) return;
    const prevRecipe = cloneRecipe(recipe());
    let nextRecipe = cloneRecipe(variant.recipe);
    let rev: RevisionNode;

    if (serverOnline() && asset.status !== "local_sample") {
      try {
        const res = await api.switchHead(asset.id, { candidate_id: variant.candidate_id });
        if (res.revision) {
          rev = res.revision;
          nextRecipe = cloneRecipe(rev.recipe);
        } else {
          rev = {
            id: res.head_revision_id || `rev_var_${Date.now().toString(36)}`,
            parent_id: asset.head_revision_id,
            author_type: "agent",
            summary: `采纳 ${variant.label}`,
            created_at: new Date().toISOString(),
            recipe: nextRecipe,
            critic: variant.critic,
            diff_chips: diffRecipes(prevRecipe, nextRecipe, looks()),
          };
        }
      } catch (err) {
        showToast(err instanceof Error ? err.message : "采纳方案失败");
        return;
      }
    } else {
      rev = {
        id: `rev_var_${Date.now().toString(36)}`,
        parent_id: asset.head_revision_id,
        author_type: "agent",
        summary: `采纳 ${variant.label}`,
        created_at: new Date().toISOString(),
        recipe: nextRecipe,
        critic: variant.critic,
        diff_chips: diffRecipes(prevRecipe, nextRecipe, looks()),
      };
    }

    appendRevisionLocally(asset.id, rev, true);
    localDraftRecipes.delete(asset.id);
    setRecipe(nextRecipe);
    history.push(nextRecipe);
    setHistoryTick((k) => k + 1);
    setIsLocallyModified(false);
    setActiveVariants([]);
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    scheduleRender(true);
    showToast(`已采纳并提交分支：${variant.label}`);
  };

  const handleResolveConflict = async (
    turnId: string,
    choice: "keep_mine" | "adopt_ai" | "branch",
  ) => {
    const asset = activeAsset();
    const turn = activeAssetTurns().find((t) => t.id === turnId);
    if (!turn?.conflict || !asset || turn.assetId !== asset.id) return;
    const cf = turn.conflict;

    if (choice === "adopt_ai") {
      if (serverOnline() && asset.status !== "local_sample" && cf.branchRevisionId) {
        try {
          await api.switchHead(asset.id, { revision_id: cf.branchRevisionId });
        } catch (err) {
          showToast(err instanceof Error ? err.message : "切换分支失败");
          return;
        }
      }
      setAssets((prev) =>
        prev.map((a) => (a.id === asset.id ? { ...a, head_revision_id: cf.branchRevisionId } : a)),
      );
      const next = cloneRecipe(cf.agentRecipe);
      localDraftRecipes.delete(asset.id);
      setRecipe(next);
      history.push(next);
      setHistoryTick((k) => k + 1);
      setIsLocallyModified(false);
      showToast("已采纳 AI 调色方案并切换当前 Head");
    } else if (choice === "branch") {
      showToast("AI 方案已保留为版本树平行分支，可随时对比或切换");
    } else {
      showToast("已保留您的本地手调版本");
    }

    setTurns((prev) => prev.map((t) => (t.id === turnId ? { ...t, conflict: null } : t)));
  };

  // ---- Honest Batch Wall Clustering, Propagation, Audit & Async ZIP Export ----
  const buildLocalBatchClusters = async () => {
    let list = assets();
    if (list.length < 2) {
      for (const s of BUILTIN_SAMPLES) {
        if (!assets().some((a) => a.sample_id === s.id)) {
          await handleLoadSample(s.id);
        }
      }
      list = assets();
    }

    const warmCluster: BatchCluster = {
      cluster_id: "cl_daylight",
      label: "自然暖光组 (离线示例)",
      anchor_asset_id: list[0]?.id ?? "",
      ev_std: 0.24,
      cct_std: 210,
      items: [],
    };
    const coolCluster: BatchCluster = {
      cluster_id: "cl_cool_arch",
      label: "高反差冷调组 (离线示例)",
      anchor_asset_id: "",
      ev_std: 0.31,
      cct_std: 185,
      items: [],
    };

    list.forEach((a, idx) => {
      const cct = a.cct ?? 5500 + (idx % 3) * 320 - 300;
      const ev = a.ev_bias ?? (idx % 2 === 0 ? -0.18 : 0.32);
      const target = cct >= 5400 ? warmCluster : coolCluster;
      const isAnchor = target.items.length === 0;
      if (isAnchor) target.anchor_asset_id = a.id;
      const dev = isAnchor
        ? 0.0
        : Math.min(0.95, Math.abs(ev) * 1.1 + Math.abs(cct - 5600) / 1800);
      target.items.push({
        asset_id: a.id,
        filename: a.filename,
        thumb_url: a.thumb_url,
        cluster_id: target.cluster_id,
        is_anchor: isAnchor,
        delta_ev: isAnchor ? 0 : ev,
        delta_cct: isAnchor ? 0 : cct - 5600,
        deviation_score: Number(dev.toFixed(2)),
        is_outlier: !isAnchor && dev > 0.45,
      });
    });

    const clusters = [warmCluster, coolCluster].filter((c) => c.items.length > 0);
    setBatchState({
      batch_id: `batch_local_${Date.now().toString(36)}`,
      project_id: activeProjectId(),
      clusters,
    });
  };

  const refreshAssetsByIds = async (assetIds: readonly string[]) => {
    if (!serverOnline() || assetIds.length === 0) return;
    const results = await Promise.all(
      assetIds.map((aid) => api.getAsset(aid).catch(() => null)),
    );
    const updatedMap = new Map<string, AssetSummary>();
    for (const full of results) {
      if (full) updatedMap.set(full.id, full);
    }
    if (updatedMap.size === 0) return;
    setAssets((prev) => prev.map((a) => updatedMap.get(a.id) ?? a));
    const curActive = activeAssetId();
    if (curActive && updatedMap.has(curActive) && !isLocallyModified()) {
      const fresh = updatedMap.get(curActive)!;
      const head = fresh.revisions.find((r) => r.id === fresh.head_revision_id);
      if (head) {
        const next = cloneRecipe(head.recipe);
        setRecipe(next);
        history.reset(next);
        setHistoryTick((k) => k + 1);
        scheduleRender(true);
      }
    }
  };

  const handleReclusterBatch = async () => {
    setBatchBusy(true);
    try {
      if (serverOnline()) {
        // Never silently fake local clusters on online server failure!
        const clustered = await api.clusterBatch(activeProjectId(), undefined, assets());
        const hydrated = await api.getBatch(clustered.batch_id, assets());
        setBatchState(hydrated);
        showToast("云端光照聚类已完成");
      } else {
        await buildLocalBatchClusters();
        showToast("离线示例光照分组已生成");
      }
    } catch (err) {
      showToast(err instanceof Error ? `光照聚类失败：${err.message}` : "光照聚类失败");
    } finally {
      setBatchBusy(false);
    }
  };

  const handleSetBatchAnchor = async (clusterId: string, assetId: string) => {
    const cur = batchState();
    if (!cur) return;
    const prevState = cur;
    const nextClusters = cur.clusters.map((cl) =>
      cl.cluster_id !== clusterId
        ? cl
        : {
            ...cl,
            anchor_asset_id: assetId,
            items: cl.items.map((item) => ({
              ...item,
              is_anchor: item.asset_id === assetId,
              delta_ev: item.asset_id === assetId ? 0 : item.delta_ev,
              delta_cct: item.asset_id === assetId ? 0 : item.delta_cct,
              is_outlier: item.asset_id === assetId ? false : item.is_outlier,
            })),
          },
    );
    setBatchState({ ...cur, clusters: nextClusters });

    if (serverOnline() && !cur.batch_id.startsWith("batch_local_")) {
      setBatchBusy(true);
      try {
        await api.updateBatchClusters(cur.batch_id, nextClusters);
        const refreshed = await api.getBatch(cur.batch_id, assets());
        setBatchState(refreshed);
        showToast("已更新该光照组锚点帧");
      } catch (err) {
        setBatchState(prevState);
        showToast(err instanceof Error ? `更新锚点失败：${err.message}` : "更新锚点失败");
      } finally {
        setBatchBusy(false);
      }
    }
  };

  const handlePropagateCluster = async (clusterId: string) => {
    const cur = batchState();
    if (!cur) return;
    const cluster = cur.clusters.find((c) => c.cluster_id === clusterId);
    if (!cluster) return;

    setBatchBusy(true);
    try {
      await ensureManualRevisionSynced("批量传播前保存锚点");

      if (serverOnline() && !cur.batch_id.startsWith("batch_local_")) {
        const anchorAsset = assets().find((a) => a.id === cluster.anchor_asset_id);
        const prop = await api.propagateBatch(cur.batch_id, {
          cluster_id: clusterId,
          anchor_asset_id: cluster.anchor_asset_id,
          anchor_revision_id: anchorAsset?.head_revision_id ?? undefined,
          adapt_exposure: true,
          adapt_wb: true,
          rebind_regions: true,
        });
        const refreshed = await api.getBatch(cur.batch_id, assets());
        setBatchState({
          ...refreshed,
          skipped_geometric_shapes: prop.skipped_geometric_shapes,
          audit_summary: prop.audit_summary ?? refreshed.audit_summary,
        });
        await refreshAssetsByIds(cluster.items.map((it) => it.asset_id));
        showToast("已将锚点风格自适应传播至整组（语义蒙版已逐图重绑定）");
      } else {
        // Offline mode: copy anchor recipe honestly WITHOUT fabricating variance convergence!
        const anchorAsset = assets().find((a) => a.id === cluster.anchor_asset_id);
        const anchorRec =
          (anchorAsset && localDraftRecipes.get(anchorAsset.id)) ??
          anchorAsset?.revisions.find((r) => r.id === anchorAsset.head_revision_id)?.recipe ??
          recipe();
        for (const it of cluster.items) {
          if (!it.is_anchor) {
            localDraftRecipes.set(it.asset_id, cloneRecipe(anchorRec));
          }
        }
        setBatchState({
          ...cur,
          clusters: cur.clusters.map((cl) =>
            cl.cluster_id !== clusterId
              ? cl
              : {
                  ...cl,
                  items: cl.items.map((it) => ({
                    ...it,
                    recipe: cloneRecipe(anchorRec),
                  })),
                },
          ),
        });
        showToast("离线模式已复制锚点配方至组内各图（自适应 EV/WB 与蒙版重绑定需连接服务端）");
      }
    } catch (err) {
      showToast(err instanceof Error ? `批量传播失败：${err.message}` : "批量传播失败");
    } finally {
      setBatchBusy(false);
    }
  };

  const handleAuditBatch = async () => {
    const cur = batchState();
    if (!cur) return;
    if (!serverOnline() || cur.batch_id.startsWith("batch_local_")) {
      showToast("AI 离群帧视觉抽检与自动修补需要连接云端服务端引擎");
      return;
    }

    setBatchBusy(true);
    try {
      const res = await api.auditBatch(cur.batch_id, cur.clusters[0]?.cluster_id);
      const refreshed = await api.getBatch(cur.batch_id, assets());
      setBatchState({
        ...refreshed,
        audit_summary: res.audit_summary,
        contact_sheet_url: res.contact_sheet_url ?? refreshed.contact_sheet_url,
        repaired_count: res.repaired_count,
        applied: res.applied,
      });
      const allIds = refreshed.clusters.flatMap((cl) => cl.items.map((it) => it.asset_id));
      await refreshAssetsByIds(allIds);
      const repairedNote = res.repaired_count > 0 ? `（已自动修补 ${res.repaired_count} 帧）` : "";
      showToast(`${res.audit_summary}${repairedNote}`);
    } catch (err) {
      showToast(err instanceof Error ? `离群帧抽检失败：${err.message}` : "离群帧抽检失败");
    } finally {
      setBatchBusy(false);
    }
  };

  const handleBatchExport = async () => {
    const cur = batchState();
    if (!cur) return;

    if (serverOnline() && !cur.batch_id.startsWith("batch_local_")) {
      setBatchBusy(true);
      try {
        const job = await api.exportBatch(cur.batch_id, { format: "jpeg", quality: 94 });
        setBatchExportJob(job);
        showToast("已启动批量 ZIP 导出任务…");

        const poll = async () => {
          try {
            const st = await api.getExportJob(job.job_id);
            setBatchExportJob(st);
            if (st.status === "running") {
              batchExportPollTimer = window.setTimeout(poll, 800);
            } else {
              setBatchBusy(false);
              if (st.status === "done" && st.download_url) {
                const blob = await api.downloadSignedUrl(st.download_url);
                triggerDownload(blob, st.output_filename);
                showToast(`批量导出完成：${st.output_filename}`);
              } else if (st.status === "failed") {
                showToast(`批量导出失败：${st.error_msg ?? ""}`);
              }
            }
          } catch (err) {
            setBatchBusy(false);
            showToast(err instanceof Error ? `轮询批量导出状态失败：${err.message}` : "导出状态轮询失败");
          }
        };
        batchExportPollTimer = window.setTimeout(poll, 700);
      } catch (err) {
        setBatchBusy(false);
        showToast(err instanceof Error ? err.message : "批量导出启动失败");
      }
      return;
    }

    const payload = {
      batch_id: cur.batch_id,
      exported_at: new Date().toISOString(),
      clusters: cur.clusters,
    };
    triggerDownload(
      new Blob([JSON.stringify(payload, null, 2)], { type: "application/json" }),
      `kroma_batch_${cur.batch_id}.json`,
    );
    showToast("离线模式已导出批量配方清单 JSON（连接服务端可导出全分辨率 ZIP）");
  };

  // ---- Export Handler (Clears Variant Preview, Syncs Manual Revision & Sends Explicit Recipe!) ----
  const handleExport = async (params: ExportAssetParams) => {
    const asset = activeAsset();
    if (!asset) return;
    setActiveVariantIndex(null);
    setMultiUpMode("off");

    const stem = asset.filename.replace(/\.[^.]+$/, "");
    const rec = cloneRecipe(recipe());
    setExporting(true);

    try {
      if (serverOnline() && asset.status !== "local_sample") {
        const syncedRevId = await ensureManualRevisionSynced("导出前手调快照");
        const blob = await api.exportAsset(asset.id, {
          ...params,
          revision_id: syncedRevId,
          recipe: rec,
        });
        const ext = params.format === "jpeg" ? "jpg" : params.format;
        triggerDownload(blob, `${stem}_kroma.${ext}`);
        setExportDialogOpen(false);
        showToast(`导出完成：${stem}_kroma.${ext}`);
        return;
      }

      if (params.format === "json") {
        const blob = new Blob([JSON.stringify(rec, null, 2)], { type: "application/json" });
        triggerDownload(blob, `${stem}_recipe_v2.json`);
      } else if (params.format === "xmp") {
        const { xmp } = generateClientXmpText(rec);
        const blob = new Blob([xmp], { type: "application/rdf+xml" });
        triggerDownload(blob, `${stem}.xmp`);
      } else if (params.format === "cube") {
        const text = generateClientCubeText(rec, `${stem} Kroma Look`, 33);
        const blob = new Blob([text], { type: "text/plain" });
        triggerDownload(blob, `${stem}_33.cube`);
      } else if (engine) {
        const blob = await engine.exportToBlob(
          rec,
          params.format,
          (params.quality ?? 94) / 100,
          params.max_edge ?? undefined,
        );
        const ext = params.format === "jpeg" ? "jpg" : "png";
        triggerDownload(blob, `${stem}_kroma.${ext}`);
      }
      setExportDialogOpen(false);
      showToast(`已导出 ${params.format.toUpperCase()} 文件`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : "导出失败");
    } finally {
      setExporting(false);
    }
  };

  // Awaits server persistence before updating state/localStorage so TasteDialog shows real errors!
  const handleSaveTaste = async (content: string, scope: "tenant" | "project"): Promise<void> => {
    const pid = activeProjectId();
    const tid = currentTenantId();
    if (serverOnline()) {
      const saved = await api.updateTaste({
        scope,
        project_id: scope === "project" ? pid : null,
        content,
      });
      if (saved.scope === "tenant") {
        setTasteTenantContent(saved.content);
        writeStoredTaste(tid, "tenant", saved.content);
      } else {
        setTasteProjectContent(saved.content);
        writeStoredTaste(tid, "project", saved.content, pid);
      }
      setTasteScope(saved.scope);
    } else {
      if (scope === "tenant") {
        setTasteTenantContent(content);
        writeStoredTaste(tid, "tenant", content);
      } else {
        setTasteProjectContent(content);
        writeStoredTaste(tid, "project", content, pid);
      }
      setTasteScope(scope);
    }
    showToast("审美偏好记忆卡已更新");
  };

  return (
    <div class="kr-app-shell">
      <TopBar
        projects={projects()}
        activeProjectId={activeProjectId()}
        serverOnline={serverOnline()}
        serverReachable={serverReachable()}
        authenticatedEmail={authSession()?.email ?? null}
        quota={quota()}
        workspaceMode={workspaceMode()}
        canUndo={canUndo()}
        canRedo={canRedo()}
        leftOpen={leftOpen()}
        rightOpen={rightOpen()}
        hasActiveAsset={Boolean(activeAsset())}
        onSelectProject={(pid) => void loadProjectWorkspace(pid)}
        onCreateProject={async (name) => {
          if (serverOnline()) {
            try {
              const p = await api.createProject(name);
              setProjects((prev) => [...prev, p]);
              await loadProjectWorkspace(p.id);
              return;
            } catch (err) {
              showToast(err instanceof Error ? `创建项目失败：${err.message}` : "创建项目失败");
              return;
            }
          }
          const localP: ProjectSummary = {
            id: `proj_${Date.now().toString(36)}`,
            name,
            created_at: new Date().toISOString(),
            asset_count: 0,
          };
          setProjects((prev) => [...prev, localP]);
          void loadProjectWorkspace(localP.id);
        }}
        onUploadFiles={handleUploadFiles}
        onChangeMode={(m) => {
          setWorkspaceMode(m);
          if (m === "batch" && !batchState()) {
            void handleReclusterBatch();
          }
          if (m === "single") {
            queueMicrotask(() => scheduleRender(false));
          }
        }}
        onUndo={handleUndo}
        onRedo={handleRedo}
        onToggleLeft={toggleLeftPanel}
        onToggleRight={toggleRightPanel}
        onOpenExport={() => {
          setActiveVariantIndex(null);
          setMultiUpMode("off");
          setExportDialogOpen(true);
        }}
        onOpenLogin={() => setLoginDialogOpen(true)}
        onLogout={() => void handleLogout()}
      />

      {/* Main 4-Tier Responsive Workspace */}
      <div
        class="kr-workspace"
        classList={{
          "is-batch-mode": workspaceMode() === "batch",
          "is-left-closed": !leftOpen(),
          "is-right-closed": !rightOpen(),
          "is-drawer-bp": isDrawerBreakpoint(),
          "is-mobile-bp": isMobileBreakpoint(),
        }}
      >
        {/* Left Collapsed Rail */}
        <Show when={workspaceMode() === "single" && !leftOpen() && !isMobileBreakpoint()}>
          <div class="kr-collapsed-rail is-left">
            <button
              type="button"
              class="kr-rail-btn"
              onClick={toggleLeftPanel}
              title="展开 AI 协作面板 ([)"
              aria-label="展开左侧 AI 协作面板"
            >
              <PanelLeftIcon size={16} />
              <span class="kr-rail-label">AI</span>
            </button>
          </div>
        </Show>

        {/* Left Panel: AgentPanel */}
        <Show
          when={
            workspaceMode() === "single" &&
            ((!isMobileBreakpoint() && leftOpen()) ||
              (isMobileBreakpoint() && mobileTab() === "agent"))
          }
        >
          <AgentPanel
            turns={activeAssetTurns()}
            blendPctByTurnId={blendPctByTurnId()}
            blendableTurnId={blendableTurnId()}
            tasteSummary={tasteDisplaySummary()}
            lockedFields={activeLockedFields()}
            localOps={displayedRecipe().local_ops}
            serverOnline={serverOnline()}
            quota={quota()}
            isRunning={agentRunning()}
            showRunningVisual={showRunningVisual()}
            activeVariantIndex={activeVariantIndex()}
            multiUpMode={multiUpMode()}
            hasActiveAsset={Boolean(activeAsset())}
            refImage={refImage()}
            onOpenTaste={() => setTasteDialogOpen(true)}
            onQuickSaveTaste={(snippet) => {
              const targetScope = tasteScope();
              const cur = (
                targetScope === "tenant" ? tasteTenantContent() : tasteProjectContent()
              ).trim();
              const next = cur ? `${cur}；${snippet}` : snippet;
              void handleSaveTaste(next.slice(0, 600), targetScope).catch((err) =>
                showToast(err instanceof Error ? `保存偏好失败：${err.message}` : "保存偏好失败"),
              );
            }}
            onSubmitPrompt={handleSubmitPrompt}
            onCancelRun={cancelAgentRun}
            onAttachRefImage={(f) => void handleAttachRefImage(f)}
            onClearRefImage={() => {
              const cur = refImage();
              if (cur?.thumbUrl.startsWith("blob:")) URL.revokeObjectURL(cur.thumbUrl);
              setRefImage(null);
            }}
            onUnlockField={(key) => void handleToggleLock(key)}
            onRetryUnlocked={async (blockedKeys, promptText, runMode) => {
              const asset = activeAsset();
              if (!asset || agentRunning()) return;
              const prevLocks = [...asset.locked_fields];
              const unlocked = prevLocks.filter((k) => !blockedKeys.includes(k));
              setAssets((prev) =>
                prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: unlocked } : a)),
              );
              if (serverOnline() && asset.status !== "local_sample") {
                try {
                  const persisted = await api.updateLocks(asset.id, unlocked);
                  setAssets((prev) =>
                    prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: persisted } : a)),
                  );
                } catch (err) {
                  setAssets((prev) =>
                    prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: prevLocks } : a)),
                  );
                  showToast(
                    err instanceof Error ? `解锁失败，已中止重试：${err.message}` : "解锁失败，已中止重试",
                  );
                  return;
                }
              }
              await handleSubmitPrompt(promptText, runMode);
            }}
            onBlendTurn={handleBlendTurn}
            onCommitBlend={commitManualEdit}
            onHoverDiffChip={setHoveredMaskRegion}
            onClickDiffChip={handleClickDiffChip}
            onPreviewVariant={(idx) => {
              setMultiUpMode("off");
              setActiveVariantIndex(idx);
            }}
            onAdoptVariant={handleAdoptVariant}
            onToggleMultiUp={(m) => {
              setMultiUpMode(m);
              scheduleRender(false);
            }}
            onResolveConflict={(tid, choice) => void handleResolveConflict(tid, choice)}
            renderVariantThumb={(rec, canvas) => {
              engine?.renderThumbnailTo2DCanvas(rec, canvas, 160, 106, true);
            }}
          />
        </Show>

        {/* Center Protagonist Stage (Always mounted to preserve single WebGL2 Context) */}
        <div
          class="kr-stage-host"
          classList={{
            "is-hidden-stage": workspaceMode() === "batch",
            "is-mobile-full": isMobileBreakpoint() && mobileTab() === "revisions",
          }}
        >
          <DarkroomStage
            canvasRef={(el) => {
              stageCanvasEl = el;
            }}
            hasAsset={Boolean(activeAsset())}
            assets={assets()}
            activeAssetId={activeAssetId()}
            revisions={activeRevisions()}
            headRevisionId={activeAsset()?.head_revision_id ?? null}
            beforeRevisionId={beforeRevisionId()}
            isLocallyModified={isLocallyModified()}
            agentRunning={showRunningVisual()}
            showBatchReturn={openedFromBatch()}
            refOverlayUrl={refImage()?.thumbUrl ?? null}
            showRefHold={showRefHold()}
            zoom={zoom()}
            panX={panX()}
            panY={panY()}
            splitMode={splitMode()}
            splitPos={splitPos()}
            splitSwap={splitSwap()}
            showOriginalHold={showOriginalHold()}
            showZebra={showZebra()}
            maskOverlayActive={maskOverlayActive()}
            activeMaskRegion={activeMaskRegion()}
            maskOverlayStyle={maskOverlayStyle()}
            backdropTone={backdropTone()}
            cropMode={cropMode()}
            geometry={displayedRecipe().geometry}
            activeVariants={activeVariants()}
            activeVariantIndex={activeVariantIndex()}
            multiUpMode={multiUpMode()}
            trayOpen={isMobileBreakpoint() ? mobileTab() === "revisions" : trayOpen()}
            trayTab={trayTab()}
            onUploadFiles={handleUploadFiles}
            onLoadSample={(sid) => void handleLoadSample(sid)}
            onSelectAsset={(id) => void selectAssetById(id)}
            onSwitchRevision={handleSwitchRevision}
            onSetBeforeRevision={(revId) => {
              setBeforeRevisionId(revId);
              if (revId && splitMode() === "off") setSplitMode("vertical");
              scheduleRender(false);
            }}
            onReturnToBatch={() => {
              setOpenedFromBatch(false);
              setWorkspaceMode("batch");
            }}
            onSetZoomPan={(z, px, py) => {
              setZoom(z);
              setPanX(px);
              setPanY(py);
            }}
            onToggleSplit={() => setSplitMode((m) => (m === "off" ? "vertical" : "off"))}
            onSetSplitMode={setSplitMode}
            onSetSplitPos={setSplitPos}
            onToggleSplitSwap={() => setSplitSwap((v) => !v)}
            onSetOriginalHold={setShowOriginalHold}
            onToggleZebra={() => setShowZebra((v) => !v)}
            onToggleMaskOverlay={() => setMaskOverlayActive((v) => !v)}
            onCycleMaskStyle={() => {
              setMaskOverlayActive(true);
              setMaskOverlayStyle((s) => ((s + 1) % 3) as MaskOverlayStyle);
            }}
            onSetBackdropTone={setBackdropTone}
            onToggleCropMode={() => setCropMode((v) => !v)}
            onChangeGeometry={(geo) => {
              const next = cloneRecipe(recipe());
              next.geometry = geo;
              applyManualRecipe(next, "geometry");
            }}
            onCommitGeometry={commitManualEdit}
            onSelectMultiUpVariant={(i) => setActiveVariantIndex(i)}
            onExitMultiUp={() => setMultiUpMode("off")}
            onAdoptVariant={handleAdoptVariant}
            onToggleTray={() => setTrayOpen((v) => !v)}
            onSetTrayTab={setTrayTab}
          />
        </div>

        {/* Batch Lightbox Wall Mode */}
        <Show when={workspaceMode() === "batch"}>
          <BatchWall
            batch={batchState()}
            busy={batchBusy()}
            exportJob={batchExportJob()}
            onRecluster={() => void handleReclusterBatch()}
            onSetAnchor={(cid, aid) => void handleSetBatchAnchor(cid, aid)}
            onPropagateCluster={(cid) => void handlePropagateCluster(cid)}
            onAuditBatch={() => void handleAuditBatch()}
            onBatchExport={() => void handleBatchExport()}
            onDownloadExportZip={async (url, filename) => {
              try {
                const blob = await api.downloadSignedUrl(url);
                triggerDownload(blob, filename);
              } catch (err) {
                showToast(err instanceof Error ? err.message : "下载 ZIP 失败");
              }
            }}
            onOpenAssetInDarkroom={(assetId) => {
              setOpenedFromBatch(true);
              setWorkspaceMode("single");
              void selectAssetById(assetId);
            }}
          />
        </Show>

        {/* Right Panel: GradingPanel */}
        <Show
          when={
            workspaceMode() === "single" &&
            ((!isMobileBreakpoint() && rightOpen()) ||
              (isMobileBreakpoint() && mobileTab() === "grading"))
          }
        >
          <GradingPanel
            hasAsset={Boolean(activeAsset())}
            recipe={displayedRecipe()}
            looks={looks()}
            regions={activeAsset()?.regions ?? []}
            telemetry={telemetry()}
            critic={activeCritic()}
            previewingVariantLabel={previewingVariant()?.label ?? null}
            isLocallyModified={isLocallyModified()}
            lockedFields={activeLockedFields()}
            agentRunning={agentRunning()}
            openSections={openSections()}
            highlightControlId={highlightControlId()}
            focusWheelZone={focusWheelZone()}
            focusHslBand={focusHslBand()}
            focusLocalOpId={focusLocalOpId()}
            degradedWebGL={degradedWebGL()}
            onToggleSection={(sec) => {
              setOpenSections((prev) => {
                const next = new Set(prev);
                if (next.has(sec)) next.delete(sec);
                else next.add(sec);
                return next;
              });
            }}
            onChangeRecipe={applyManualRecipe}
            onCommitManualEdit={commitManualEdit}
            onSaveLocalRevision={handleSaveLocalRevision}
            onToggleLock={handleToggleLock}
            onResetSection={handleResetSection}
            onHoverRegionMask={setHoveredMaskRegion}
            onImportCustomCube={handleImportCustomCube}
            onDeleteCustomLook={(id) => void handleDeleteCustomLook(id)}
          />
        </Show>

        {/* Right Collapsed Rail */}
        <Show when={workspaceMode() === "single" && !rightOpen() && !isMobileBreakpoint()}>
          <div class="kr-collapsed-rail is-right">
            <button
              type="button"
              class="kr-rail-btn"
              onClick={toggleRightPanel}
              title="展开调色参数面板 (])"
              aria-label="展开右侧调色参数面板"
            >
              <PanelRightIcon size={16} />
              <span class="kr-rail-label">调色</span>
            </button>
          </div>
        </Show>

        {/* Mobile Bottom 3-Segment Switcher (< 960px, safe-area aware, pinned to bottom via order: 3) */}
        <Show when={workspaceMode() === "single" && isMobileBreakpoint()}>
          <nav class="kr-mobile-nav" aria-label="移动端暗房面板切换">
            {(
              [
                ["agent", "Agent"],
                ["grading", "调色"],
                ["revisions", "版本"],
              ] as const
            ).map(([t, lbl]) => (
              <button
                type="button"
                class="kr-mobile-nav-btn"
                classList={{ "is-active": mobileTab() === t }}
                onClick={() => setMobileTab(t)}
              >
                {lbl}
              </button>
            ))}
          </nav>
        </Show>
      </div>

      {/* Native <dialog> Modals */}
      <LoginDialog
        open={loginDialogOpen()}
        initialError={loginInitialError()}
        onClose={() => setLoginDialogOpen(false)}
        onLogin={handlePasswordLogin}
      />

      <ExportDialog
        open={exportDialogOpen()}
        filename={activeAsset()?.filename ?? "未命名照片"}
        recipe={recipe()}
        exporting={exporting()}
        degradedLocalRaster={
          degradedWebGL() && (!serverOnline() || activeAsset()?.status === "local_sample")
        }
        onClose={() => setExportDialogOpen(false)}
        onExport={handleExport}
      />

      <TasteDialog
        open={tasteDialogOpen()}
        tenantContent={tasteTenantContent()}
        projectContent={tasteProjectContent()}
        scope={tasteScope()}
        onClose={() => setTasteDialogOpen(false)}
        onSave={handleSaveTaste}
      />

      {/* Non-blocking Darkroom Status Toast (top-center of stage, never blocks bottom tray) */}
      <Show when={toast()}>
        {(msg) => (
          <div class="kr-toast" role="status" aria-live="polite">
            {msg()}
          </div>
        )}
      </Show>
    </div>
  );
}

export default App;
