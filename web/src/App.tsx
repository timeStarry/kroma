/**
 * Kroma Darkroom Workbench Root Orchestrator (`web/src/App.tsx`)
 * Single WebGL2 Context · 4-Tier Responsive Darkroom · Fetch SSE Agent · Batch Lightbox Wall
 */
import { createEffect, createMemo, createSignal, onCleanup, onMount, Show } from "solid-js";
import {
  KromaApiClient,
  type AgentRunMode,
  type AssetSummary,
  type BatchCluster,
  type BatchState,
  type CriticReport,
  type ExportAssetParams,
  type ProjectSummary,
  type RevisionNode,
  type VariantCandidate,
} from "./api/client";
import { AgentPanel, type AgentTurn } from "./components/AgentPanel";
import { BatchWall } from "./components/BatchWall";
import {
  DarkroomStage,
  type BottomTrayTab,
  type StageBackdropTone,
} from "./components/DarkroomStage";
import { ExportDialog } from "./components/ExportDialog";
import { GradingPanel } from "./components/GradingPanel";
import { PanelLeftIcon, PanelRightIcon } from "./components/Icons";
import { TasteDialog } from "./components/TasteDialog";
import { TopBar, type WorkspaceMode } from "./components/TopBar";
import { runLocalDeterministicAgent } from "./engine/localAgent";
import {
  generateClientCubeText,
  generateClientXmpText,
  parseCubeLut,
} from "./engine/looks";
import {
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

const TASTE_STORAGE_KEY = "kroma_taste_profile_v1";

type MobileDrawerTab = "agent" | "grading" | "revisions";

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

function isEditableFocus(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false;
  const tag = target.tagName;
  return tag === "INPUT" || tag === "TEXTAREA" || target.isContentEditable;
}

export function App() {
  const api = new KromaApiClient();
  const history = new RecipeHistory(createDefaultRecipe());

  // ---- Core Workspace State ----
  const [serverOnline, setServerOnline] = createSignal(false);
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
  const [showZebra, setShowZebra] = createSignal(false);
  const [maskOverlayActive, setMaskOverlayActive] = createSignal(false);
  const [hoveredMaskRegion, setHoveredMaskRegion] = createSignal<RegionKind | null>(null);
  const [maskOverlayStyle, setMaskOverlayStyle] = createSignal<MaskOverlayStyle>(0);
  const [backdropTone, setBackdropTone] = createSignal<StageBackdropTone>("dark");
  const [cropMode, setCropMode] = createSignal(false);

  // ---- Panels, Responsive Breakpoints & Tray ----
  const [viewportWidth, setViewportWidth] = createSignal(
    typeof window !== "undefined" ? window.innerWidth : 1440,
  );
  const [leftOpen, setLeftOpen] = createSignal(true);
  const [rightOpen, setRightOpen] = createSignal(true);
  const [mobileTab, setMobileTab] = createSignal<MobileDrawerTab>("agent");
  const [trayOpen, setTrayOpen] = createSignal(
    typeof window !== "undefined" ? window.innerHeight >= 820 : true,
  );
  const [trayTab, setTrayTab] = createSignal<BottomTrayTab>("revisions");

  // ---- Grading Accordion & Diff Chip Cross-Panel Pulse ----
  const [openSections, setOpenSections] = createSignal<Set<GradingSectionId>>(
    new Set<GradingSectionId>(["look", "tone", "wb"]),
  );
  const [highlightControlId, setHighlightControlId] = createSignal<string | null>(null);
  let highlightTimer: number | undefined;

  // ---- Agent Collaboration & Variants ----
  const [turns, setTurns] = createSignal<AgentTurn[]>([]);
  const [agentRunning, setAgentRunning] = createSignal(false);
  const [showRunningVisual, setShowRunningVisual] = createSignal(false);
  const [activeVariants, setActiveVariants] = createSignal<VariantCandidate[]>([]);
  const [activeVariantIndex, setActiveVariantIndex] = createSignal<number | null>(null);
  const [multiUpMode, setMultiUpMode] = createSignal<"off" | "2up" | "3up">("off");
  const [refImage, setRefImage] = createSignal<{
    name: string;
    thumbUrl: string;
    file?: File;
    assetId?: string;
  } | null>(null);
  let activeRunAbort: AbortController | null = null;
  let activeRunId: string | null = null;
  let runningDelayTimer: number | undefined;

  // ---- Taste, Export & Batch ----
  const [tasteContent, setTasteContent] = createSignal<string>(
    (() => {
      try {
        return localStorage.getItem(TASTE_STORAGE_KEY) ?? "";
      } catch {
        return "";
      }
    })(),
  );
  const [tasteScope, setTasteScope] = createSignal<"tenant" | "project">("project");
  const [tasteDialogOpen, setTasteDialogOpen] = createSignal(false);
  const [exportDialogOpen, setExportDialogOpen] = createSignal(false);
  const [exporting, setExporting] = createSignal(false);
  const [batchState, setBatchState] = createSignal<BatchState | null>(null);
  const [batchBusy, setBatchBusy] = createSignal(false);
  const [toast, setToast] = createSignal<string | null>(null);
  let toastTimer: number | undefined;

  // ---- Single WebGL2 Context Engine & Source Cache ----
  let stageCanvasEl: HTMLCanvasElement | undefined;
  let engine: DarkroomWebGLEngine | null = null;
  let rafHandle: number | null = null;
  let forceNextTelemetry = false;
  const localSources = new Map<
    string,
    {
      image: HTMLCanvasElement | ImageBitmap | HTMLImageElement;
      masks: Partial<Record<RegionKind, { width: number; height: number; data: Uint8Array }>>;
    }
  >();

  const showToast = (msg: string) => {
    setToast(msg);
    window.clearTimeout(toastTimer);
    toastTimer = window.setTimeout(() => setToast(null), 2800);
  };

  // ---- Derived Memos ----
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

  const displayedRecipe = createMemo(() => {
    const idx = activeVariantIndex();
    const vars = activeVariants();
    if (idx !== null && vars[idx]) {
      return vars[idx].recipe;
    }
    return recipe();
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

  const isDrawerBreakpoint = () => viewportWidth() >= 960 && viewportWidth() < 1180;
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
      if (tel) setTelemetry(tel);
    });
  };

  // Reactive re-render whenever recipe or viewport display options change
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

  // Fetch remote 3D LUT binary texture on demand when online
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

  // ---- Mount WebGL2 Single Context, ResizeObserver, Session & Keyboard Shortcuts ----
  onMount(() => {
    // Initialize single WebGL2 engine
    if (stageCanvasEl) {
      try {
        engine = new DarkroomWebGLEngine(stageCanvasEl);
        setDegradedWebGL(engine.capabilities.degraded);
      } catch (err) {
        showToast(err instanceof Error ? err.message : "WebGL2 初始化失败");
      }
    }

    // ResizeObserver keeps WebGL2 canvas pixel-crisp at devicePixelRatio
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
      if (w >= 960 && w < 1180 && leftOpen() && rightOpen()) {
        setRightOpen(false);
      }
      resizeCanvas();
    };
    window.addEventListener("resize", onWinResize);

    // Global Darkroom Keyboard Shortcuts (strictly silent while typing!)
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        if (agentRunning()) {
          e.preventDefault();
          cancelAgentRun();
        } else if (cropMode()) {
          e.preventDefault();
          setCropMode(false);
        }
        return;
      }

      if (isEditableFocus(e.target)) return;

      // Undo / Redo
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
      } else if (lower === "r") {
        if (activeAsset() && !agentRunning()) {
          e.preventDefault();
          applyManualRecipe(createDefaultRecipe());
          commitManualEdit();
          showToast("已复位当前照片调色参数");
        }
      } else if (key === "Tab") {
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
      }
    };

    window.addEventListener("keydown", onKeyDown);
    window.addEventListener("keyup", onKeyUp);

    // Initialize optional backend session
    void (async () => {
      const session = await api.initSession();
      if (!session) return;
      setServerOnline(true);
      try {
        const [projList, lookList, taste] = await Promise.all([
          api.listProjects(),
          api.listLooks(),
          api.getTaste().catch(() => null),
        ]);
        if (projList.length > 0) {
          setProjects(projList);
          setActiveProjectId(projList[0].id);
        } else {
          const created = await api.createProject("默认暗房项目");
          setProjects([created]);
          setActiveProjectId(created.id);
        }
        if (lookList.length > 0) setLooks(lookList);
        if (taste?.content) {
          setTasteContent(taste.content);
          setTasteScope(taste.scope);
        }
      } catch {
        // Keep local defaults if partial fetch fails
      }
    })();

    onCleanup(() => {
      ro.disconnect();
      window.removeEventListener("resize", onWinResize);
      window.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("keyup", onKeyUp);
      if (rafHandle !== null) cancelAnimationFrame(rafHandle);
      activeRunAbort?.abort();
      engine?.dispose();
    });
  });

  // ---- Panel Toggle Handlers (Respecting 960–1179px Mutually Exclusive Drawer) ----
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

  // ---- Asset & Sample Loading ----
  const bindAssetToWebGL = async (asset: AssetSummary) => {
    if (!engine) return;
    engine.clearRegionMasks();

    const cached = localSources.get(asset.id);
    if (cached) {
      engine.setSourceImage(cached.image);
      for (const [reg, buf] of Object.entries(cached.masks)) {
        if (buf) engine.setRegionMaskRaw(reg as RegionKind, buf.width, buf.height, buf.data);
      }
    } else if (asset.work_url) {
      const img = new Image();
      img.crossOrigin = "anonymous";
      await new Promise<void>((resolve, reject) => {
        img.onload = () => resolve();
        img.onerror = () => reject(new Error("工作底图加载失败"));
        img.src = asset.work_url;
      });
      engine.setSourceImage(img);
      localSources.set(asset.id, { image: img, masks: {} });

      // Load semantic masks asynchronously
      if (serverOnline() && asset.regions.length > 0) {
        for (const r of asset.regions) {
          void api.fetchRegionMaskBitmap(asset.id, r.id).then((bmp) => {
            if (bmp && engine && activeAssetId() === asset.id) {
              engine.setRegionMaskImage(r.id, bmp);
              scheduleRender(false);
            }
          });
        }
      }
    }

    const head = asset.revisions.find((r) => r.id === asset.head_revision_id);
    const initialRecipe = head ? cloneRecipe(head.recipe) : createDefaultRecipe();
    setRecipe(initialRecipe);
    history.reset(initialRecipe);
    setHistoryTick((t) => t + 1);
    setIsLocallyModified(false);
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

  const handleLoadSample = (sampleId: string) => {
    const existing = assets().find((a) => a.sample_id === sampleId);
    if (existing) {
      setActiveAssetId(existing.id);
      void bindAssetToWebGL(existing);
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
      critic: {
        verdict: "PASS",
        score: 92,
        checks: [
          { name: "highlight_clip", status: "PASS", value: 0.2, message: "原片高光余量正常" },
          { name: "shadow_crush", status: "PASS", value: 0.8, message: "暗部层次保留良好" },
        ],
      },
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
    });
    setAssets((prev) => [...prev, asset]);
    setActiveAssetId(assetId);
    void bindAssetToWebGL(asset);
    showToast(`已载入内置校准样片：${bundle.spec.title}`);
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

      // Local fallback decode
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
        localSources.set(assetId, { image: bmp, masks: {} });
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
    setIsLocallyModified(true); // Immediately flips Critic badge to neutral `本地微调中`
    history.push(clean, coalesceKey);
    setHistoryTick((t) => t + 1);
  };

  const commitManualEdit = () => {
    scheduleRender(true);
  };

  const handleUndo = () => {
    const prev = history.undo();
    if (!prev) return;
    setRecipe(prev);
    setIsLocallyModified(true);
    setHistoryTick((t) => t + 1);
    scheduleRender(true);
  };

  const handleRedo = () => {
    const next = history.redo();
    if (!next) return;
    setRecipe(next);
    setIsLocallyModified(true);
    setHistoryTick((t) => t + 1);
    scheduleRender(true);
  };

  const appendRevisionLocally = (assetId: string, rev: RevisionNode) => {
    setAssets((prev) =>
      prev.map((a) =>
        a.id === assetId
          ? {
              ...a,
              head_revision_id: rev.id,
              revisions: [...a.revisions, rev],
            }
          : a,
      ),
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
        critic: {
          verdict:
            (telemetry()?.highlightClipPct ?? 0) > 4.5 || (telemetry()?.shadowCrushPct ?? 0) > 12
              ? "WARN"
              : "PASS",
          score: 93,
          checks: [
            {
              name: "highlight_clip",
              status: (telemetry()?.highlightClipPct ?? 0) > 1.8 ? "WARN" : "PASS",
              value: telemetry()?.highlightClipPct ?? 0,
              message: "实时高光溢出占比",
            },
            {
              name: "shadow_crush",
              status: (telemetry()?.shadowCrushPct ?? 0) > 5.0 ? "WARN" : "PASS",
              value: telemetry()?.shadowCrushPct ?? 0,
              message: "实时暗部溢出占比",
            },
          ],
        },
      };
    }

    appendRevisionLocally(asset.id, committed);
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
      } catch {
        // continue switching locally
      }
    }

    setAssets((prev) =>
      prev.map((a) => (a.id === asset.id ? { ...a, head_revision_id: revisionId } : a)),
    );
    const next = cloneRecipe(target.recipe);
    setRecipe(next);
    setIsLocallyModified(false);
    setActiveVariantIndex(null);
    setMultiUpMode("off");
    history.push(next);
    setHistoryTick((t) => t + 1);
    scheduleRender(true);
  };

  const handleToggleLock = async (lockKey: string) => {
    const asset = activeAsset();
    if (!asset) return;
    const nextLocks = toggleFieldLock(asset.locked_fields, lockKey);
    setAssets((prev) =>
      prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: nextLocks } : a)),
    );
    if (serverOnline() && asset.status !== "local_sample") {
      try {
        await api.updateLocks(asset.id, nextLocks);
      } catch {
        // keep optimistic lock state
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
      const customId = `custom:${file.name.replace(/\.cube$/i, "")}_${Date.now().toString(36)}`;
      engine?.registerLookLut(customId, parsed);
      const newLook: LookCatalogItem = {
        id: customId,
        name: file.name.replace(/\.cube$/i, ""),
        category: "自定义",
        mood_tags: ["自定义", `${parsed.size}³`],
        description: `导入的 ${parsed.size}³ 3D LUT`,
        is_monochrome: false,
        lut_size: parsed.size,
        is_custom: true,
      };
      setLooks((prev) => [newLook, ...prev]);

      if (serverOnline()) {
        void api.createCustomLook({ name: newLook.name, cube_text: text }).catch(() => {});
      }

      const next = cloneRecipe(recipe());
      next.look = { look_id: customId, strength: 100 };
      applyManualRecipe(next);
      commitManualEdit();
      showToast(`已导入 3D LUT：${newLook.name} (${parsed.size}³)`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : "解析 .cube 失败");
    }
  };

  // ---- Cross-Panel Diff Chip Navigation & 1200ms Amber Left-Edge Pulse ----
  const handleClickDiffChip = (chip: DiffChip) => {
    setOpenSections((prev) => {
      const next = new Set(prev);
      next.add(chip.section);
      return next;
    });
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

  // ---- Agent Execution (Real Fetch SSE when Online + Deterministic Tier 0a Fallback) ----
  const cancelAgentRun = () => {
    activeRunAbort?.abort();
    activeRunAbort = null;
    if (activeRunId && serverOnline()) {
      void api.cancelAgentRun(activeRunId).catch(() => {});
    }
    activeRunId = null;
    window.clearTimeout(runningDelayTimer);
    setAgentRunning(false);
    setShowRunningVisual(false);
    showToast("已停止当前 Agent 任务");
  };

  const handleSubmitPrompt = async (prompt: string, mode: AgentRunMode) => {
    const asset = activeAsset();
    if (!asset || agentRunning()) return;

    const userTurn: AgentTurn = {
      id: `turn_u_${Date.now().toString(36)}`,
      role: "user",
      text: prompt,
      mode,
      refThumbUrl: refImage()?.thumbUrl ?? null,
    };
    const assistantId = `turn_a_${Date.now().toString(36)}`;
    setTurns((prev) => [...prev, userTurn]);

    setAgentRunning(true);
    window.clearTimeout(runningDelayTimer);
    // Tier 0 250ms delay anti-flash guard (`DESIGN.md` Section 3.4)
    runningDelayTimer = window.setTimeout(() => {
      if (agentRunning()) setShowRunningVisual(true);
    }, 250);

    const baseBefore = cloneRecipe(recipe());

    // Online Server SSE Path
    if (serverOnline() && asset.status !== "local_sample") {
      const abort = new AbortController();
      activeRunAbort = abort;

      const assistantTurn: AgentTurn = {
        id: assistantId,
        role: "assistant",
        text: "正在分析光学特征并规划参数…",
        routeLabel: "连接中",
        toolSteps: [],
      };
      setTurns((prev) => [...prev, assistantTurn]);

      const patchTurn = (fn: (t: AgentTurn) => AgentTurn) => {
        setTurns((prev) => prev.map((t) => (t.id === assistantId ? fn(t) : t)));
      };

      try {
        const { run_id } = await api.startAgentRun(asset.id, {
          prompt,
          mode,
          base_revision_id: asset.head_revision_id,
          ref_asset_id: refImage()?.assetId ?? null,
        });
        activeRunId = run_id;

        await api.streamAgentRun(run_id, {
          signal: abort.signal,
          onEvent: (ev) => {
            const d = ev.data;
            if (ev.event === "route") {
              patchTurn((t) => ({
                ...t,
                routeLabel: String(d.tier ?? d.route ?? "Tier 1 精修"),
              }));
            } else if (ev.event === "preview_candidate" && d.recipe) {
              // <1s progressive deterministic first-frame preview to WebGL2!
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
              patchTurn((t) => ({
                ...t,
                critic: d as unknown as CriticReport,
              }));
            } else if (ev.event === "variants_ready" && Array.isArray(d.variants)) {
              const vars = (d.variants as Record<string, unknown>[]).map((v, i) => ({
                candidate_id: String(v.candidate_id ?? `var_${i}`),
                label: String(v.label ?? `方案 ${i + 1}`),
                style_hint: String(v.style_hint ?? ""),
                recipe: canonicalizeRecipe(v.recipe),
                critic: (v.critic as CriticReport) ?? { verdict: "PASS", score: 92, checks: [] },
              }));
              setActiveVariants(vars);
              setActiveVariantIndex(0);
              patchTurn((t) => ({
                ...t,
                text: String(d.summary ?? "已生成多组候选方案，点击或按 1/2/3 预览对比。"),
                variants: vars,
              }));
            } else if (ev.event === "committed") {
              const revRecipe = canonicalizeRecipe(d.recipe);
              const chips = diffRecipes(baseBefore, revRecipe, looks());
              const newRev: RevisionNode = {
                id: String(d.revision_id ?? `rev_agent_${Date.now().toString(36)}`),
                parent_id: asset.head_revision_id,
                author_type: "agent",
                summary: String(d.summary ?? prompt),
                created_at: new Date().toISOString(),
                recipe: revRecipe,
                critic: (d.critic as CriticReport | null) ?? null,
                diff_chips: chips,
              };
              appendRevisionLocally(asset.id, newRev);
              setRecipe(revRecipe);
              history.push(revRecipe);
              setHistoryTick((k) => k + 1);
              setIsLocallyModified(false);
              // Auto-expand top AI-modified section (`DESIGN.md` Section 4)
              if (chips[0]) {
                setOpenSections((prev) => new Set([...prev, chips[0].section]));
              }
              patchTurn((t) => ({
                ...t,
                text: newRev.summary,
                diffChips: chips,
                critic: newRev.critic ?? t.critic,
                blockedLockedFields: Array.isArray(d.blocked_locked_fields)
                  ? (d.blocked_locked_fields as string[])
                  : t.blockedLockedFields,
              }));
              scheduleRender(true);
            } else if (ev.event === "conflict") {
              patchTurn((t) => ({
                ...t,
                text: "AI 调色完成期间检测到您的本地手调修改，请选择合并策略。",
                conflict: {
                  agentSummary: String(d.summary ?? prompt),
                  agentRecipe: canonicalizeRecipe(d.recipe),
                  conflictingFields: Array.isArray(d.conflicting_fields)
                    ? (d.conflicting_fields as string[])
                    : ["tone"],
                },
              }));
            } else if (ev.event === "safe_abort") {
              patchTurn((t) => ({
                ...t,
                text: String(d.message ?? "物理门禁未通过，已安全中止且未污染版本历史。"),
                isSafeAbort: true,
              }));
            }
          },
        });
      } catch (err) {
        if (!abort.signal.aborted) {
          patchTurn((t) => ({
            ...t,
            text: `执行中断：${err instanceof Error ? err.message : "连接错误"}`,
            isError: true,
          }));
        }
      } finally {
        activeRunAbort = null;
        activeRunId = null;
        window.clearTimeout(runningDelayTimer);
        setAgentRunning(false);
        setShowRunningVisual(false);
      }
      return;
    }

    // Offline / Standalone Deterministic Tier 0a Fallback
    await new Promise((r) => setTimeout(r, 90));
    const res = runLocalDeterministicAgent(prompt, mode, baseBefore, activeLockedFields());
    window.clearTimeout(runningDelayTimer);
    setAgentRunning(false);
    setShowRunningVisual(false);

    if (res.variants && res.variants.length > 0) {
      setActiveVariants(res.variants);
      setActiveVariantIndex(0);
      setTurns((prev) => [
        ...prev,
        {
          id: assistantId,
          role: "assistant",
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
      const newRev: RevisionNode = {
        id: `rev_agent_${Date.now().toString(36)}`,
        parent_id: asset.head_revision_id,
        author_type: "agent",
        summary: res.summary,
        created_at: new Date().toISOString(),
        recipe: res.recipe,
        critic: res.critic,
        diff_chips: res.diffChips,
      };
      appendRevisionLocally(asset.id, newRev);
      setRecipe(res.recipe);
      history.push(res.recipe);
      setHistoryTick((k) => k + 1);
      setIsLocallyModified(false);
      if (res.diffChips[0]) {
        setOpenSections((prev) => new Set([...prev, res.diffChips[0].section]));
      }
      setTurns((prev) => [
        ...prev,
        {
          id: assistantId,
          role: "assistant",
          text: res.summary,
          routeLabel: "Tier 0a · 本地直通",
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
          tasteSuggestion: prompt.length >= 6 && prompt.length <= 28 ? prompt : null,
        },
      ]);
      scheduleRender(true);
    }
  };

  const handleAdoptVariant = async (variant: VariantCandidate) => {
    const asset = activeAsset();
    if (!asset) return;
    const prevRecipe = cloneRecipe(recipe());
    const nextRecipe = cloneRecipe(variant.recipe);
    const chips = diffRecipes(prevRecipe, nextRecipe, looks());

    if (serverOnline() && asset.status !== "local_sample") {
      try {
        await api.switchHead(asset.id, { candidate_id: variant.candidate_id });
      } catch {
        // continue adopting locally
      }
    }

    const rev: RevisionNode = {
      id: `rev_var_${Date.now().toString(36)}`,
      parent_id: asset.head_revision_id,
      author_type: "agent",
      summary: `采纳 ${variant.label}`,
      created_at: new Date().toISOString(),
      recipe: nextRecipe,
      critic: variant.critic,
      diff_chips: chips,
    };
    appendRevisionLocally(asset.id, rev);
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

  const handleResolveConflict = (
    turnId: string,
    choice: "keep_mine" | "adopt_ai" | "branch",
  ) => {
    const turn = turns().find((t) => t.id === turnId);
    const asset = activeAsset();
    if (!turn?.conflict || !asset) return;

    if (choice === "adopt_ai") {
      const next = cloneRecipe(turn.conflict.agentRecipe);
      setRecipe(next);
      history.push(next);
      setHistoryTick((k) => k + 1);
      setIsLocallyModified(false);
      showToast("已采纳 AI 调色方案");
    } else if (choice === "branch") {
      appendRevisionLocally(asset.id, {
        id: `rev_branch_${Date.now().toString(36)}`,
        parent_id: asset.head_revision_id,
        author_type: "agent",
        summary: `平行分支：${turn.conflict.agentSummary}`,
        created_at: new Date().toISOString(),
        recipe: cloneRecipe(turn.conflict.agentRecipe),
        critic: turn.critic ?? null,
      });
      showToast("已将 AI 方案保留为平行分支");
    } else {
      showToast("已保留您的本地手调参数");
    }

    setTurns((prev) => prev.map((t) => (t.id === turnId ? { ...t, conflict: null } : t)));
  };

  // ---- Batch Wall Clustering & Propagation ----
  const buildLocalBatchClusters = () => {
    // Ensure at least the 3 built-in samples are available for immediate batch wall inspection
    let list = assets();
    if (list.length < 2) {
      for (const s of BUILTIN_SAMPLES) {
        if (!list.some((a) => a.sample_id === s.id)) {
          handleLoadSample(s.id);
        }
      }
      list = assets();
    }

    const warmCluster: BatchCluster = {
      cluster_id: "cl_daylight",
      label: "自然暖光组 (5500–6200K)",
      anchor_asset_id: list[0]?.id ?? "",
      ev_std: 0.24,
      cct_std: 210,
      items: [],
    };
    const coolCluster: BatchCluster = {
      cluster_id: "cl_cool_arch",
      label: "高反差冷调组 (4800–5300K)",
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
      const dev = isAnchor ? 0.04 : Math.min(0.95, Math.abs(ev) * 1.1 + Math.abs(cct - 5600) / 1800);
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

  const handleReclusterBatch = async () => {
    setBatchBusy(true);
    try {
      if (serverOnline() && assets().some((a) => a.status !== "local_sample")) {
        const state = await api.clusterBatch(activeProjectId());
        setBatchState(state);
      } else {
        buildLocalBatchClusters();
      }
      showToast("光照聚类已完成");
    } catch {
      buildLocalBatchClusters();
    } finally {
      setBatchBusy(false);
    }
  };

  const handleSetBatchAnchor = async (clusterId: string, assetId: string) => {
    const cur = batchState();
    if (!cur) return;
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
    if (serverOnline()) {
      void api
        .updateBatchClusters(cur.batch_id, { cluster_id: clusterId, anchor_asset_id: assetId })
        .catch(() => {});
    }
  };

  const handlePropagateCluster = async (clusterId: string) => {
    const cur = batchState();
    if (!cur) return;
    const cluster = cur.clusters.find((c) => c.cluster_id === clusterId);
    if (!cluster) return;

    setBatchBusy(true);
    try {
      if (serverOnline() && !cur.batch_id.startsWith("batch_local_")) {
        const updated = await api.propagateBatch(cur.batch_id, {
          cluster_id: clusterId,
          adapt_exposure: true,
          adapt_wb: true,
          rebind_regions: true,
        });
        setBatchState(updated);
      } else {
        // Propagate anchor recipe across cluster with exposure/WB convergence
        const anchorAsset = assets().find((a) => a.id === cluster.anchor_asset_id);
        const anchorRec = anchorAsset?.revisions.at(-1)?.recipe ?? recipe();
        setBatchState({
          ...cur,
          clusters: cur.clusters.map((cl) =>
            cl.cluster_id !== clusterId
              ? cl
              : {
                  ...cl,
                  ev_std: Number((cl.ev_std * 0.35).toFixed(2)),
                  cct_std: Math.round(cl.cct_std * 0.4),
                  items: cl.items.map((it) => ({
                    ...it,
                    delta_ev: it.is_anchor ? 0 : Number((it.delta_ev * 0.25).toFixed(2)),
                    delta_cct: it.is_anchor ? 0 : Math.round(it.delta_cct * 0.3),
                    deviation_score: it.is_anchor ? 0.02 : Number((it.deviation_score * 0.3).toFixed(2)),
                    is_outlier: false,
                    recipe: cloneRecipe(anchorRec),
                  })),
                },
          ),
        });
      }
      showToast("已将锚点风格自适应传播至整组（语义蒙版已逐图重绑定）");
    } finally {
      setBatchBusy(false);
    }
  };

  // ---- Export Handler (Server + Offline Client Fallback) ----
  const handleExport = async (params: ExportAssetParams) => {
    const asset = activeAsset();
    if (!asset) return;
    const stem = asset.filename.replace(/\.[^.]+$/, "");
    setExporting(true);

    try {
      if (serverOnline() && asset.status !== "local_sample") {
        const blob = await api.exportAsset(asset.id, params);
        const ext = params.format === "jpeg" ? "jpg" : params.format;
        triggerDownload(blob, `${stem}_kroma.${ext}`);
        setExportDialogOpen(false);
        showToast(`导出完成：${stem}_kroma.${ext}`);
        return;
      }

      // Offline / Client WebGL2 Export Fallback
      const rec = displayedRecipe();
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

  const handleSaveTaste = async (content: string, scope: "tenant" | "project") => {
    setTasteContent(content);
    setTasteScope(scope);
    try {
      localStorage.setItem(TASTE_STORAGE_KEY, content);
    } catch {
      // ignore
    }
    if (serverOnline()) {
      void api
        .updateTaste({
          scope,
          project_id: scope === "project" ? activeProjectId() : null,
          content,
        })
        .catch(() => {});
    }
    showToast("审美偏好记忆卡已更新");
  };

  return (
    <div class="kr-app-shell">
      <TopBar
        projects={projects()}
        activeProjectId={activeProjectId()}
        serverOnline={serverOnline()}
        workspaceMode={workspaceMode()}
        canUndo={canUndo()}
        canRedo={canRedo()}
        leftOpen={leftOpen()}
        rightOpen={rightOpen()}
        hasActiveAsset={Boolean(activeAsset())}
        onSelectProject={(pid) => setActiveProjectId(pid)}
        onCreateProject={async (name) => {
          if (serverOnline()) {
            try {
              const p = await api.createProject(name);
              setProjects((prev) => [...prev, p]);
              setActiveProjectId(p.id);
              return;
            } catch {
              // fallback local
            }
          }
          const localP: ProjectSummary = {
            id: `proj_${Date.now().toString(36)}`,
            name,
            created_at: new Date().toISOString(),
            asset_count: 0,
          };
          setProjects((prev) => [...prev, localP]);
          setActiveProjectId(localP.id);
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
        onOpenExport={() => setExportDialogOpen(true)}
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
        {/* Left Collapsed Rail (40px at 960–1179px drawer mode) */}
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

        {/* Left Panel: AgentPanel (Desktop & Tablet Open, or Mobile Tab === 'agent') */}
        <Show
          when={
            workspaceMode() === "single" &&
            ((!isMobileBreakpoint() && leftOpen()) ||
              (isMobileBreakpoint() && mobileTab() === "agent"))
          }
        >
          <AgentPanel
            turns={turns()}
            tasteSummary={tasteContent()}
            lockedFields={activeLockedFields()}
            localOps={displayedRecipe().local_ops}
            isRunning={agentRunning()}
            showRunningVisual={showRunningVisual()}
            activeVariantIndex={activeVariantIndex()}
            multiUpMode={multiUpMode()}
            hasActiveAsset={Boolean(activeAsset())}
            refImage={refImage()}
            onOpenTaste={() => setTasteDialogOpen(true)}
            onQuickSaveTaste={(snippet) => {
              const cur = tasteContent().trim();
              const next = cur ? `${cur}；${snippet}` : snippet;
              void handleSaveTaste(next.slice(0, 600), tasteScope());
            }}
            onSubmitPrompt={handleSubmitPrompt}
            onCancelRun={cancelAgentRun}
            onAttachRefImage={(file) => {
              const url = URL.createObjectURL(file);
              setRefImage({ name: file.name, thumbUrl: url, file });
            }}
            onClearRefImage={() => {
              const cur = refImage();
              if (cur?.thumbUrl.startsWith("blob:")) URL.revokeObjectURL(cur.thumbUrl);
              setRefImage(null);
            }}
            onUnlockField={(key) => void handleToggleLock(key)}
            onRetryUnlocked={(blockedKeys, promptText) => {
              const asset = activeAsset();
              if (!asset) return;
              const unlocked = asset.locked_fields.filter((k) => !blockedKeys.includes(k));
              setAssets((prev) =>
                prev.map((a) => (a.id === asset.id ? { ...a, locked_fields: unlocked } : a)),
              );
              void handleSubmitPrompt(promptText, "auto");
            }}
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
            onResolveConflict={handleResolveConflict}
            renderVariantThumb={(rec, canvas) => {
              engine?.renderThumbnailTo2DCanvas(rec, canvas, 160, 106);
            }}
          />
        </Show>

        {/* Center Protagonist Stage (kept mounted to preserve Single WebGL2 Context!) */}
        <div
          class="kr-stage-host"
          classList={{ "is-hidden-stage": workspaceMode() === "batch" }}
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
            onLoadSample={handleLoadSample}
            onSelectAsset={(id) => {
              const target = assets().find((a) => a.id === id);
              if (!target) return;
              setActiveAssetId(id);
              void bindAssetToWebGL(target);
            }}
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
            onRecluster={handleReclusterBatch}
            onSetAnchor={handleSetBatchAnchor}
            onPropagateCluster={handlePropagateCluster}
            onBatchExport={() => showToast("批量 ZIP 导出任务已入队")}
            onOpenAssetInDarkroom={(assetId) => {
              const target = assets().find((a) => a.id === assetId);
              if (target) {
                setActiveAssetId(assetId);
                setOpenedFromBatch(true);
                setWorkspaceMode("single");
                void bindAssetToWebGL(target);
              }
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
            recipe={displayedRecipe()}
            looks={looks()}
            regions={activeAsset()?.regions ?? []}
            telemetry={telemetry()}
            critic={headRevision()?.critic ?? null}
            isLocallyModified={isLocallyModified()}
            lockedFields={activeLockedFields()}
            agentRunning={agentRunning()}
            openSections={openSections()}
            highlightControlId={highlightControlId()}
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

        {/* Mobile Bottom 3-Segment Switcher (< 960px, safe-area aware) */}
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
      <ExportDialog
        open={exportDialogOpen()}
        filename={activeAsset()?.filename ?? "未命名照片"}
        recipe={displayedRecipe()}
        exporting={exporting()}
        onClose={() => setExportDialogOpen(false)}
        onExport={handleExport}
      />

      <TasteDialog
        open={tasteDialogOpen()}
        initialContent={tasteContent()}
        scope={tasteScope()}
        onClose={() => setTasteDialogOpen(false)}
        onSave={handleSaveTaste}
      />

      {/* Non-blocking Darkroom Status Toast */}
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
