/**
 * Kroma Pure HTTP + Fetch SSE Client (`web/src/api/client.ts`)
 *
 * Strictly zero Tauri dependencies; authenticates SSE via `Authorization: Bearer` Header
 * (NEVER query string `?token=`), supports `AbortController` cancellation & `Last-Event-ID`.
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

export interface AuthSession {
  token: string;
  user_id: string;
  tenant_id: string;
  email?: string;
  name?: string;
}

export interface ProjectSummary {
  id: string;
  name: string;
  created_at: string;
  asset_count?: number;
}

export interface CriticCheckItem {
  name: string;
  status: "PASS" | "WARN" | "FAIL";
  value: number;
  threshold?: number;
  message: string;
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
  critic: CriticReport;
  diff_chips?: DiffChip[];
}

export interface TasteProfile {
  scope: "tenant" | "project";
  project_id?: string | null;
  content: string;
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
}

export interface ExportAssetParams {
  format: "jpeg" | "png" | "xmp" | "cube" | "json";
  quality?: number;
  max_edge?: number | null;
  color_space?: "srgb" | "display_p3" | "adobe_rgb";
  preserve_exif?: boolean;
  recipe?: EditRecipe;
}

export type AgentRunMode = "auto" | "standard" | "variants" | "reference";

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
      // Ignore storage failures in restricted contexts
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
          ? (init.headers as Record<string, string>) ?? {}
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
      throw new Error(detail);
    }
    if (res.status === 204) return undefined as unknown as T;
    return (await res.json()) as T;
  }

  /**
   * Initialize dev-login session if needed; returns null cleanly if backend is offline.
   */
  public async initSession(): Promise<AuthSession | null> {
    try {
      if (this.token) {
        const me = await this.requestJson<AuthSession>("/api/v1/me");
        this.online = true;
        return { ...me, token: this.token };
      }
    } catch {
      this.setToken(null);
    }

    try {
      const login = await this.requestJson<AuthSession>("/api/v1/auth/dev-login", {
        method: "POST",
        body: JSON.stringify({}),
      });
      if (login.token) {
        this.setToken(login.token);
      }
      this.online = true;
      return login;
    } catch {
      this.online = false;
      return null;
    }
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

  public async uploadAsset(projectId: string, file: File): Promise<AssetSummary> {
    const form = new FormData();
    form.append("file", file);
    const raw = await this.requestJson<Record<string, unknown>>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/assets`,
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
          expected_head_revision_id: payload.expected_head_revision_id ?? null,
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
    const custom: LookCatalogItem[] = (raw.custom ?? []).map((c) => ({
      id: `custom:${String(c.id ?? "")}`,
      name: String(c.name ?? "自定义 Look"),
      category: String(c.category ?? "自定义"),
      mood_tags: Array.isArray(c.mood_tags) ? (c.mood_tags as string[]) : ["自定义"],
      description: String(c.description ?? ""),
      is_monochrome: Boolean(c.is_monochrome),
      lut_size: Number(c.lut_size ?? 17),
      is_custom: true,
    }));
    return [...custom, ...builtin];
  }

  public async createCustomLook(payload: {
    name: string;
    description?: string;
    cube_text?: string;
    cube_file?: File;
    recipe?: EditRecipe;
  }): Promise<LookCatalogItem> {
    if (payload.cube_file || payload.cube_text) {
      const form = new FormData();
      form.append("name", payload.name);
      if (payload.description) form.append("description", payload.description);
      const blob =
        payload.cube_file ??
        new File([payload.cube_text ?? ""], `${payload.name}.cube`, { type: "text/plain" });
      form.append("file", blob);
      const raw = await this.requestJson<{ look?: LookCatalogItem } & LookCatalogItem>(
        "/api/v1/looks",
        { method: "POST", body: form },
      );
      return raw.look ?? raw;
    }
    const raw = await this.requestJson<{ look?: LookCatalogItem } & LookCatalogItem>(
      "/api/v1/looks",
      {
        method: "POST",
        body: JSON.stringify({
          name: payload.name,
          description: payload.description ?? "",
          recipe: payload.recipe ? serializeSparseRecipe(payload.recipe) : undefined,
        }),
      },
    );
    return raw.look ?? raw;
  }

  public async deleteCustomLook(lookId: string): Promise<void> {
    await this.requestJson<void>(`/api/v1/looks/${encodeURIComponent(lookId)}`, {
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
      const buf = await res.arrayBuffer();
      const data = new Float32Array(buf);
      const count = data.length / 4;
      const inferred = Math.round(Math.cbrt(count));
      const size = sizeHeader || inferred;
      if (size < 2 || size * size * size * 4 !== data.length) return null;
      return { size, data };
    } catch {
      return null;
    }
  }

  public async getTaste(projectId?: string): Promise<TasteProfile> {
    const q = projectId ? `?project_id=${encodeURIComponent(projectId)}` : "";
    const raw = await this.requestJson<{ taste_profile?: TasteProfile } & TasteProfile>(
      `/api/v1/taste${q}`,
    );
    return raw.taste_profile ?? raw;
  }

  public async updateTaste(payload: TasteProfile): Promise<TasteProfile> {
    const raw = await this.requestJson<{ taste_profile?: TasteProfile } & TasteProfile>(
      "/api/v1/taste",
      {
        method: "PUT",
        body: JSON.stringify(payload),
      },
    );
    return raw.taste_profile ?? raw;
  }

  public async startAgentRun(
    assetId: string,
    payload: {
      prompt: string;
      mode: AgentRunMode;
      base_revision_id?: string | null;
      ref_asset_id?: string | null;
    },
  ): Promise<{ run_id: string }> {
    return await this.requestJson<{ run_id: string }>(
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
   * and Last-Event-ID resume support.
   */
  public async streamAgentRun(
    runId: string,
    opts: {
      onEvent: (ev: AgentSseEvent) => void;
      signal?: AbortSignal;
      lastEventId?: string;
    },
  ): Promise<void> {
    const hdrs = this.headers({ Accept: "text/event-stream" });
    if (opts.lastEventId) {
      hdrs["Last-Event-ID"] = opts.lastEventId;
    }

    const res = await fetch(
      `${this.baseUrl}/api/v1/agent/runs/${encodeURIComponent(runId)}/stream`,
      {
        method: "GET",
        headers: hdrs,
        signal: opts.signal,
      },
    );

    if (!res.ok || !res.body) {
      throw new Error(`SSE 连接失败 (HTTP ${res.status})`);
    }

    const reader = res.body.getReader();
    const decoder = new TextDecoder("utf-8");
    let buffer = "";

    const flushFrame = (rawFrame: string) => {
      if (!rawFrame.trim()) return;
      let evId: string | undefined;
      let evType = "message";
      const dataLines: string[] = [];

      for (const line of rawFrame.split(/\r?\n/)) {
        if (!line || line.startsWith(":")) continue;
        const colon = line.indexOf(":");
        const field = colon === -1 ? line : line.slice(0, colon);
        const val = colon === -1 ? "" : line.slice(colon + 1).replace(/^ /, "");
        if (field === "id") evId = val;
        else if (field === "event") evType = val;
        else if (field === "data") dataLines.push(val);
      }

      if (dataLines.length === 0) return;
      const joined = dataLines.join("\n");
      let parsed: Record<string, unknown>;
      try {
        parsed = JSON.parse(joined) as Record<string, unknown>;
      } catch {
        parsed = { raw: joined };
      }
      opts.onEvent({ id: evId, event: evType, data: parsed });
    };

    try {
      while (true) {
        const { done, value } = await reader.read();
        if (done) break;
        buffer += decoder.decode(value, { stream: true });
        const parts = buffer.split(/\r?\n\r?\n/);
        buffer = parts.pop() ?? "";
        for (const frame of parts) {
          flushFrame(frame);
        }
      }
      if (buffer.trim()) flushFrame(buffer);
    } finally {
      reader.releaseLock();
    }
  }

  public async exportAsset(assetId: string, params: ExportAssetParams): Promise<Blob> {
    const res = await fetch(
      `${this.baseUrl}/api/v1/assets/${encodeURIComponent(assetId)}/export`,
      {
        method: "POST",
        headers: this.headers({ "Content-Type": "application/json" }),
        body: JSON.stringify({
          format: params.format,
          quality: params.quality,
          max_edge: params.max_edge ?? 0,
          color_space: params.color_space,
          preserve_exif: params.preserve_exif,
        }),
      },
    );
    if (!res.ok) {
      throw new Error(`导出失败 (HTTP ${res.status})`);
    }
    const ct = res.headers.get("Content-Type") ?? "";
    if (ct.includes("application/json")) {
      const body = (await res.json()) as { download_url?: string };
      if (!body.download_url) {
        throw new Error("服务端未返回导出下载地址");
      }
      const dl = await fetch(`${this.baseUrl}${body.download_url}`);
      if (!dl.ok) throw new Error(`下载导出文件失败 (HTTP ${dl.status})`);
      return await dl.blob();
    }
    return await res.blob();
  }

  public async clusterBatch(projectId: string, assetIds?: string[]): Promise<BatchState> {
    return await this.requestJson<BatchState>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/batches/cluster`,
      { method: "POST", body: JSON.stringify({ asset_ids: assetIds }) },
    );
  }

  public async updateBatchClusters(
    batchId: string,
    payload: { cluster_id: string; anchor_asset_id: string },
  ): Promise<BatchState> {
    return await this.requestJson<BatchState>(
      `/api/v1/batches/${encodeURIComponent(batchId)}/clusters`,
      { method: "PATCH", body: JSON.stringify(payload) },
    );
  }

  public async propagateBatch(
    batchId: string,
    payload: {
      cluster_id: string;
      anchor_revision_id?: string;
      adapt_exposure?: boolean;
      adapt_wb?: boolean;
      rebind_regions?: boolean;
    },
  ): Promise<BatchState> {
    return await this.requestJson<BatchState>(
      `/api/v1/batches/${encodeURIComponent(batchId)}/propagate`,
      { method: "POST", body: JSON.stringify(payload) },
    );
  }

  public async exportBatch(
    batchId: string,
    payload: { format: "jpeg" | "png" | "xmp"; quality?: number; only_inliers?: boolean },
  ): Promise<{ job_id: string; status: string }> {
    return await this.requestJson<{ job_id: string; status: string }>(
      `/api/v1/batches/${encodeURIComponent(batchId)}/export`,
      { method: "POST", body: JSON.stringify(payload) },
    );
  }

  public async getExportJob(
    jobId: string,
  ): Promise<{ job_id: string; status: string; progress?: number; download_url?: string }> {
    return await this.requestJson(`/api/v1/exports/${encodeURIComponent(jobId)}`);
  }
}

/**
 * Pure SSE parser helper exported for unit testing.
 */
export function parseSseChunkBuffer(
  chunkText: string,
): { events: AgentSseEvent[]; remainder: string } {
  const parts = chunkText.split(/\r?\n\r?\n/);
  const remainder = parts.pop() ?? "";
  const events: AgentSseEvent[] = [];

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
      let parsed: Record<string, unknown>;
      try {
        parsed = JSON.parse(dataLines.join("\n")) as Record<string, unknown>;
      } catch {
        parsed = { raw: dataLines.join("\n") };
      }
      events.push({ id, event, data: parsed });
    }
  }
  return { events, remainder };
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
            return JSON.parse(raw.critic_json) as CriticReport;
          } catch {
            return null;
          }
        })()
      : (raw.critic as CriticReport | null) ?? null;
  const authorRaw = String(raw.author_type ?? "user");
  const author: RevisionNode["author_type"] =
    authorRaw === "agent" || authorRaw === "variant"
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
    critic: rawCritic,
    diff_chips: Array.isArray(raw.diff_chips) ? (raw.diff_chips as DiffChip[]) : undefined,
    intent_tags: Array.isArray(raw.intent_tags) ? (raw.intent_tags as string[]) : undefined,
    locked_fields: Array.isArray(raw.locked_fields) ? (raw.locked_fields as string[]) : undefined,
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
