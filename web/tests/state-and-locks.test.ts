import { describe, expect, it } from "vitest";
import {
  normalizeBatchEnvelope,
  normalizeCritic,
  parseSseChunkBuffer,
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
  createDefaultLocalAdjust,
  createDefaultRecipe,
  enforceFieldLocks,
  formatLockLabel,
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

  it("generates 3 blind-selection variants with Critic reports", () => {
    const base = createDefaultRecipe();
    const res = runLocalDeterministicAgent("生成 3 方案", "variants", base, []);
    expect(res.routeTier).toBe("tier_1_variants");
    expect(res.variants).toHaveLength(3);
    expect(res.variants?.[0].critic?.verdict).toBe("PASS");
  });
});

describe("Fetch SSE Frame Parser", () => {
  it("parses multiple SSE frames and retains incomplete tail remainder", () => {
    const raw =
      `id: 1\nevent: route\ndata: {"tier":"tier_1"}\n\n` +
      `id: 2\nevent: preview_candidate\ndata: {"recipe":{"tone":{"exposure":0.35}}}\n\n` +
      `id: 3\nevent: tool_start\ndata: {"tool":"propose`;

    const { events, remainder } = parseSseChunkBuffer(raw);
    expect(events).toHaveLength(2);
    expect(events[0]).toEqual({ id: "1", event: "route", data: { tier: "tier_1" } });
    expect(events[1].event).toBe("preview_candidate");
    expect(remainder).toContain("tool_start");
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
        ],
      },
    });
    expect(nested).not.toBeNull();
    expect(nested?.verdict).toBe("WARN");
    expect(nested?.score).toBe(84.5);
    expect(nested?.checks[0].name).toBe("highlight_clip");
    expect(nested?.checks[0].threshold).toBe("<= 2.0%");

    const batch = normalizeBatchEnvelope(
      {
        batch_id: "b_1",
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
    expect(batch.clusters).toHaveLength(1);
    expect(batch.clusters[0].items).toHaveLength(2);
    expect(batch.clusters[0].items[1].is_outlier).toBe(true);
    expect(batch.clusters[0].items[1].delta_ev).toBe(0.65);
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
