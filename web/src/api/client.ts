/**
 * Kroma Pure HTTP + Fetch SSE Client (`web/src/api/client.ts`)
 *
 * Strictly zero Tauri dependencies; authenticates SSE via `Authorization: Bearer` Header
 * (NEVER query string `?token=`), supports `AbortController` cancellation & `Last-Event-ID`.
 * Aligned 100% with `server/internal/httpapi/*` response envelopes and headers.
 */

import {
  canonicalizeRecipe,
  serializeSparseRecipe,
  type DiffChip,
  type EditRecipe,
  type LookCatalogItem,
  type RegionKind,
} from "../engine/recipe";
import type { Lut3DData } from "../engine/looks";
import type { RegionMeta } from "../engine/samples";

export class ApiError extends Error {
  public readonly status: number;

  constructor(message: string, status: number) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

export interface QuotaStatus {
  monthly_quota_units: number;
  used_quota_units: number;
  reserved_quota_units: number;
  remaining_quota_units: number;
}

export interface AuthSession {
  token: string;
  user_id: string;
  tenant_id: string;
  email?: string;
  name?: string;
  quota?: QuotaStatus | null;
}

export function normalizeQuota(raw: unknown): QuotaStatus | null {
  if (!raw || typeof raw !== "object") return null;
  const obj = raw as Record<string, unknown>;
  const candidate =
    obj.quota && typeof obj.quota === "object"
      ? (obj.quota as Record<string, unknown>)
      : obj.monthly_quota_units !== undefined || obj.remaining_quota_units !== undefined
        ? obj
        : obj.tenant && typeof obj.tenant === "object"
          ? (obj.tenant as Record<string, unknown>)
          : null;
  if (!candidate) return null;

  const monthly = Number(candidate.monthly_quota_units);
  const used = Number(candidate.used_quota_units ?? 0);
  const reserved = Number(candidate.reserved_quota_units ?? 0);
  if (!Number.isFinite(monthly) || monthly < 0 || !Number.isFinite(used) || used < 0) {
    return null;
  }
  const safeReserved = Number.isFinite(reserved) && reserved >= 0 ? reserved : 0;
  const rawRemaining = Number(candidate.remaining_quota_units);
  const remaining =
    Number.isFinite(rawRemaining) && rawRemaining >= 0
      ? rawRemaining
      : Math.max(0, monthly - used - safeReserved);

  return {
    monthly_quota_units: Math.round(monthly),
    used_quota_units: Math.round(used),
    reserved_quota_units: Math.round(safeReserved),
    remaining_quota_units: Math.round(remaining),
  };
}

export interface AuthModeInfo {
  dev_auth_enabled: boolean;
  password_auth_enabled: boolean;
  mode?: string;
}

export interface SessionInitResult {
  authenticated: boolean;
  serverReachable: boolean;
  session: AuthSession | null;
  authMode: AuthModeInfo;
  error?: string;
}

export interface ProjectSummary {
  id: string;
  name: string;
  created_at: string;
  asset_count?: number;
}

export interface CriticCheckItem {
  id?: string;
  name: string;
  status: "PASS" | "WARN" | "FAIL" | "UNKNOWN";
  value: number;
  threshold?: number | string;
  message: string;
  suggestion?: string;
}

export interface CriticReport {
  verdict: "PASS" | "WARN" | "FAIL";
  score: number;
  checks: CriticCheckItem[];
}

export interface RevisionNode {
  id: string;
  parent_id: string | null;
  author_type: "auto" | "agent" | "user";
  summary: string;
  created_at: string;
  recipe: EditRecipe;
  critic: CriticReport | null;
  diff_chips?: DiffChip[];
  intent_tags?: string[];
  locked_fields?: string[];
  is_branch_conflict?: boolean;
}

export interface AssetSummary {
  id: string;
  project_id: string;
  filename: string;
  width: number;
  height: number;
  status: "thumb_ready" | "work_ready" | "regions_ready" | "local_sample";
  thumb_url: string;
  work_url: string;
  head_revision_id: string | null;
  locked_fields: string[];
  regions: RegionMeta[];
  revisions: RevisionNode[];
  camera_meta?: string;
  iso?: number;
  ev_bias?: number;
  cct?: number;
  sample_id?: string;
}

export interface VariantCandidate {
  candidate_id: string;
  label: string;
  style_hint: string;
  recipe: EditRecipe;
  critic: CriticReport | null;
  diff_chips?: DiffChip[];
}

export interface TasteProfile {
  scope: "tenant" | "project";
  project_id?: string | null;
  content: string;
  merged_content?: string;
  tenant_content: string;
  project_content: string;
  updated_at?: string;
}

export interface BatchAssetCard {
  asset_id: string;
  filename: string;
  thumb_url: string;
  cluster_id: string;
  is_anchor: boolean;
  delta_ev: number;
  delta_cct: number;
  deviation_score: number;
  is_outlier: boolean;
  critic?: CriticReport | null;
  recipe?: EditRecipe;
  applied_revision_id?: string;
}

export interface BatchCluster {
  cluster_id: string;
  label: string;
  anchor_asset_id: string;
  ev_std: number;
  cct_std: number;
  items: BatchAssetCard[];
}

export interface BatchState {
  batch_id: string;
  project_id: string;
  clusters: BatchCluster[];
  skipped_geometric_shapes?: boolean;
  audit_summary?: string;
  contact_sheet_url?: string;
  repaired_count?: number;
  applied?: number;
}

export interface ExportJobStatus {
  job_id: string;
  status: "running" | "done" | "failed" | string;
  total_items: number;
  done_items: number;
  output_filename: string;
  download_url?: string;
  error_msg?: string;
}

export interface ExportAssetParams {
  format: "jpeg" | "png" | "xmp" | "cube" | "json";
  quality?: number;
  max_edge?: number | null;
  color_space?: "srgb" | "display_p3" | "adobe_rgb";
  preserve_exif?: boolean;
  revision_id?: string | null;
  recipe?: EditRecipe;
}

export type AgentRunMode = "auto" | "standard" | "variants" | "reference" | "baseline";

/**
 * Pure helper mapping empty/zero-prompt submissions to a clear user-facing action bubble.
 */
export function formatZeroPromptUserLabel(prompt: string, mode: AgentRunMode): string {
  const trimmed = prompt.trim();
  if (trimmed) return trimmed;
  if (mode === "variants") return "一键生成 3 套调色方案";
  if (mode === "reference") return "一键迁移参考风格";
  if (mode === "baseline") return "光学自动纠偏（0 额度）";
  return "AI 一键自动精修";
}

/**
 * Pure helper computing the dynamic primary CTA label for the Agent composer.
 */
export function resolveAutoCtaLabel(
  prompt: string,
  mode: AgentRunMode,
  hasRefImage = false,
): string {
  if (prompt.trim().length > 0) return "执行";
  const effectiveMode: AgentRunMode = hasRefImage && mode === "auto" ? "reference" : mode;
  if (effectiveMode === "variants") return "一键 3 方案";
  if (effectiveMode === "reference") return "一键迁移";
  if (effectiveMode === "baseline") return "光学纠偏";
  return "一键精修";
}

export type AgentSseEventType =
  | "route"
  | "preview_candidate"
  | "tool_start"
  | "tool_result"
  | "critic"
  | "variants_ready"
  | "committed"
  | "conflict"
  | "safe_abort"
  | "done";

export interface AgentSseEvent {
  id?: string;
  event: AgentSseEventType | string;
  data: Record<string, unknown>;
}

const TOKEN_STORAGE_KEY = "kroma_auth_token_v1";

function parseDomainHeader(raw: string | null, fallback: [number, number, number]): [number, number, number] {
  if (!raw) return fallback;
  const parts = raw
    .split(/[,\s]+/)
    .map((s) => Number.parseFloat(s.trim()))
    .filter(Number.isFinite);
  if (parts.length >= 3) return [parts[0], parts[1], parts[2]];
  return fallback;
}

export function normalizeCritic(raw: unknown): CriticReport | null {
  if (!raw || typeof raw !== "object") return null;
  const obj = raw as Record<string, unknown>;
  // Unwrap nested `{ critic: { ... } }` if passed directly
  const inner =
    obj.critic && typeof obj.critic === "object"
      ? (obj.critic as Record<string, unknown>)
      : obj;

  const scoreNum = Number(inner.score);
  const verdictStr = String(inner.verdict ?? "").toUpperCase();
  if (
    !Number.isFinite(scoreNum) ||
    (verdictStr !== "PASS" && verdictStr !== "WARN" && verdictStr !== "FAIL")
  ) {
    return null;
  }

  const checksRaw = Array.isArray(inner.checks) ? (inner.checks as Record<string, unknown>[]) : [];
  const checks: CriticCheckItem[] = checksRaw.map((c) => {
    const st = String(c.status ?? "").toUpperCase();
    const status: CriticCheckItem["status"] =
      st === "PASS" ? "PASS" : st === "WARN" ? "WARN" : st === "FAIL" ? "FAIL" : "UNKNOWN";
    return {
      id: typeof c.id === "string" ? c.id : undefined,
      name: String(c.name ?? c.id ?? "check"),
      status,
      value: Number.isFinite(Number(c.value)) ? Number(c.value) : 0,
      threshold:
        typeof c.threshold === "string" || typeof c.threshold === "number"
          ? c.threshold
          : undefined,
      message: String(c.message ?? ""),
      suggestion: typeof c.suggestion === "string" ? c.suggestion : undefined,
    };
  });

  return {
    verdict: verdictStr as CriticReport["verdict"],
    score: scoreNum,
    checks,
  };
}

export class KromaApiClient {
  private baseUrl: string;
  private token: string | null = null;
  public online = false;

  constructor(baseUrl = "") {
    this.baseUrl = baseUrl.replace(/\/+$/, "");
    try {
      this.token = sessionStorage.getItem(TOKEN_STORAGE_KEY);
    } catch {
      this.token = null;
    }
  }

  public setToken(token: string | null): void {
    this.token = token;
    try {
      if (token) sessionStorage.setItem(TOKEN_STORAGE_KEY, token);
      else sessionStorage.removeItem(TOKEN_STORAGE_KEY);
    } catch {
      // Ignore restricted storage contexts
    }
  }

  public getToken(): string | null {
    return this.token;
  }

  private headers(extra: Record<string, string> = {}): Record<string, string> {
    const h: Record<string, string> = { ...extra };
    if (this.token) {
      h.Authorization = `Bearer ${this.token}`;
    }
    return h;
  }

  private async requestJson<T>(path: string, init: RequestInit = {}): Promise<T> {
    const res = await fetch(`${this.baseUrl}${path}`, {
      ...init,
      headers: this.headers(
        init.body instanceof FormData
          ? ((init.headers as Record<string, string>) ?? {})
          : {
              "Content-Type": "application/json",
              ...((init.headers as Record<string, string>) ?? {}),
            },
      ),
    });

    if (!res.ok) {
      let detail = `HTTP ${res.status}`;
      try {
        const errBody = (await res.json()) as { error?: string; message?: string };
        detail = errBody.message ?? errBody.error ?? detail;
      } catch {
        // fallback to status
      }
      throw new ApiError(detail, res.status);
    }
    if (res.status === 204) return undefined as unknown as T;
    return (await res.json()) as T;
  }

  public async getAuthMode(): Promise<AuthModeInfo> {
    const raw = await this.requestJson<Record<string, unknown>>("/api/v1/auth/mode");
    const devAuth = Boolean(raw.dev_auth_enabled);
    const pwdAuth =
      typeof raw.password_auth_enabled === "boolean"
        ? raw.password_auth_enabled
        : typeof raw.password_login_enabled === "boolean"
          ? raw.password_login_enabled
          : !devAuth;
    return {
      dev_auth_enabled: devAuth,
      password_auth_enabled: pwdAuth,
      mode: typeof raw.mode === "string" ? raw.mode : undefined,
    };
  }

  public async getMe(): Promise<AuthSession> {
    const raw = await this.requestJson<Record<string, unknown>>("/api/v1/me");
    const userObj = (raw.user as Record<string, unknown> | undefined) ?? raw;
    return {
      token: this.token ?? "",
      user_id: String(raw.user_id ?? userObj.id ?? ""),
      tenant_id: String(raw.tenant_id ?? userObj.tenant_id ?? ""),
      email: typeof raw.email === "string" ? raw.email : typeof userObj.email === "string" ? userObj.email : undefined,
      name:
        typeof raw.name === "string"
          ? raw.name
          : typeof userObj.display_name === "string"
            ? userObj.display_name
            : undefined,
      quota: normalizeQuota(raw),
    };
  }

  public async loginWithPassword(email: string, password: string): Promise<AuthSession> {
    const raw = await this.requestJson<Record<string, unknown>>("/api/v1/auth/login", {
      method: "POST",
      body: JSON.stringify({ email: email.trim(), password }),
    });
    const sessObj = (raw.session as Record<string, unknown> | undefined) ?? raw;
    const userObj = (raw.user as Record<string, unknown> | undefined) ?? raw;
    const token = String(raw.token ?? sessObj.token ?? "");
    if (!token) {
      throw new ApiError("登录响应缺少有效会话令牌", 500);
    }
    this.setToken(token);
    this.online = true;
    const baseSession: AuthSession = {
      token,
      user_id: String(raw.user_id ?? userObj.id ?? sessObj.user_id ?? ""),
      tenant_id: String(raw.tenant_id ?? userObj.tenant_id ?? sessObj.tenant_id ?? ""),
      email: String(raw.email ?? userObj.email ?? email.trim()),
      name:
        typeof raw.display_name === "string"
          ? raw.display_name
          : typeof userObj.display_name === "string"
            ? userObj.display_name
            : typeof raw.name === "string"
              ? raw.name
              : undefined,
      quota: normalizeQuota(raw),
    };
    if (!baseSession.quota) {
      const me = await this.getMe().catch(() => null);
      if (me?.quota) baseSession.quota = me.quota;
    }
    return baseSession;
  }

  public async logoutSession(): Promise<void> {
    if (this.token) {
      try {
        await this.requestJson<void>("/api/v1/auth/logout", {
          method: "POST",
          body: JSON.stringify({}),
        });
      } catch (err) {
        if (!(err instanceof ApiError && (err.status === 401 || err.status === 404))) {
          // Still clear local session after best-effort revoke
        }
      }
    }
    this.setToken(null);
    this.online = false;
  }

  public async initSession(): Promise<SessionInitResult> {
    let authMode: AuthModeInfo = { dev_auth_enabled: false, password_auth_enabled: true };
    try {
      authMode = await this.getAuthMode();
    } catch (err) {
      if (err instanceof ApiError) {
        if (err.status === 404) {
          // Legacy server build without /auth/mode: attempt dev-login fallback safely below
          authMode = { dev_auth_enabled: true, password_auth_enabled: false };
        } else {
          this.online = false;
          return {
            authenticated: false,
            serverReachable: true,
            session: null,
            authMode,
            error: err.message,
          };
        }
      } else {
        // Network error -> server unreachable (true offline standalone darkroom)
        this.online = false;
        return {
          authenticated: false,
          serverReachable: false,
          session: null,
          authMode: { dev_auth_enabled: false, password_auth_enabled: false },
        };
      }
    }

    if (this.token) {
      try {
        const me = await this.getMe();
        this.online = true;
        return {
          authenticated: true,
          serverReachable: true,
          session: { ...me, token: this.token },
          authMode,
        };
      } catch (err) {
        if (err instanceof ApiError && err.status === 401) {
          // ONLY clear stored token on HTTP 401 Unauthorized!
          this.setToken(null);
        } else {
          // Preserve stored token on 429 / 5xx / transient network failure!
          this.online = false;
          return {
            authenticated: false,
            serverReachable: true,
            session: null,
            authMode,
            error: err instanceof Error ? err.message : "会话验证失败",
          };
        }
      }
    }

    if (authMode.dev_auth_enabled) {
      try {
        const rawLogin = await this.requestJson<Record<string, unknown>>("/api/v1/auth/dev-login", {
          method: "POST",
          body: JSON.stringify({}),
        });
        const tok = String(rawLogin.token ?? "");
        if (tok) {
          this.setToken(tok);
        }
        this.online = true;
        const loginSess: AuthSession = {
          token: tok,
          user_id: String(rawLogin.user_id ?? ""),
          tenant_id: String(rawLogin.tenant_id ?? ""),
          email: typeof rawLogin.email === "string" ? rawLogin.email : undefined,
          name: typeof rawLogin.name === "string" ? rawLogin.name : undefined,
          quota: normalizeQuota(rawLogin),
        };
        if (!loginSess.quota) {
          const me = await this.getMe().catch(() => null);
          if (me?.quota) loginSess.quota = me.quota;
        }
        return {
          authenticated: true,
          serverReachable: true,
          session: loginSess,
          authMode,
        };
      } catch (err) {
        if (err instanceof ApiError && err.status === 403) {
          this.online = false;
          return {
            authenticated: false,
            serverReachable: true,
            session: null,
            authMode: { dev_auth_enabled: false, password_auth_enabled: true },
          };
        }
        this.online = false;
        return {
          authenticated: false,
          serverReachable: true,
          session: null,
          authMode,
          error: err instanceof Error ? err.message : "开发环境自动登录失败",
        };
      }
    }

    // Production mode: server is reachable, dev auth is disabled, user must sign in explicitly
    this.online = false;
    return {
      authenticated: false,
      serverReachable: true,
      session: null,
      authMode,
    };
  }

  public async listProjects(): Promise<ProjectSummary[]> {
    const data = await this.requestJson<{ projects?: ProjectSummary[] } | ProjectSummary[]>(
      "/api/v1/projects",
    );
    return Array.isArray(data) ? data : data.projects ?? [];
  }

  public async createProject(name: string): Promise<ProjectSummary> {
    const raw = await this.requestJson<{ project?: ProjectSummary } & ProjectSummary>(
      "/api/v1/projects",
      {
        method: "POST",
        body: JSON.stringify({ name }),
      },
    );
    return raw.project ?? raw;
  }

  public async listProjectAssets(projectId: string): Promise<AssetSummary[]> {
    const raw = await this.requestJson<{ assets?: Record<string, unknown>[] }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/assets`,
    );
    return (raw.assets ?? []).map(normalizeAsset);
  }

  public async importProjectSamples(projectId: string): Promise<AssetSummary[]> {
    const raw = await this.requestJson<{ assets?: Record<string, unknown>[] }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/samples`,
      { method: "POST", body: JSON.stringify({}) },
    );
    return (raw.assets ?? []).map(normalizeAsset);
  }

  public async uploadAsset(
    projectId: string,
    file: File,
    role?: "reference",
  ): Promise<AssetSummary> {
    const form = new FormData();
    form.append("file", file);
    const q = role ? `?role=${encodeURIComponent(role)}` : "";
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/assets${q}`,
      { method: "POST", body: form },
    );
    const assetObj = (raw.asset as Record<string, unknown> | undefined) ?? raw;
    const asset = normalizeAsset(assetObj);
    if (raw.revision && asset.revisions.length === 0) {
      asset.revisions = [normalizeRevision(raw.revision as Record<string, unknown>)];
      asset.head_revision_id = asset.revisions[0].id;
    }
    return asset;
  }

  public async getAsset(assetId: string): Promise<AssetSummary> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/assets/${encodeURIComponent(assetId)}`,
    );
    const assetObj = (raw.asset as Record<string, unknown> | undefined) ?? raw;
    const asset = normalizeAsset(assetObj);
    if (Array.isArray(raw.revisions)) {
      asset.revisions = (raw.revisions as Record<string, unknown>[]).map(normalizeRevision);
    }
    return asset;
  }

  public async fetchRegionMaskBitmap(assetId: string, region: RegionKind): Promise<ImageBitmap | null> {
    const res = await fetch(
      `${this.baseUrl}/api/v1/assets/${encodeURIComponent(assetId)}/regions/${encodeURIComponent(region)}/mask`,
      { headers: this.headers() },
    );
    if (!res.ok) return null;
    const blob = await res.blob();
    return await createImageBitmap(blob);
  }

  public async createRevision(
    assetId: string,
    payload: {
      expected_head_revision_id?: string | null;
      recipe: EditRecipe;
      summary: string;
      author_type?: "user" | "auto";
    },
  ): Promise<RevisionNode> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/assets/${encodeURIComponent(assetId)}/revisions`,
      {
        method: "POST",
        body: JSON.stringify({
          expected_head_revision_id: payload.expected_head_revision_id ?? "",
          recipe: serializeSparseRecipe(payload.recipe),
          summary: payload.summary,
          author_type: payload.author_type ?? "user",
        }),
      },
    );
    const revObj = (raw.revision as Record<string, unknown> | undefined) ?? raw;
    return normalizeRevision(revObj);
  }

  public async switchHead(
    assetId: string,
    payload: { revision_id?: string; candidate_id?: string },
  ): Promise<{ head_revision_id: string; revision?: RevisionNode }> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/assets/${encodeURIComponent(assetId)}/head`,
      { method: "POST", body: JSON.stringify(payload) },
    );
    return {
      head_revision_id: String(raw.head_revision_id ?? payload.revision_id ?? ""),
      revision: raw.revision ? normalizeRevision(raw.revision as Record<string, unknown>) : undefined,
    };
  }

  public async updateLocks(assetId: string, lockedFields: string[]): Promise<string[]> {
    const raw = await this.requestJson<{ locked_fields?: string[] }>(
      `/api/v1/assets/${encodeURIComponent(assetId)}/locks`,
      {
        method: "PATCH",
        body: JSON.stringify({ locked_fields: lockedFields }),
      },
    );
    return raw.locked_fields ?? lockedFields;
  }

  public async listLooks(): Promise<LookCatalogItem[]> {
    const raw = await this.requestJson<
      | { builtin?: LookCatalogItem[]; custom?: Record<string, unknown>[]; looks?: LookCatalogItem[] }
      | LookCatalogItem[]
    >("/api/v1/looks");
    if (Array.isArray(raw)) return raw;
    if (Array.isArray(raw.looks)) return raw.looks;
    const builtin = raw.builtin ?? [];
    const custom: LookCatalogItem[] = (raw.custom ?? []).map((c) => {
      const rawId = String(c.id ?? "");
      return {
        id: rawId.startsWith("custom:") ? rawId : `custom:${rawId}`,
        name: String(c.name ?? "自定义 Look"),
        category: String(c.category ?? "自定义"),
        mood_tags: Array.isArray(c.mood_tags) ? (c.mood_tags as string[]) : ["自定义"],
        description: String(c.description ?? ""),
        is_monochrome: Boolean(c.is_monochrome),
        lut_size: Number(c.lut_size ?? 17),
        is_custom: true,
      };
    });
    return [...custom, ...builtin];
  }

  public async createCustomLook(payload: {
    name: string;
    description?: string;
    cube_text?: string;
    cube_file?: File;
    recipe?: EditRecipe;
  }): Promise<LookCatalogItem> {
    let raw: Record<string, unknown>;
    if (payload.cube_file || payload.cube_text) {
      const form = new FormData();
      form.append("name", payload.name);
      if (payload.description) form.append("description", payload.description);
      const blob =
        payload.cube_file ??
        new File([payload.cube_text ?? ""], `${payload.name}.cube`, { type: "text/plain" });
      form.append("file", blob);
      raw = await this.requestJson<Record<string, unknown>>("/api/v1/looks", {
        method: "POST",
        body: form,
      });
    } else {
      raw = await this.requestJson<Record<string, unknown>>("/api/v1/looks", {
        method: "POST",
        body: JSON.stringify({
          name: payload.name,
          description: payload.description ?? "",
          recipe: payload.recipe ? serializeSparseRecipe(payload.recipe) : undefined,
        }),
      });
    }
    const look = (raw.look as Record<string, unknown> | undefined) ?? raw;
    const rawId = String(look.id ?? "");
    return {
      id: rawId.startsWith("custom:") ? rawId : `custom:${rawId}`,
      name: String(look.name ?? payload.name),
      category: String(look.category ?? "自定义"),
      mood_tags: Array.isArray(look.mood_tags) ? (look.mood_tags as string[]) : ["自定义"],
      description: String(look.description ?? payload.description ?? ""),
      is_monochrome: Boolean(look.is_monochrome),
      lut_size: Number(look.lut_size ?? 17),
      is_custom: true,
    };
  }

  public async deleteCustomLook(lookId: string): Promise<void> {
    const cleanId = lookId.startsWith("custom:") ? lookId.slice("custom:".length) : lookId;
    await this.requestJson<void>(`/api/v1/looks/${encodeURIComponent(cleanId)}`, {
      method: "DELETE",
    });
  }

  public async fetchLookTexture(lookId: string): Promise<Lut3DData | null> {
    try {
      const res = await fetch(
        `${this.baseUrl}/api/v1/looks/${encodeURIComponent(lookId)}/texture`,
        { headers: this.headers() },
      );
      if (!res.ok) return null;
      const sizeHeader = Number.parseInt(
        res.headers.get("X-Kroma-LUT-Size") ?? res.headers.get("X-LUT-Size") ?? "0",
        10,
      );
      const domainMin = parseDomainHeader(res.headers.get("X-Kroma-Domain-Min"), [0, 0, 0]);
      const domainMax = parseDomainHeader(res.headers.get("X-Kroma-Domain-Max"), [1, 1, 1]);
      const buf = await res.arrayBuffer();
      const data = new Float32Array(buf);
      const count = data.length / 4;
      const inferred = Math.round(Math.cbrt(count));
      const size = sizeHeader || inferred;
      if (size < 2 || size * size * size * 4 !== data.length) return null;
      return { size, domainMin, domainMax, data };
    } catch {
      return null;
    }
  }

  public async getTaste(projectId?: string): Promise<TasteProfile> {
    const q = projectId ? `?project_id=${encodeURIComponent(projectId)}` : "";
    const raw = await this.requestJson<Record<string, unknown>>(`/api/v1/taste${q}`);
    const tp = (raw.taste_profile as Record<string, unknown> | undefined) ?? raw;
    const tenantP = raw.tenant_profile as Record<string, unknown> | undefined;
    const projectP = raw.project_profile as Record<string, unknown> | undefined;

    const serverScope = String(raw.scope ?? tp.scope ?? "").toLowerCase();
    const activeScope: "tenant" | "project" =
      serverScope === "tenant"
        ? "tenant"
        : serverScope === "project"
          ? "project"
          : projectId
            ? "project"
            : "tenant";

    const tenantContent = String(
      tenantP?.content ?? (activeScope === "tenant" ? raw.content ?? tp.content ?? "" : ""),
    );
    const projectContent = String(
      projectP?.content ?? (activeScope === "project" ? raw.content ?? tp.content ?? "" : ""),
    );
    const mergedContent =
      typeof tp.merged === "string"
        ? tp.merged
        : [tenantContent.trim(), projectContent.trim()].filter(Boolean).join("\n");

    return {
      scope: activeScope,
      project_id:
        projectId ??
        (typeof raw.project_id === "string" && raw.project_id
          ? raw.project_id
          : typeof tp.project_id === "string" && tp.project_id
            ? tp.project_id
            : null),
      content: activeScope === "project" ? projectContent : tenantContent,
      merged_content: mergedContent,
      tenant_content: tenantContent,
      project_content: projectContent,
      updated_at: typeof tp.updated_at === "string" ? tp.updated_at : undefined,
    };
  }

  public async updateTaste(payload: {
    scope: "tenant" | "project";
    project_id?: string | null;
    content: string;
  }): Promise<TasteProfile> {
    const body = {
      scope: payload.scope,
      project_id: payload.scope === "project" ? payload.project_id ?? "" : "",
      content: payload.content,
    };
    const raw = await this.requestJson<Record<string, unknown>>("/api/v1/taste", {
      method: "PUT",
      body: JSON.stringify(body),
    });
    const tp = (raw.taste_profile as Record<string, unknown> | undefined) ?? raw;
    const serverScope = String(raw.scope ?? tp.scope ?? payload.scope).toLowerCase();
    const scope: "tenant" | "project" = serverScope === "tenant" ? "tenant" : "project";
    const savedContent = String(raw.content ?? tp.content ?? payload.content);
    return {
      scope,
      project_id:
        scope === "project"
          ? String(raw.project_id ?? tp.project_id ?? payload.project_id ?? "") || null
          : null,
      content: savedContent,
      tenant_content: scope === "tenant" ? savedContent : "",
      project_content: scope === "project" ? savedContent : "",
      updated_at: typeof tp.updated_at === "string" ? tp.updated_at : undefined,
    };
  }

  public async startAgentRun(
    assetId: string,
    payload: {
      prompt: string;
      mode: AgentRunMode;
      base_revision_id?: string | null;
      ref_asset_id?: string | null;
    },
  ): Promise<{ run_id: string; route?: string; tier?: string }> {
    return await this.requestJson<{ run_id: string; route?: string; tier?: string }>(
      `/api/v1/assets/${encodeURIComponent(assetId)}/agent/runs`,
      { method: "POST", body: JSON.stringify(payload) },
    );
  }

  public async cancelAgentRun(runId: string): Promise<void> {
    await this.requestJson<void>(`/api/v1/agent/runs/${encodeURIComponent(runId)}/cancel`, {
      method: "POST",
      body: JSON.stringify({}),
    });
  }

  /**
   * Fetch-based SSE stream with Authorization header, AbortController cancellation,
   * strict EOF framing (NEVER synthesizes `\n\n` on truncated tails or wraps corrupt JSON),
   * and automatic cursor-driven `Last-Event-ID` reconnect (up to 3 retries: 400ms / 800ms / 1500ms).
   */
  public async streamAgentRun(
    runId: string,
    opts: {
      onEvent: (ev: AgentSseEvent) => void;
      signal?: AbortSignal;
      lastEventId?: string;
      retryDelaysMs?: readonly number[];
    },
  ): Promise<void> {
    const delays = opts.retryDelaysMs ?? [400, 800, 1500];
    const maxRetries = delays.length;
    let cursor = opts.lastEventId ?? "";
    let receivedDone = false;
    let lastError: Error | null = null;

    const sleepAbortable = (ms: number, signal?: AbortSignal) =>
      new Promise<void>((resolve, reject) => {
        if (signal?.aborted) {
          reject(new DOMException("The operation was aborted.", "AbortError"));
          return;
        }
        const timer = setTimeout(() => {
          signal?.removeEventListener("abort", onAbort);
          resolve();
        }, ms);
        const onAbort = () => {
          clearTimeout(timer);
          reject(new DOMException("The operation was aborted.", "AbortError"));
        };
        signal?.addEventListener("abort", onAbort, { once: true });
      });

    for (let attempt = 0; attempt <= maxRetries; attempt++) {
      if (opts.signal?.aborted) {
        throw new DOMException("The operation was aborted.", "AbortError");
      }

      const hdrs = this.headers({ Accept: "text/event-stream" });
      if (cursor) {
        hdrs["Last-Event-ID"] = cursor;
      }

      try {
        const res = await fetch(
          `${this.baseUrl}/api/v1/agent/runs/${encodeURIComponent(runId)}/stream`,
          {
            method: "GET",
            headers: hdrs,
            signal: opts.signal,
          },
        );

        if (!res.ok) {
          let detail = `SSE 连接失败 (HTTP ${res.status})`;
          try {
            const errBody = (await res.json()) as { error?: string; message?: string };
            detail = errBody.message ?? errBody.error ?? detail;
          } catch {
            // keep default status text
          }
          throw new ApiError(detail, res.status);
        }
        if (!res.body) {
          throw new ApiError("SSE 响应体为空", 502);
        }

        const reader = res.body.getReader();
        const decoder = new TextDecoder("utf-8");
        let buffer = "";

        const consumeCompleteFrames = (rawText: string) => {
          const { events, remainder } = parseSseChunkBuffer(rawText);
          for (const ev of events) {
            // Track cursor strictly from complete, successfully parsed frames
            if (ev.id && ev.id.trim()) {
              cursor = ev.id.trim();
            }
            opts.onEvent(ev);
            if (ev.event === "done") {
              receivedDone = true;
            }
          }
          return remainder;
        };

        try {
          while (true) {
            const { done, value } = await reader.read();
            if (done) break;
            buffer = consumeCompleteFrames(buffer + decoder.decode(value, { stream: true }));
          }
          // Flush UTF-8 multi-byte decoder tail without synthesizing fake `\n\n` delimiters!
          const flushTail = decoder.decode();
          if (flushTail) {
            buffer = consumeCompleteFrames(buffer + flushTail);
          }
        } finally {
          reader.releaseLock();
        }

        if (receivedDone) {
          return;
        }

        // Stream hit EOF (possibly with truncated trailing frame) before `done` -> retry via Last-Event-ID!
        lastError = new ApiError(
          buffer.trim()
            ? "SSE 流在传输不完整帧时意外断开"
            : "SSE 流在收到任务完成信号前意外断开",
          502,
        );
      } catch (err) {
        if (
          opts.signal?.aborted ||
          (err instanceof Error && err.name === "AbortError")
        ) {
          throw err;
        }
        // Never retry non-transient 4xx client/auth/quota errors
        if (
          err instanceof ApiError &&
          err.status >= 400 &&
          err.status < 500 &&
          err.status !== 408 &&
          err.status !== 429
        ) {
          throw err;
        }
        lastError = err instanceof Error ? err : new ApiError("SSE 连接中断", 502);
      }

      if (attempt < maxRetries) {
        await sleepAbortable(delays[attempt], opts.signal);
      }
    }

    throw lastError ?? new ApiError("SSE 流中断且重连失败，未收到任务完成确认", 502);
  }

  public async downloadSignedUrl(url: string): Promise<Blob> {
    const full = url.startsWith("http") ? url : `${this.baseUrl}${url}`;
    const res = await fetch(full);
    if (!res.ok) throw new ApiError(`下载失败 (HTTP ${res.status})`, res.status);
    return await res.blob();
  }

  public async exportAsset(assetId: string, params: ExportAssetParams): Promise<Blob> {
    const bodyPayload: Record<string, unknown> = {
      revision_id: params.revision_id ?? "",
      format: params.format,
      quality: params.quality,
      max_edge: params.max_edge ?? 0,
      color_space: params.color_space,
      preserve_exif: params.preserve_exif,
    };
    if (params.recipe) {
      bodyPayload.recipe = serializeSparseRecipe(params.recipe);
    }
    const res = await fetch(
      `${this.baseUrl}/api/v1/assets/${encodeURIComponent(assetId)}/export`,
      {
        method: "POST",
        headers: this.headers({ "Content-Type": "application/json" }),
        body: JSON.stringify(bodyPayload),
      },
    );
    if (!res.ok) {
      let detail = `导出失败 (HTTP ${res.status})`;
      try {
        const errBody = (await res.json()) as { error?: string; message?: string };
        detail = errBody.message ?? errBody.error ?? detail;
      } catch {
        // fallback to status
      }
      throw new ApiError(detail, res.status);
    }
    const ct = res.headers.get("Content-Type") ?? "";
    if (ct.includes("application/json")) {
      const body = (await res.json()) as { download_url?: string };
      if (!body.download_url) {
        throw new ApiError("服务端未返回导出下载地址", 500);
      }
      return await this.downloadSignedUrl(body.download_url);
    }
    return await res.blob();
  }

  // ---- Batch Workflows (Full envelope normalization against handlers_batch_export.go) ----

  public async clusterBatch(
    projectId: string,
    assetIds?: string[],
    assetLookup: readonly AssetSummary[] = [],
  ): Promise<BatchState> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/batches/cluster`,
      { method: "POST", body: JSON.stringify({ asset_ids: assetIds }) },
    );
    return normalizeBatchEnvelope(raw, projectId, assetLookup);
  }

  public async getBatch(
    batchId: string,
    assetLookup: readonly AssetSummary[] = [],
  ): Promise<BatchState> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/batches/${encodeURIComponent(batchId)}`,
    );
    return normalizeBatchEnvelope(raw, "", assetLookup);
  }

  public async updateBatchClusters(
    batchId: string,
    clusters: readonly BatchCluster[],
  ): Promise<void> {
    const wireClusters = clusters.map((cl) => ({
      cluster_id: cl.cluster_id,
      anchor_asset_id: cl.anchor_asset_id,
      asset_ids: cl.items.map((it) => it.asset_id),
      ev_std: cl.ev_std,
      cct_std: cl.cct_std,
      label: cl.label,
    }));
    await this.requestJson<Record<string, unknown>>(
      `/api/v1/batches/${encodeURIComponent(batchId)}/clusters`,
      { method: "PATCH", body: JSON.stringify({ clusters: wireClusters }) },
    );
  }

  public async propagateBatch(
    batchId: string,
    payload: {
      cluster_id: string;
      anchor_asset_id?: string;
      anchor_revision_id?: string;
      adapt_exposure?: boolean;
      adapt_wb?: boolean;
      rebind_regions?: boolean;
      run_audit?: boolean;
    },
  ): Promise<{
    outlier_count: number;
    skipped_geometric_shapes: boolean;
    audit_summary?: string;
    contact_sheet_url?: string;
  }> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/batches/${encodeURIComponent(batchId)}/propagate`,
      { method: "POST", body: JSON.stringify(payload) },
    );
    return {
      outlier_count: Number(raw.outlier_count ?? 0),
      skipped_geometric_shapes: Boolean(raw.skipped_geometric_shapes),
      audit_summary: typeof raw.audit_summary === "string" ? raw.audit_summary : undefined,
      contact_sheet_url:
        typeof raw.contact_sheet_url === "string" ? raw.contact_sheet_url : undefined,
    };
  }

  public async auditBatch(
    batchId: string,
    clusterId?: string,
  ): Promise<{
    audit_summary: string;
    contact_sheet_url?: string;
    repaired_count: number;
    applied: number;
  }> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/batches/${encodeURIComponent(batchId)}/audit`,
      {
        method: "POST",
        body: JSON.stringify({ cluster_id: clusterId ?? "" }),
      },
    );
    const repairsLen = Array.isArray(raw.repairs) ? raw.repairs.length : 0;
    const repairedCount =
      typeof raw.repaired_count === "number"
        ? raw.repaired_count
        : typeof raw.applied === "number"
          ? raw.applied
          : repairsLen;
    const applied = typeof raw.applied === "number" ? raw.applied : repairedCount;
    return {
      audit_summary: String(raw.audit_summary ?? raw.summary ?? "已完成离群帧视觉抽检"),
      contact_sheet_url:
        typeof raw.contact_sheet_url === "string" ? raw.contact_sheet_url : undefined,
      repaired_count: repairedCount,
      applied,
    };
  }

  public async exportBatch(
    batchId: string,
    payload: { format: "jpeg" | "png" | "xmp" | "cube"; quality?: number; max_edge?: number },
  ): Promise<ExportJobStatus> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/batches/${encodeURIComponent(batchId)}/export`,
      { method: "POST", body: JSON.stringify(payload) },
    );
    return normalizeExportJob(raw);
  }

  public async getExportJob(jobId: string): Promise<ExportJobStatus> {
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/exports/${encodeURIComponent(jobId)}`,
    );
    return normalizeExportJob(raw);
  }
}

export function normalizeExportJob(raw: Record<string, unknown>): ExportJobStatus {
  const job = (raw.job as Record<string, unknown> | undefined) ?? raw;
  return {
    job_id: String(job.id ?? job.job_id ?? ""),
    status: String(job.status ?? "running"),
    total_items: Number(job.total_items ?? 0),
    done_items: Number(job.done_items ?? 0),
    output_filename: String(job.output_filename ?? "kroma_batch_export.zip"),
    download_url:
      typeof raw.download_url === "string"
        ? raw.download_url
        : typeof job.download_url === "string"
          ? job.download_url
          : undefined,
    error_msg: typeof job.error_msg === "string" ? job.error_msg : undefined,
  };
}

export function normalizeBatchEnvelope(
  raw: Record<string, unknown>,
  fallbackProjectId: string,
  assetLookup: readonly AssetSummary[],
): BatchState {
  const batchObj = (raw.batch as Record<string, unknown> | undefined) ?? raw;
  const batchId = String(batchObj.id ?? raw.batch_id ?? "");
  const projectId = String(batchObj.project_id ?? raw.project_id ?? fallbackProjectId);

  const rawClusters = Array.isArray(raw.clusters)
    ? (raw.clusters as Record<string, unknown>[])
    : [];
  const rawItems = Array.isArray(raw.items) ? (raw.items as Record<string, unknown>[]) : [];

  const assetMap = new Map(assetLookup.map((a) => [a.id, a]));
  const itemsByAsset = new Map<string, Record<string, unknown>>();
  for (const it of rawItems) {
    const aid = String(it.asset_id ?? "");
    if (aid) itemsByAsset.set(aid, it);
  }

  const clusters: BatchCluster[] = rawClusters.map((cl, idx) => {
    const clusterId = String(cl.cluster_id ?? `cl_${idx}`);
    const anchorAssetId = String(cl.anchor_asset_id ?? "");
    const existingNested = Array.isArray(cl.items)
      ? (cl.items as Record<string, unknown>[])
      : null;

    let cards: BatchAssetCard[];
    if (existingNested) {
      cards = existingNested.map((it) => buildBatchCard(it, clusterId, anchorAssetId, assetMap));
    } else {
      const ids = Array.isArray(cl.asset_ids)
        ? (cl.asset_ids as unknown[]).map(String)
        : rawItems
            .filter((it) => String(it.cluster_id ?? "") === clusterId)
            .map((it) => String(it.asset_id ?? ""));
      cards = ids.map((aid) =>
        buildBatchCard(itemsByAsset.get(aid) ?? { asset_id: aid }, clusterId, anchorAssetId, assetMap),
      );
    }

    return {
      cluster_id: clusterId,
      label: String(cl.label ?? `光照组 ${idx + 1}`),
      anchor_asset_id: anchorAssetId || cards[0]?.asset_id || "",
      ev_std: Number(cl.ev_std ?? 0),
      cct_std: Number(cl.cct_std ?? 0),
      items: cards,
    };
  });

  const repairsLen = Array.isArray(raw.repairs) ? raw.repairs.length : undefined;
  const repairedCount =
    typeof raw.repaired_count === "number"
      ? raw.repaired_count
      : typeof raw.applied === "number"
        ? raw.applied
        : repairsLen;
  const applied = typeof raw.applied === "number" ? raw.applied : repairedCount;

  return {
    batch_id: batchId,
    project_id: projectId,
    clusters,
    skipped_geometric_shapes: Boolean(raw.skipped_geometric_shapes),
    audit_summary:
      typeof raw.audit_summary === "string"
        ? raw.audit_summary
        : typeof raw.summary === "string"
          ? raw.summary
          : undefined,
    contact_sheet_url:
      typeof raw.contact_sheet_url === "string" ? raw.contact_sheet_url : undefined,
    repaired_count: repairedCount,
    applied,
  };
}

function parseMaybeJson(raw: unknown): unknown {
  if (typeof raw !== "string") return raw;
  try {
    return JSON.parse(raw);
  } catch {
    return undefined;
  }
}

function buildBatchCard(
  it: Record<string, unknown>,
  clusterId: string,
  anchorAssetId: string,
  assetMap: Map<string, AssetSummary>,
): BatchAssetCard {
  const aid = String(it.asset_id ?? "");
  const asset = assetMap.get(aid);
  const isAnchor = Boolean(it.is_anchor) || aid === anchorAssetId;
  const rawRecipe = it.recipe ?? parseMaybeJson(it.recipe_json);
  return {
    asset_id: aid,
    filename: String(it.filename ?? asset?.filename ?? aid),
    thumb_url: String(it.preview_url ?? it.thumb_url ?? asset?.thumb_url ?? ""),
    cluster_id: String(it.cluster_id ?? clusterId),
    is_anchor: isAnchor,
    delta_ev: Number(it.delta_ev ?? 0),
    delta_cct: Number(it.delta_cct ?? 0),
    deviation_score: Number(it.deviation_score ?? 0),
    is_outlier: Boolean(it.is_outlier),
    critic: normalizeCritic(it.critic),
    recipe: rawRecipe && typeof rawRecipe === "object" ? canonicalizeRecipe(rawRecipe) : undefined,
    applied_revision_id:
      typeof it.applied_revision_id === "string" ? it.applied_revision_id : undefined,
  };
}

/**
 * Strict pure SSE parser helper exported for unit testing.
 * - Only emits complete `\r?\n\r?\n`-delimited frames whose JSON payload is a valid plain object.
 * - NEVER wraps corrupt JSON into fake `{ raw }` events; skips corrupt frames and reports `invalidFrames`.
 */
export function parseSseChunkBuffer(
  chunkText: string,
): { events: AgentSseEvent[]; remainder: string; invalidFrames: number } {
  const parts = chunkText.split(/\r?\n\r?\n/);
  const remainder = parts.pop() ?? "";
  const events: AgentSseEvent[] = [];
  let invalidFrames = 0;

  for (const frame of parts) {
    if (!frame.trim()) continue;
    let id: string | undefined;
    let event = "message";
    const dataLines: string[] = [];
    for (const line of frame.split(/\r?\n/)) {
      if (!line || line.startsWith(":")) continue;
      const colon = line.indexOf(":");
      const field = colon === -1 ? line : line.slice(0, colon);
      const val = colon === -1 ? "" : line.slice(colon + 1).replace(/^ /, "");
      if (field === "id") id = val;
      else if (field === "event") event = val;
      else if (field === "data") dataLines.push(val);
    }
    if (dataLines.length > 0) {
      try {
        const parsed: unknown = JSON.parse(dataLines.join("\n"));
        if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
          events.push({ id, event, data: parsed as Record<string, unknown> });
        } else {
          invalidFrames++;
        }
      } catch {
        invalidFrames++;
      }
    }
  }
  return { events, remainder, invalidFrames };
}

function normalizeRevision(raw: Record<string, unknown>): RevisionNode {
  const rawRecipe =
    typeof raw.recipe_json === "string"
      ? (() => {
          try {
            return JSON.parse(raw.recipe_json);
          } catch {
            return {};
          }
        })()
      : raw.recipe ?? raw.recipe_json;
  const rawCritic =
    typeof raw.critic_json === "string" && raw.critic_json
      ? (() => {
          try {
            return JSON.parse(raw.critic_json);
          } catch {
            return null;
          }
        })()
      : raw.critic;
  const authorRaw = String(raw.author_type ?? "user");
  const author: RevisionNode["author_type"] =
    authorRaw === "agent" || authorRaw === "variant" || authorRaw === "merge"
      ? "agent"
      : authorRaw === "auto" || authorRaw === "original"
        ? "auto"
        : "user";

  return {
    id: String(raw.id ?? `rev_${Date.now()}`),
    parent_id: raw.parent_revision_id
      ? String(raw.parent_revision_id)
      : raw.parent_id
        ? String(raw.parent_id)
        : null,
    author_type: author,
    summary: String(raw.summary ?? "修订版本"),
    created_at: String(raw.created_at ?? new Date().toISOString()),
    recipe: canonicalizeRecipe(rawRecipe),
    critic: normalizeCritic(rawCritic),
    diff_chips: Array.isArray(raw.diff_chips) ? (raw.diff_chips as DiffChip[]) : undefined,
    intent_tags: Array.isArray(raw.intent_tags) ? (raw.intent_tags as string[]) : undefined,
    locked_fields: Array.isArray(raw.locked_fields) ? (raw.locked_fields as string[]) : undefined,
    is_branch_conflict: Boolean(raw.is_branch_conflict),
  };
}

function normalizeAsset(raw: Record<string, unknown>): AssetSummary {
  const revs = Array.isArray(raw.revisions)
    ? (raw.revisions as Record<string, unknown>[]).map(normalizeRevision)
    : [];
  return {
    id: String(raw.id ?? ""),
    project_id: String(raw.project_id ?? ""),
    filename: String(raw.filename ?? "未命名照片"),
    width: Number(raw.width ?? 0),
    height: Number(raw.height ?? 0),
    status: (raw.status as AssetSummary["status"]) ?? "work_ready",
    thumb_url: String(raw.thumb_url ?? ""),
    work_url: String(raw.work_url ?? ""),
    head_revision_id: raw.head_revision_id ? String(raw.head_revision_id) : revs.at(-1)?.id ?? null,
    locked_fields: Array.isArray(raw.locked_fields) ? (raw.locked_fields as string[]) : [],
    regions: Array.isArray(raw.regions) ? (raw.regions as RegionMeta[]) : [],
    revisions: revs,
    camera_meta: typeof raw.camera_meta === "string" ? raw.camera_meta : undefined,
  };
}
