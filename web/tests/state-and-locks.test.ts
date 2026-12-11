import { describe, expect, it } from "vitest";
import { parseSseChunkBuffer } from "../src/api/client";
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

    const { recipe, blocked } = enforceFieldLocks(base, candidate, ["wb", "local:loc_skin"]);
    expect(recipe.wb.temp).toBe(5800);
    expect(recipe.tone.exposure).toBe(0.6);
    expect(recipe.local_ops[0].adjust.exposure).toBe(0.25);
    expect(blocked).toEqual(["wb", "local:loc_skin"]);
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
    expect(res.variants?.[0].critic.verdict).toBe("PASS");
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

  it("rejects invalid .cube grid sizes", () => {
    expect(() => parseCubeLut("LUT_3D_SIZE 16\n0 0 0\n")).toThrow();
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
