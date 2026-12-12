/**
 * TopBar (`44px`, zero duplicate controls, strictly aligned with `DESIGN.md` Section 2)
 * [Brand Emblem + Project/Upload] | [单图精修 / 批量墙 Segmented] | [Undo/Redo · Panel Toggles · Export]
 */
import { createSignal, For, onCleanup, onMount, Show } from "solid-js";
import type { ProjectSummary, QuotaStatus } from "../api/client";
import {
  ChevronDownIcon,
  DownloadIcon,
  FolderIcon,
  KromaLogoIcon,
  LogoutIcon,
  PanelLeftIcon,
  PanelRightIcon,
  PlusIcon,
  RedoIcon,
  UndoIcon,
  UploadIcon,
  UserIcon,
} from "./Icons";

export type WorkspaceMode = "single" | "batch";

export interface TopBarProps {
  projects: readonly ProjectSummary[];
  activeProjectId: string;
  serverOnline: boolean;
  serverReachable: boolean;
  authenticatedEmail: string | null;
  quota: QuotaStatus | null;
  workspaceMode: WorkspaceMode;
  canUndo: boolean;
  canRedo: boolean;
  leftOpen: boolean;
  rightOpen: boolean;
  hasActiveAsset: boolean;
  onSelectProject: (projectId: string) => void;
  onCreateProject: (name: string) => void;
  onUploadFiles: (files: FileList) => void;
  onChangeMode: (mode: WorkspaceMode) => void;
  onUndo: () => void;
  onRedo: () => void;
  onToggleLeft: () => void;
  onToggleRight: () => void;
  onOpenExport: () => void;
  onOpenLogin: () => void;
  onLogout: () => void;
}

export function TopBar(props: TopBarProps) {
  const [projectMenuOpen, setProjectMenuOpen] = createSignal(false);
  const [newProjName, setNewProjName] = createSignal("");
  let fileInputRef: HTMLInputElement | undefined;
  let menuContainerRef: HTMLDivElement | undefined;

  const activeProjectName = () =>
    props.projects.find((p) => p.id === props.activeProjectId)?.name ?? "默认暗房项目";

  onMount(() => {
    const onDocPointerDown = (e: PointerEvent) => {
      if (
        projectMenuOpen() &&
        menuContainerRef &&
        !menuContainerRef.contains(e.target as Node)
      ) {
        setProjectMenuOpen(false);
      }
    };
    const onDocKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape" && projectMenuOpen()) {
        setProjectMenuOpen(false);
      }
    };
    window.addEventListener("pointerdown", onDocPointerDown);
    window.addEventListener("keydown", onDocKeyDown);
    onCleanup(() => {
      window.removeEventListener("pointerdown", onDocPointerDown);
      window.removeEventListener("keydown", onDocKeyDown);
    });
  });

  const handleCreateProject = (e: SubmitEvent) => {
    e.preventDefault();
    const trimmed = newProjName().trim();
    if (!trimmed) return;
    props.onCreateProject(trimmed);
    setNewProjName("");
    setProjectMenuOpen(false);
  };

  const formatNum = (n: number) => new Intl.NumberFormat("en-US").format(Math.max(0, Math.round(n)));
  const quotaState = () => {
    const q = props.quota;
    if (!q || q.monthly_quota_units <= 0) return "normal";
    if (q.remaining_quota_units <= 0) return "empty";
    if (q.remaining_quota_units / q.monthly_quota_units <= 0.1) return "low";
    return "normal";
  };

  return (
    <header class="kr-topbar">
      {/* Left: Brand + Project Popover + Upload */}
      <div class="kr-topbar-left">
        <div class="kr-brand" title={props.serverOnline ? "已连接 Kroma 引擎服务" : "本地 WebGL2 暗房模式"}>
          <KromaLogoIcon size={18} />
          <span class="kr-brand-name">Kroma</span>
          <span
            class="kr-conn-dot"
            classList={{ "is-online": props.serverOnline }}
            title={props.serverOnline ? "在线服务已就绪" : "离线本地 WebGL2 模式"}
          />
        </div>

        <div class="kr-divider-v" />

        <div class="kr-popover-anchor" ref={menuContainerRef}>
          <button
            type="button"
            class="kr-ghost-btn kr-project-trigger"
            aria-expanded={projectMenuOpen()}
            aria-haspopup="menu"
            onClick={() => setProjectMenuOpen((v) => !v)}
          >
            <FolderIcon size={14} />
            <span class="kr-truncate">{activeProjectName()}</span>
            <ChevronDownIcon size={13} />
          </button>

          <Show when={projectMenuOpen()}>
            <div class="kr-popover kr-project-popover" role="menu" aria-label="项目切换">
              <div class="kr-popover-title">工作项目</div>
              <div class="kr-project-list">
                <For each={props.projects}>
                  {(proj) => (
                    <button
                      type="button"
                      role="menuitem"
                      class="kr-popover-item"
                      classList={{ "is-active": proj.id === props.activeProjectId }}
                      onClick={() => {
                        props.onSelectProject(proj.id);
                        setProjectMenuOpen(false);
                      }}
                    >
                      <span class="kr-truncate">{proj.name}</span>
                      <Show when={proj.asset_count !== undefined}>
                        <span class="kr-num kr-muted">{proj.asset_count}</span>
                      </Show>
                    </button>
                  )}
                </For>
              </div>
              <form class="kr-project-create" onSubmit={handleCreateProject}>
                <input
                  type="text"
                  class="kr-input kr-input-sm"
                  placeholder="新建项目名称…"
                  value={newProjName()}
                  onInput={(e) => setNewProjName(e.currentTarget.value)}
                />
                <button type="submit" class="kr-icon-btn" aria-label="创建项目" title="创建项目">
                  <PlusIcon size={14} />
                </button>
              </form>
            </div>
          </Show>
        </div>

        <input
          ref={fileInputRef}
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
        <button
          type="button"
          class="kr-control-btn"
          onClick={() => fileInputRef?.click()}
          title="导入 JPEG / PNG / WebP / TIFF 照片"
        >
          <UploadIcon size={14} />
          <span>导入照片</span>
        </button>
      </div>

      {/* Center: Mutually Exclusive View Mode Segmented Switcher */}
      <div class="kr-topbar-center">
        <div class="kr-segmented" role="tablist" aria-label="工作台视图">
          <button
            type="button"
            role="tab"
            class="kr-seg-btn"
            classList={{ "is-active": props.workspaceMode === "single" }}
            aria-selected={props.workspaceMode === "single"}
            onClick={() => props.onChangeMode("single")}
          >
            单图精修
          </button>
          <button
            type="button"
            role="tab"
            class="kr-seg-btn"
            classList={{ "is-active": props.workspaceMode === "batch" }}
            aria-selected={props.workspaceMode === "batch"}
            onClick={() => props.onChangeMode("batch")}
          >
            批量墙
          </button>
        </div>
      </div>

      {/* Right: Undo/Redo, Panel Collapse, Primary Export */}
      <div class="kr-topbar-right">
        <div class="kr-btn-group">
          <button
            type="button"
            class="kr-icon-btn"
            disabled={!props.canUndo}
            onClick={props.onUndo}
            title="撤销 (Ctrl+Z)"
            aria-label="撤销"
          >
            <UndoIcon size={15} />
          </button>
          <button
            type="button"
            class="kr-icon-btn"
            disabled={!props.canRedo}
            onClick={props.onRedo}
            title="重做 (Ctrl+Shift+Z)"
            aria-label="重做"
          >
            <RedoIcon size={15} />
          </button>
        </div>

        <div class="kr-divider-v" />

        <div class="kr-btn-group">
          <button
            type="button"
            class="kr-icon-btn"
            classList={{ "is-active": props.leftOpen }}
            onClick={props.onToggleLeft}
            title="切换左侧 Agent 栏 ([)"
            aria-label="切换左侧 Agent 栏"
            aria-pressed={props.leftOpen}
          >
            <PanelLeftIcon size={15} />
          </button>
          <button
            type="button"
            class="kr-icon-btn"
            classList={{ "is-active": props.rightOpen }}
            onClick={props.onToggleRight}
            title="切换右侧调色栏 (])"
            aria-label="切换右侧调色栏"
            aria-pressed={props.rightOpen}
          >
            <PanelRightIcon size={15} />
          </button>
        </div>

        <Show when={props.serverOnline && props.quota}>
          {(q) => (
            <div
              class="kr-quota-pill"
              classList={{
                "is-low": quotaState() === "low",
                "is-empty": quotaState() === "empty",
              }}
              title={`月度额度明细：剩余 ${formatNum(q().remaining_quota_units)} · 已用 ${formatNum(q().used_quota_units)} · 运行预留 ${formatNum(q().reserved_quota_units)} / 总额 ${formatNum(q().monthly_quota_units)}（规则直通 Tier 0a 消耗 0 额度）`}
              aria-label={`剩余额度 ${formatNum(q().remaining_quota_units)}，月度总额 ${formatNum(q().monthly_quota_units)}`}
            >
              <span class="kr-quota-label">额度</span>
              <span class="kr-num">
                {formatNum(q().remaining_quota_units)} / {formatNum(q().monthly_quota_units)}
              </span>
            </div>
          )}
        </Show>

        <button
          type="button"
          class="kr-primary-btn"
          disabled={!props.hasActiveAsset}
          onClick={props.onOpenExport}
        >
          <DownloadIcon size={14} />
          <span>导出</span>
        </button>

        <Show when={props.serverOnline}>
          <button
            type="button"
            class="kr-icon-btn"
            onClick={props.onLogout}
            title={
              props.authenticatedEmail
                ? `退出登录 (${props.authenticatedEmail})`
                : "退出当前登录会话"
            }
            aria-label="退出登录"
          >
            <LogoutIcon size={15} />
          </button>
        </Show>

        <Show when={!props.serverOnline && props.serverReachable}>
          <button
            type="button"
            class="kr-control-btn"
            onClick={props.onOpenLogin}
            title="登录云端暗房工作区"
          >
            <UserIcon size={14} />
            <span>登录</span>
          </button>
        </Show>
      </div>
    </header>
  );
}
