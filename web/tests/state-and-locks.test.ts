import { afterEach, describe, expect, it, vi } from "vitest";
import {
  ApiError,
  formatZeroPromptUserLabel,
  KromaApiClient,
  normalizeBatchEnvelope,
  normalizeCritic,
  normalizeQuota,
  parseSseChunkBuffer,
  resolveAutoCtaLabel,
  type AgentSseEvent,
} from "../src/api/client";
import { runLocalDeterministicAgent } from "../src/engine/localAgent";
import {
  buildBuiltinLut3D,
  generateClientCubeText,
  generateClientXmpText,
  parseCubeLut,
} from "../src/engine/looks";
import {
  cloneRecipe,
  computeAspectCropRect,
  createDefaultLocalAdjust,
  createDefaultRecipe,
  enforceFieldLocks,
  formatLockLabel,
  parseStrictSliderNumber,
  toggleFieldLock,
} from "../src/engine/recipe";

describe("Anti-AI-Overwrite Lock Gate & Local Agent", () => {
  it("preserves locked sections and individual local layers while applying unlocked edits", () => {
    const base = createDefaultRecipe();
    base.wb.temp = 5800;
    base.local_ops.push({
      id: "loc_skin",
      name: "肤色保护",
      enabled: true,
      opacity: 100,
      invert: false,
      target: { kind: "region", region: "skin", feather: 0.2 },
      adjust: { ...createDefaultLocalAdjust(), exposure: 0.25 },
    });

    const candidate = cloneRecipe(base);
    candidate.wb.temp = 4200; // locked -> must be blocked
    candidate.tone.exposure = 0.6; // unlocked -> must apply
    candidate.local_ops[0].adjust.exposure = -1.0; // locked layer -> must be blocked

    const { recipe, blocked } = enforceFieldLocks(base, candidate, [
      "wb",
      "local_ops:loc_skin",
    ]);
    expect(recipe.wb.temp).toBe(5800);
    expect(recipe.tone.exposure).toBe(0.6);
    expect(recipe.local_ops[0].adjust.exposure).toBe(0.25);
    expect(blocked).toEqual(["wb", "local_ops:loc_skin"]);
    expect(formatLockLabel("local_ops:loc_skin", base.local_ops)).toBe("局部·肤色保护");
    expect(formatLockLabel("grain")).toBe("胶片颗粒");
  });

  it("toggles locks idempotently and enforces them in standalone agent runs", () => {
    let locks: string[] = [];
    locks = toggleFieldLock(locks, "look");
    expect(locks).toEqual(["look"]);
    locks = toggleFieldLock(locks, "wb");
    expect(locks).toEqual(["look", "wb"]);
    locks = toggleFieldLock(locks, "wb");
    expect(locks).toEqual(["look"]);

    const base = createDefaultRecipe();
    const res = runLocalDeterministicAgent("富士经典负片，曝光 +0.3", "auto", base, ["look"]);
    expect(res.recipe?.look.look_id).toBeNull();
    expect(res.recipe?.tone.exposure).toBeCloseTo(0.3, 3);
    expect(res.blockedLockedFields).toContain("look");
  });

  it("generates 3 blind-selection variants without fabricated offline Critic scores", () => {
    const base = createDefaultRecipe();
    const res = runLocalDeterministicAgent("生成 3 方案", "variants", base, []);
    expect(res.routeTier).toBe("tier_1_variants");
    expect(res.variants).toHaveLength(3);
    expect(res.variants?.[0].critic).toBeNull();
    expect(res.critic).toBeNull();
  });

  it("supports zero-prompt auto-enhance, baseline optical correction, and dynamic CTA labels", () => {
    expect(formatZeroPromptUserLabel("", "auto")).toBe("AI 一键自动精修");
    expect(formatZeroPromptUserLabel("   ", "variants")).toBe("一键生成 3 套调色方案");
    expect(formatZeroPromptUserLabel("", "reference")).toBe("一键迁移参考风格");
    expect(formatZeroPromptUserLabel("", "baseline")).toBe("光学自动纠偏（0 额度）");
    expect(formatZeroPromptUserLabel("天空压暗", "auto")).toBe("天空压暗");

    expect(resolveAutoCtaLabel("", "auto", false)).toBe("一键精修");
    expect(resolveAutoCtaLabel("", "variants", false)).toBe("一键 3 方案");
    expect(resolveAutoCtaLabel("", "reference", true)).toBe("一键迁移");
    expect(resolveAutoCtaLabel("", "auto", true)).toBe("一键迁移");
    expect(resolveAutoCtaLabel("微调", "auto", false)).toBe("执行");

    const base = createDefaultRecipe();
    const baselineRes = runLocalDeterministicAgent("", "baseline", base, []);
    expect(baselineRes.routeTier).toBe("tier_0a");
    expect(baselineRes.recipe?.detail.denoise_luma).toBeGreaterThan(0);
    expect(baselineRes.recipe?.detail.denoise_chroma).toBeGreaterThan(0);
    expect(baselineRes.recipe?.grain.amount).toBe(0);

    const zeroAuto = runLocalDeterministicAgent("", "auto", base, []);
    expect(zeroAuto.recipe?.tone.shadows).toBeGreaterThan(0);
    expect(zeroAuto.recipe?.grain.amount).toBe(0);
  });
});

describe("Fetch SSE Frame Parser & Aspect Crop Compensation", () => {
  it("parses multiple SSE frames, retains incomplete tail remainder, and skips corrupt JSON without wrapping fake events", () => {
    const raw =
      `id: 1\nevent: route\ndata: {"tier":"tier_1"}\n\n` +
      `id: 2\nevent: preview_candidate\ndata: {broken_json\n\n` +
      `id: 3\nevent: preview_candidate\ndata: {"recipe":{"tone":{"exposure":0.35}}}\n\n` +
      `id: 4\nevent: tool_start\ndata: {"tool":"propose`;

    const { events, remainder, invalidFrames } = parseSseChunkBuffer(raw);
    expect(events).toHaveLength(2);
    expect(invalidFrames).toBe(1);
    expect(events[0]).toEqual({ id: "1", event: "route", data: { tier: "tier_1" } });
    expect(events[1]).toEqual({
      id: "3",
      event: "preview_candidate",
      data: { recipe: { tone: { exposure: 0.35 } } },
    });
    expect(remainder).toContain("tool_start");
  });

  it("computes aspect-ratio-compensated normalized crop rects across rotations", () => {
    // 6000x4000 landscape -> 1:1 MUST produce 4000x4000 (cw=2/3, ch=1.0)
    const sqLand = computeAspectCropRect(6000, 4000, 0, 1);
    expect(sqLand.width).toBeCloseTo(2 / 3, 4);
    expect(sqLand.height).toBeCloseTo(1.0, 5);
    expect(sqLand.x).toBeCloseTo(1 / 6, 4);
    expect(sqLand.y).toBeCloseTo(0, 5);
    expect(6000 * sqLand.width).toBeCloseTo(4000, 1);
    expect(4000 * sqLand.height).toBeCloseTo(4000, 1);

    // 6000x4000 rotated 90° (4000x6000 portrait) -> 1:1 MUST produce 4000x4000 (cw=1.0, ch=2/3)
    const sqRot = computeAspectCropRect(6000, 4000, 90, 1);
    expect(sqRot.width).toBeCloseTo(1.0, 5);
    expect(sqRot.height).toBeCloseTo(2 / 3, 4);
    expect(sqRot.x).toBeCloseTo(0, 5);
    expect(sqRot.y).toBeCloseTo(1 / 6, 4);
    expect(4000 * sqRot.width).toBeCloseTo(4000, 1);
    expect(6000 * sqRot.height).toBeCloseTo(4000, 1);

    // 6000x4000 -> 16:9 yields full width 6000 and height 3375
    const wide = computeAspectCropRect(6000, 4000, 0, 16 / 9);
    expect(wide.width).toBeCloseTo(1.0, 5);
    expect(wide.height).toBeCloseTo(27 / 32, 5);
    expect(4000 * wide.height).toBeCloseTo(3375, 1);

    // Free aspect resets to full frame
    expect(computeAspectCropRect(6000, 4000, 0, null)).toEqual({
      x: 0,
      y: 0,
      width: 1,
      height: 1,
    });
  });
});

describe("3D LUT .cube & Honest Lightroom .xmp", () => {
  it("generates valid 17^3 builtin LUTs and parses roundtripped .cube files", () => {
    const lut = buildBuiltinLut3D("fuji_classic_chrome", 17);
    expect(lut.size).toBe(17);
    expect(lut.data.length).toBe(17 * 17 * 17 * 4);

    const rec = createDefaultRecipe();
    rec.look = { look_id: "kodak_portra_400", strength: 85 };
    const cubeText = generateClientCubeText(rec, "Portra Test", 17);
    const parsed = parseCubeLut(cubeText);
    expect(parsed.size).toBe(17);
    expect(parsed.data.length).toBe(17 * 17 * 17 * 4);
  });

  it("rejects invalid .cube grid sizes and 1D LUTs, and parses DOMAIN_MIN/MAX", () => {
    expect(() => parseCubeLut("LUT_3D_SIZE 16\n0 0 0\n")).toThrow();
    expect(() => parseCubeLut("LUT_1D_SIZE 33\n0 0 0\n")).toThrow();

    const rows: string[] = [];
    for (let i = 0; i < 17 * 17 * 17; i++) {
      rows.push("0.1 0.2 0.3");
    }
    const domainCube = [
      'TITLE "Domain Test"',
      "DOMAIN_MIN -0.1 0.0 0.05",
      "DOMAIN_MAX 1.2 1.1 0.95",
      "LUT_3D_SIZE 17",
      ...rows,
    ].join("\n");
    const parsed = parseCubeLut(domainCube);
    expect(parsed.size).toBe(17);
    expect(parsed.domainMin).toEqual([-0.1, 0, 0.05]);
    expect(parsed.domainMax).toEqual([1.2, 1.1, 0.95]);
  });

  it("normalizes nested Critic envelopes and Batch envelopes safely without NaN", () => {
    expect(normalizeCritic({})).toBeNull();
    expect(normalizeCritic({ verdict: "PASS" })).toBeNull();

    const nested = normalizeCritic({
      critic: {
        verdict: "WARN",
        score: 84.5,
        checks: [
          {
            id: "highlight_clip",
            status: "WARN",
            value: 3.1,
            threshold: "<= 2.0%",
            message: "高光轻微溢出",
          },
          {
            id: "corrupt_check",
            status: "GARBAGE_STATE",
            value: 0,
            message: "未知状态不得伪装 PASS",
          },
        ],
      },
    });
    expect(nested).not.toBeNull();
    expect(nested?.verdict).toBe("WARN");
    expect(nested?.score).toBe(84.5);
    expect(nested?.checks[0].name).toBe("highlight_clip");
    expect(nested?.checks[0].threshold).toBe("<= 2.0%");
    expect(nested?.checks[1].status).toBe("UNKNOWN");

    const batch = normalizeBatchEnvelope(
      {
        batch_id: "b_1",
        repaired_count: 2,
        applied: 2,
        clusters: [
          {
            cluster_id: "c_0",
            label: "室内暖光",
            anchor_asset_id: "a_1",
            asset_ids: ["a_1", "a_2"],
            ev_std: 0.42,
            cct_std: 310,
          },
        ],
        items: [
          {
            asset_id: "a_1",
            filename: "01.jpg",
            cluster_id: "c_0",
            is_anchor: true,
            delta_ev: 0,
            delta_cct: 0,
            recipe: { version: 2, tone: { exposure: 0.4 } },
          },
          {
            asset_id: "a_2",
            filename: "02.jpg",
            cluster_id: "c_0",
            delta_ev: 0.65,
            delta_cct: -280,
            is_outlier: true,
          },
        ],
      },
      "proj_1",
      [],
    );
    expect(batch.batch_id).toBe("b_1");
    expect(batch.repaired_count).toBe(2);
    expect(batch.applied).toBe(2);
    expect(batch.clusters).toHaveLength(1);
    expect(batch.clusters[0].items).toHaveLength(2);
    expect(batch.clusters[0].items[0].recipe?.tone.exposure).toBeCloseTo(0.4, 4);
    expect(batch.clusters[0].items[1].is_outlier).toBe(true);
    expect(batch.clusters[0].items[1].delta_ev).toBe(0.65);
  });

  it("validates slider inline numeric strings strictly without silent mutation", () => {
    expect(parseStrictSliderNumber("0.35")).toBe(0.35);
    expect(parseStrictSliderNumber("+1.5")).toBe(1.5);
    expect(parseStrictSliderNumber("-42")).toBe(-42);
    expect(parseStrictSliderNumber(".5")).toBe(0.5);
    expect(parseStrictSliderNumber("1,5")).toBeNull();
    expect(parseStrictSliderNumber("1e2")).toBeNull();
    expect(parseStrictSliderNumber("1.2.3")).toBeNull();
    expect(parseStrictSliderNumber("--5")).toBeNull();
    expect(parseStrictSliderNumber("")).toBeNull();
  });
});

describe("KromaApiClient Auth, Error Status, Audit & Export Contracts", () => {
  const originalFetch = globalThis.fetch;

  afterEach(() => {
    globalThis.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it("preserves stored token on HTTP 429/500 and clears token ONLY on HTTP 401", async () => {
    const client = new KromaApiClient("http://localhost:8080");
    client.setToken("tok_keep_me");

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/api/v1/auth/mode")) {
        return new Response(JSON.stringify({ dev_auth_enabled: false, password_auth_enabled: true }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/api/v1/me")) {
        return new Response(JSON.stringify({ error: "rate limited" }), {
          status: 429,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response("not found", { status: 404 });
    }) as typeof fetch;

    const rateLimited = await client.initSession();
    expect(rateLimited.authenticated).toBe(false);
    expect(rateLimited.serverReachable).toBe(true);
    expect(client.getToken()).toBe("tok_keep_me");

    // Now return 401 on /me -> MUST clear token and report production unauthenticated state
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input);
      if (url.endsWith("/api/v1/auth/mode")) {
        return new Response(JSON.stringify({ dev_auth_enabled: false, password_auth_enabled: true }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.endsWith("/api/v1/me")) {
        return new Response(JSON.stringify({ error: "unauthorized" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response("not found", { status: 404 });
    }) as typeof fetch;

    const expired = await client.initSession();
    expect(expired.authenticated).toBe(false);
    expect(expired.serverReachable).toBe(true);
    expect(expired.authMode.dev_auth_enabled).toBe(false);
    expect(client.getToken()).toBeNull();
  });

  it("never falls back to propagateBatch when auditBatch fails, and sends recipe on exportAsset", async () => {
    const client = new KromaApiClient("http://localhost:8080");
    client.setToken("tok_valid");

    const calledUrls: string[] = [];
    let capturedExportBody: Record<string, unknown> | null = null;

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      calledUrls.push(url);
      if (url.includes("/audit")) {
        return new Response(JSON.stringify({ error: "vlm quota exceeded" }), {
          status: 503,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (url.includes("/export")) {
        capturedExportBody = JSON.parse(String(init?.body ?? "{}")) as Record<string, unknown>;
        return new Response(new Blob(["ok"]), {
          status: 200,
          headers: { "Content-Type": "image/jpeg" },
        });
      }
      return new Response("{}", { status: 200 });
    }) as typeof fetch;

    await expect(client.auditBatch("batch_1", "cl_1")).rejects.toBeInstanceOf(ApiError);
    expect(calledUrls.some((u) => u.includes("/propagate"))).toBe(false);

    const rec = createDefaultRecipe();
    rec.tone.exposure = 0.75;
    await client.exportAsset("asset_1", { format: "jpeg", quality: 92, recipe: rec });
    expect(capturedExportBody).not.toBeNull();
    expect((capturedExportBody as unknown as { recipe?: { tone?: { exposure?: number } } }).recipe?.tone?.exposure).toBe(0.75);
  });

  it("preserves server scope and separates tenant_content vs project_content in getTaste", async () => {
    const client = new KromaApiClient("http://localhost:8080");
    client.setToken("tok_valid");

    globalThis.fetch = vi.fn(async () => {
      return new Response(
        JSON.stringify({
          scope: "project",
          project_id: "proj_9",
          content: "",
          tenant_profile: { content: "全局偏胶片柔和" },
          project_profile: { content: "" },
          taste_profile: { scope: "project", content: "", merged: "全局偏胶片柔和" },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    }) as typeof fetch;

    const tp = await client.getTaste("proj_9");
    expect(tp.scope).toBe("project");
    expect(tp.project_content).toBe("");
    expect(tp.tenant_content).toBe("全局偏胶片柔和");
    expect(tp.content).toBe("");
    expect(tp.merged_content).toBe("全局偏胶片柔和");
  });

  it("resumes SSE stream via Last-Event-ID on premature EOF without synthesizing truncated tails, and parses done quota", async () => {
    const client = new KromaApiClient("http://localhost:8080");
    client.setToken("tok_valid");

    const encoder = new TextEncoder();
    const makeStream = (chunks: string[]) =>
      new ReadableStream<Uint8Array>({
        start(controller) {
          for (const c of chunks) controller.enqueue(encoder.encode(c));
          controller.close();
        },
      });

    const seenLastIds: (string | null)[] = [];
    let attempt = 0;
    globalThis.fetch = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      const hdrs = init?.headers as Record<string, string> | undefined;
      seenLastIds.push(hdrs?.["Last-Event-ID"] ?? null);
      attempt++;
      if (attempt === 1) {
        // Premature EOF with a truncated tail frame (must NOT be emitted!)
        return new Response(
          makeStream([
            `id: 10\nevent: route\ndata: {"tier":"tier_1"}\n\n`,
            `id: 11\nevent: tool_start\ndata: {"tool":"trunca`,
          ]),
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      // Second attempt replays from cursor `10` cleanly through `done` with quota!
      return new Response(
        makeStream([
          `id: 11\nevent: tool_start\ndata: {"tool":"propose_recipe"}\n\n`,
          `id: 12\nevent: done\ndata: {"status":"committed","quota":{"monthly_quota_units":10000,"used_quota_units":150,"reserved_quota_units":0,"remaining_quota_units":9850}}\n\n`,
        ]),
        { status: 200, headers: { "Content-Type": "text/event-stream" } },
      );
    }) as typeof fetch;

    const received: AgentSseEvent[] = [];
    await client.streamAgentRun("run_99", {
      onEvent: (ev) => received.push(ev),
      retryDelaysMs: [1, 1, 1],
    });

    expect(seenLastIds).toEqual([null, "10"]);
    expect(received.map((e) => e.id)).toEqual(["10", "11", "12"]);
    const doneEv = received[2];
    expect(normalizeQuota(doneEv.data)).toEqual({
      monthly_quota_units: 10000,
      used_quota_units: 150,
      reserved_quota_units: 0,
      remaining_quota_units: 9850,
    });
  });

  it("throws stream-interrupted error when SSE never delivers done across all retries, and never retries HTTP 402", async () => {
    const client = new KromaApiClient("http://localhost:8080");
    client.setToken("tok_valid");

    const encoder = new TextEncoder();
    let calls = 0;
    globalThis.fetch = vi.fn(async () => {
      calls++;
      return new Response(
        new ReadableStream<Uint8Array>({
          start(controller) {
            controller.enqueue(encoder.encode(`id: 1\nevent: route\ndata: {"tier":"tier_1"}\n\n`));
            controller.close();
          },
        }),
        { status: 200, headers: { "Content-Type": "text/event-stream" } },
      );
    }) as typeof fetch;

    await expect(
      client.streamAgentRun("run_drop", {
        onEvent: () => {},
        retryDelaysMs: [1, 1, 1],
      }),
    ).rejects.toBeInstanceOf(ApiError);
    // 1 initial attempt + 3 reconnect retries = 4 total calls
    expect(calls).toBe(4);

    // HTTP 402 Payment Required / Quota Exceeded must fail immediately without retrying
    let calls402 = 0;
    globalThis.fetch = vi.fn(async () => {
      calls402++;
      return new Response(JSON.stringify({ error: "monthly quota exceeded" }), {
        status: 402,
        headers: { "Content-Type": "application/json" },
      });
    }) as typeof fetch;

    await expect(
      client.streamAgentRun("run_402", {
        onEvent: () => {},
        retryDelaysMs: [1, 1, 1],
      }),
    ).rejects.toMatchObject({ status: 402 });
    expect(calls402).toBe(1);
  });

  it("honestly discloses unmapped 3D LUT and local masks in XMP export", () => {
    const rec = createDefaultRecipe();
    rec.look = { look_id: "cinematic_teal_orange", strength: 90 };
    rec.local_ops.push({
      id: "loc_1",
      name: "天空",
      enabled: true,
      opacity: 100,
      invert: false,
      target: { kind: "region", region: "sky", feather: 0.2 },
      adjust: createDefaultLocalAdjust(),
    });
    const out = generateClientXmpText(rec);
    expect(out.xmp).toContain("crs:Temperature");
    expect(out.unmappedNotes.length).toBe(2);
  });
});
