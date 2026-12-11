import { describe, expect, it } from "vitest";
import {
  blendRecipes,
  buildMonotoneCurveLut,
  canonicalizeRecipe,
  cloneRecipe,
  createDefaultLocalAdjust,
  createDefaultRecipe,
  diffRecipes,
  RecipeHistory,
  serializeSparseRecipe,
} from "../src/engine/recipe";

describe("EditRecipe v2 schema, canonicalization & sparse serialization", () => {
  it("constructs an identity default recipe matching CONTRACTS.md", () => {
    const r = createDefaultRecipe();
    expect(r.version).toBe(2);
    expect(r.wb.mode).toBe("as_shot");
    expect(r.wb.temp).toBe(5500);
    expect(r.wb.tint).toBe(0);
    expect(r.tone.exposure).toBe(0);
    expect(r.color_grading.blending).toBe(50);
    expect(r.look.look_id).toBeNull();
    expect(r.look.strength).toBe(100);
    expect(r.grain.size).toBe(25);
    expect(r.grain.roughness).toBe(50);
    expect(r.local_ops).toHaveLength(0);
  });

  it("canonicalizes out-of-range fields, clamps local_ops to 8, and sanitizes curves", () => {
    const raw = {
      geometry: {
        crop: { x: 0.8, y: 0.8, width: 0.5, height: 0.5 },
        angle: 90,
        rotate_90: 450,
      },
      wb: { mode: "custom", temp: 99999, tint: -500 },
      tone: { exposure: 12, contrast: -200, highlights: 150 },
      curve: {
        rgb: [
          [1.2, 1.3],
          [0.5, 0.6],
          [0.5, 0.7], // duplicate x removed
          [-0.2, -0.1],
        ],
      },
      local_ops: Array.from({ length: 12 }, (_, i) => ({
        id: `op_${i}`,
        target: { kind: "region", region: "sky", feather: 2.0 },
        adjust: { exposure: 9.0, clarity: -150 },
      })),
      grain: { amount: 150, size: 2, roughness: -10 },
    };

    const c = canonicalizeRecipe(raw);
    expect(c.geometry.crop.x).toBeCloseTo(0.5, 5);
    expect(c.geometry.crop.width).toBeCloseTo(0.5, 5);
    expect(c.geometry.angle).toBe(45);
    expect(c.geometry.rotate_90).toBe(90);
    expect(c.wb.temp).toBe(20000);
    expect(c.wb.tint).toBe(-150);
    expect(c.tone.exposure).toBe(5);
    expect(c.tone.contrast).toBe(-100);
    expect(c.tone.highlights).toBe(100);
    expect(c.curve.rgb).toEqual([
      [0, 0],
      [0.5, 0.7],
      [1, 1],
    ]);
    expect(c.local_ops).toHaveLength(8);
    expect(c.local_ops[0].adjust.exposure).toBe(4);
    expect(c.local_ops[0].adjust.clarity).toBe(-100);
    expect(c.grain.amount).toBe(100);
    expect(c.grain.size).toBe(10);
    expect(c.grain.roughness).toBe(0);
  });

  it("serializes sparse non-default fields only", () => {
    const def = createDefaultRecipe();
    expect(serializeSparseRecipe(def)).toEqual({ version: 2 });

    const r = cloneRecipe(def);
    r.tone.exposure = 0.45;
    r.look.look_id = "kodak_portra_400";
    const sparse = serializeSparseRecipe(r);
    expect(sparse).toEqual({
      version: 2,
      tone: { exposure: 0.45 },
      look: { look_id: "kodak_portra_400" },
    });
  });
});

describe("Fritsch-Carlson Monotone Cubic Hermite Curve LUT", () => {
  it("returns exact identity when < 2 points", () => {
    const lut = buildMonotoneCurveLut([]);
    expect(lut).toHaveLength(256);
    expect(lut[0]).toBeCloseTo(0, 6);
    expect(lut[128]).toBeCloseTo(128 / 255, 6);
    expect(lut[255]).toBeCloseTo(1, 6);
  });

  it("guarantees monotonicity with zero overshoot on steep S-curve & flat plateau", () => {
    // Classic flat-plateau monotonicity stress test
    const pts: [number, number][] = [
      [0, 0],
      [0.25, 0.1],
      [0.5, 0.8],
      [0.75, 0.8],
      [1, 1],
    ];
    const lut = buildMonotoneCurveLut(pts);
    for (let i = 1; i < 256; i++) {
      expect(lut[i]).toBeGreaterThanOrEqual(lut[i - 1] - 1e-6);
    }
    // Plateau [0.5, 0.75] must stay strictly at 0.8 with no cubic overshoot
    for (let i = 128; i <= 191; i++) {
      expect(lut[i]).toBeCloseTo(0.8, 3);
    }
  });
});

describe("diffRecipes & RecipeHistory Undo/Redo", () => {
  it("produces impact-sorted Parameter Diff Chips with region & control linkage", () => {
    const before = createDefaultRecipe();
    const after = cloneRecipe(before);
    after.look.look_id = "fuji_classic_chrome";
    after.look.strength = 85;
    after.tone.exposure = 0.4;
    after.local_ops.push({
      id: "loc_sky",
      name: "天空压暗",
      enabled: true,
      opacity: 100,
      invert: false,
      target: { kind: "region", region: "sky", feather: 0.2 },
      adjust: { ...createDefaultLocalAdjust(), exposure: -0.7 },
    });

    const chips = diffRecipes(before, after);
    expect(chips.length).toBe(3);
    expect(chips[0].section).toBe("look");
    const skyChip = chips.find((c) => c.section === "local_ops");
    expect(skyChip?.region).toBe("sky");
    expect(skyChip?.controlId).toBe("ctrl-local-loc_sky");
  });

  it("maps grain, color grading zones, and HSL bands cleanly on Diff Chips", () => {
    const before = createDefaultRecipe();
    const after = cloneRecipe(before);
    after.grain.amount = 42;
    after.color_grading.shadows.sat = 28;
    after.color_grading.shadows.hue = 215;
    after.hsl.blue.s = -30;

    const chips = diffRecipes(before, after);
    const grainChip = chips.find((c) => c.section === "grain");
    expect(grainChip?.controlId).toBe("ctrl-grain-amount");

    const cgChip = chips.find((c) => c.section === "color_grading");
    expect(cgChip?.wheelZone).toBe("shadows");

    const hslChip = chips.find((c) => c.section === "hsl");
    expect(hslChip?.hslBand).toBe("blue");
  });

  it("blends base and agent recipes continuously across 0%..150%", () => {
    const base = createDefaultRecipe();
    base.tone.exposure = 0.2;
    base.wb.temp = 5500;

    const target = cloneRecipe(base);
    target.tone.exposure = 1.2;
    target.wb.temp = 6500;
    target.look = { look_id: "kodak_portra_400", strength: 80 };
    target.local_ops.push({
      id: "loc_1",
      name: "天空",
      enabled: true,
      opacity: 80,
      invert: false,
      target: { kind: "region", region: "sky", feather: 0.2 },
      adjust: { ...createDefaultLocalAdjust(), exposure: -0.6 },
    });

    const at0 = blendRecipes(base, target, 0);
    expect(at0.tone.exposure).toBeCloseTo(0.2, 4);
    expect(at0.look.look_id).toBeNull();
    expect(at0.local_ops).toHaveLength(0);

    const at50 = blendRecipes(base, target, 0.5);
    expect(at50.tone.exposure).toBeCloseTo(0.7, 4);
    expect(at50.wb.temp).toBeCloseTo(6000, 1);
    expect(at50.look.look_id).toBe("kodak_portra_400");
    expect(at50.look.strength).toBeCloseTo(40, 2);
    expect(at50.local_ops[0].adjust.exposure).toBeCloseTo(-0.3, 4);

    const at150 = blendRecipes(base, target, 1.5);
    expect(at150.tone.exposure).toBeCloseTo(1.7, 4);
    expect(at150.look.strength).toBe(100); // clamped to 100
    expect(at150.local_ops[0].adjust.exposure).toBeCloseTo(-0.9, 4);
  });

  it("supports undo, redo, drag coalescing, and truncates redo tail on new edit", () => {
    const base = createDefaultRecipe();
    const hist = new RecipeHistory(base);
    expect(hist.canUndo).toBe(false);
    expect(hist.canRedo).toBe(false);

    const step1 = cloneRecipe(base);
    step1.tone.exposure = 0.2;
    hist.push(step1, "tone.exposure");

    const step1Drag = cloneRecipe(base);
    step1Drag.tone.exposure = 0.5;
    hist.push(step1Drag, "tone.exposure"); // coalesces with step1
    expect(hist.size).toBe(2);

    const step2 = cloneRecipe(step1Drag);
    step2.tone.contrast = 20;
    hist.push(step2, "tone.contrast");
    expect(hist.size).toBe(3);

    const undone = hist.undo();
    expect(undone?.tone.contrast).toBe(0);
    expect(undone?.tone.exposure).toBe(0.5);
    expect(hist.canRedo).toBe(true);

    const redone = hist.redo();
    expect(redone?.tone.contrast).toBe(20);

    // Branch after undo clears redo
    hist.undo();
    const branch = cloneRecipe(step1Drag);
    branch.wb.temp = 6200;
    hist.push(branch);
    expect(hist.canRedo).toBe(false);
    expect(hist.current.wb.temp).toBe(6200);
  });
});
