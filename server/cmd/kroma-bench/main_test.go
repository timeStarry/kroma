package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kroma/server/internal/engine"
)

func TestBenchDryRunAblationReport(t *testing.T) {
	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "sample.jpg")
	eng := engine.NewFakeEngine()
	if _, err := eng.PrepareAsset(context.Background(), engine.PrepareAssetParams{
		SrcPath: imgPath, WorkOutPath: imgPath,
		ThumbOutPath: filepath.Join(tmp, "t.jpg"), AIProxyOutPath: filepath.Join(tmp, "p.jpg"),
	}); err != nil {
		t.Fatalf("prepare test image: %v", err)
	}

	rendersDir := filepath.Join(tmp, "renders")
	rep, err := RunBenchmark(context.Background(), BenchConfig{
		Cases: []BenchCase{
			{
				ID:             "case_01",
				Name:           "逆光人像与锁保护",
				ImagePath:      imgPath,
				Mode:           "standard",
				Prompt:         "调出富士经典负片质感",
				FollowUpPrompt: "天空再压暗一点",
				LockedFields:   []string{"wb.temp", "grain.amount"},
			},
		},
		Engine:         eng,
		LLM:            newDryRunMockLLM(),
		VLMModel:       "gpt-5.4",
		FastModel:      "gpt-5.4-mini",
		EnableJudge:    true,
		JudgeModel:     "gpt-5.4",
		SaveRendersDir: rendersDir,
		DryRun:         true,
		WorkDir:        tmp,
	})
	if err != nil {
		t.Fatalf("RunBenchmark: %v", err)
	}
	for _, fn := range []string{"original.jpg", "group_a_naive.jpg", "group_b_harness.jpg", "before_after_a.jpg", "before_after_b.jpg", "ab_compare_sheet.jpg"} {
		if st, serr := os.Stat(filepath.Join(rendersDir, "case_01", fn)); serr != nil || st.Size() == 0 {
			t.Fatalf("expected saved render artifact %s, err=%v", fn, serr)
		}
	}

	// Group B (Harness) MUST enforce 100% lock zero-overwrite while Group A (Naive) violates locks!
	if rep.GroupBSummary.LockZeroOverwrite != 1.0 {
		t.Fatalf("expected Group B lock zero-overwrite = 100%%, got %.2f", rep.GroupBSummary.LockZeroOverwrite)
	}
	if rep.GroupASummary.LockZeroOverwrite == 1.0 {
		t.Fatalf("expected Group A naive VLM to have lock violation in dry-run")
	}
	if rep.GroupBSummary.FinalPassRate <= rep.GroupASummary.FinalPassRate {
		t.Fatalf("expected Group B pass rate (%.2f) > Group A (%.2f)", rep.GroupBSummary.FinalPassRate, rep.GroupASummary.FinalPassRate)
	}

	outJSON := filepath.Join(tmp, "report.json")
	outMD := filepath.Join(tmp, "report.md")
	if err := writeReports(rep, outJSON, outMD); err != nil {
		t.Fatalf("writeReports: %v", err)
	}
	mdBytes, err := os.ReadFile(outMD)
	if err != nil {
		t.Fatalf("read markdown report: %v", err)
	}
	if !strings.Contains(string(mdBytes), "Group B (Kroma Harness v1.1)") {
		t.Fatalf("unexpected markdown content:\n%s", string(mdBytes))
	}
}
