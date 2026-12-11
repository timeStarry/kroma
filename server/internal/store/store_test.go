package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "kroma.db"))
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestWALDualPoolReadOnlyAndPragmas(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	var mode string
	if err := st.ReadDB().QueryRowContext(ctx, `PRAGMA journal_mode;`).Scan(&mode); err != nil {
		t.Fatalf("pragma journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("expected WAL journal_mode, got %q", mode)
	}

	var fk int
	if err := st.ReadDB().QueryRowContext(ctx, `PRAGMA foreign_keys;`).Scan(&fk); err != nil {
		t.Fatalf("pragma foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}

	// readDB must reject writes because query_only=1
	if _, err := st.ReadDB().ExecContext(ctx, `INSERT INTO tenants(id, name, quota_reset_at, created_at) VALUES('t_bad', 'bad', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err == nil {
		t.Fatalf("expected readDB write to fail under query_only=1")
	}
}

func TestMultiTenantIsolationAndOptimisticHead(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	tenA, err := st.CreateTenant(ctx, Tenant{Name: "Studio A", MonthlyQuotaUnits: 500})
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}
	tenB, err := st.CreateTenant(ctx, Tenant{Name: "Studio B", MonthlyQuotaUnits: 500})
	if err != nil {
		t.Fatalf("CreateTenant B: %v", err)
	}

	projA, err := st.CreateProject(ctx, Project{TenantID: tenA.ID, Name: "Proj A"})
	if err != nil {
		t.Fatalf("CreateProject A: %v", err)
	}
	// Cross-tenant project read blocked
	if _, err := st.GetProject(ctx, tenB.ID, projA.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant GetProject, got %v", err)
	}

	assetA, rev0, err := st.CreateAssetWithInitialRevision(ctx, Asset{
		TenantID:  tenA.ID,
		ProjectID: projA.ID,
		Filename:  "portrait.jpg",
		SrcKey:    "t/" + tenA.ID + "/assets/a1/src.jpg",
	}, Revision{RecipeJSON: `{"version":2}`})
	if err != nil {
		t.Fatalf("CreateAssetWithInitialRevision: %v", err)
	}
	// Cross-tenant asset & revision read blocked
	if _, err := st.GetAsset(ctx, tenB.ID, assetA.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant GetAsset, got %v", err)
	}
	if _, err := st.GetRevision(ctx, tenB.ID, rev0.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant GetRevision, got %v", err)
	}

	// Optimistic locking: first commit succeeds
	rev1, err := st.CommitRevision(ctx, Revision{
		TenantID:   tenA.ID,
		AssetID:    assetA.ID,
		AuthorType: "user",
		RecipeJSON: `{"version":2,"tone":{"exposure":0.3}}`,
		Summary:    "manual tweak",
	}, rev0.ID)
	if err != nil {
		t.Fatalf("CommitRevision rev1: %v", err)
	}

	// Stale expectedHeadID (still rev0) returns ErrHeadConflict
	_, err = st.CommitRevision(ctx, Revision{
		TenantID:   tenA.ID,
		AssetID:    assetA.ID,
		AuthorType: "agent",
		RecipeJSON: `{"version":2,"tone":{"shadows":20}}`,
		Summary:    "agent stale",
	}, rev0.ID)
	var conflict ErrHeadConflict
	if !errors.As(err, &conflict) {
		t.Fatalf("expected ErrHeadConflict, got %v", err)
	}
	if conflict.CurrentHeadID != rev1.ID {
		t.Fatalf("expected conflict current head %s, got %s", rev1.ID, conflict.CurrentHeadID)
	}
}

func TestAtomicQuotaReservationConcurrencyAndSettlement(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	ten, err := st.CreateTenant(ctx, Tenant{Name: "Quota Studio", MonthlyQuotaUnits: 100})
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}

	// Launch 10 concurrent reservations of 30 units each: at most 3 can succeed (3*30=90 <= 100)!
	var wg sync.WaitGroup
	var mu sync.Mutex
	succeeded := make([]string, 0)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			runID := newID("run")
			if _, err := st.ReserveQuota(ctx, ten.ID, runID, 30); err == nil {
				mu.Lock()
				succeeded = append(succeeded, runID)
				mu.Unlock()
			} else if !errors.Is(err, ErrQuotaExceeded) {
				t.Errorf("unexpected error in ReserveQuota: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if len(succeeded) != 3 {
		t.Fatalf("expected exactly 3 reservations to succeed out of 10 (90/100 units), got %d", len(succeeded))
	}

	// Settle first run with actual=12 (refunds 18 units), second with actual=0 (full release), third with actual=35 (slight overrun)
	if err := st.SettleQuota(ctx, ten.ID, succeeded[0], 12); err != nil {
		t.Fatalf("SettleQuota 0: %v", err)
	}
	// Idempotent double settle should NOT double-charge
	if err := st.SettleQuota(ctx, ten.ID, succeeded[0], 12); err != nil {
		t.Fatalf("SettleQuota 0 repeat: %v", err)
	}
	if err := st.SettleQuota(ctx, ten.ID, succeeded[1], 0); err != nil {
		t.Fatalf("SettleQuota 1: %v", err)
	}
	if err := st.SettleQuota(ctx, ten.ID, succeeded[2], 35); err != nil {
		t.Fatalf("SettleQuota 2: %v", err)
	}

	after, err := st.GetTenant(ctx, ten.ID)
	if err != nil {
		t.Fatalf("GetTenant: %v", err)
	}
	if after.ReservedQuotaUnits != 0 {
		t.Fatalf("expected reserved=0 after settlement, got %d", after.ReservedQuotaUnits)
	}
	if after.UsedQuotaUnits != 47 {
		t.Fatalf("expected used=47 (12+0+35), got %d", after.UsedQuotaUnits)
	}
}

func TestTasteProfileLengthLimit(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	ten, _ := st.CreateTenant(ctx, Tenant{Name: "Taste Studio"})

	if _, err := st.UpsertTasteProfile(ctx, ten.ID, "", "偏好富士经典负片，皮肤保留通透自然，高光柔和不过曝。"); err != nil {
		t.Fatalf("valid taste profile failed: %v", err)
	}
	if _, err := st.UpsertTasteProfile(ctx, ten.ID, "", strings.Repeat("色", 601)); !errors.Is(err, ErrTasteProfileTooLong) {
		t.Fatalf("expected ErrTasteProfileTooLong for 601 runes, got %v", err)
	}
}

func TestAssetRoleFilteringChronologicalRevisionsAndQuotaReset(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Create tenant whose quota_reset_at is already in the past and used_quota_units == monthly_quota_units
	past := time.Now().UTC().Add(-2 * time.Hour)
	ten, err := st.CreateTenant(ctx, Tenant{
		Name:              "Reset Studio",
		MonthlyQuotaUnits: 100,
		UsedQuotaUnits:    100,
		QuotaResetAt:      past,
	})
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}

	// ReserveQuota MUST automatically reset used_quota_units to 0 when quota_reset_at elapsed!
	if _, err := st.ReserveQuota(ctx, ten.ID, "run_after_reset", 40); err != nil {
		t.Fatalf("expected quota auto-reset on elapsed quota_reset_at, got: %v", err)
	}
	tenAfter, _ := st.GetTenant(ctx, ten.ID)
	if tenAfter.UsedQuotaUnits != 0 || tenAfter.ReservedQuotaUnits != 40 || !tenAfter.QuotaResetAt.After(time.Now().UTC()) {
		t.Fatalf("unexpected tenant state after rollover: %+v", tenAfter)
	}

	// Verify asset_role='reference' is filtered out of ListAssetsByProject
	proj, _ := st.CreateProject(ctx, Project{TenantID: ten.ID, Name: "P1"})
	photo, rev0, err := st.CreateAssetWithInitialRevision(ctx, Asset{
		TenantID: ten.ID, ProjectID: proj.ID, Filename: "main.jpg", AssetRole: "photo",
	}, Revision{RecipeJSON: `{"version":2}`})
	if err != nil {
		t.Fatalf("create photo: %v", err)
	}
	if rev0.CriticJSON != "" {
		t.Fatalf("expected empty critic_json when no critic run, got %q", rev0.CriticJSON)
	}
	_, _, err = st.CreateAssetWithInitialRevision(ctx, Asset{
		TenantID: ten.ID, ProjectID: proj.ID, Filename: "ref.jpg", AssetRole: "reference",
	}, Revision{RecipeJSON: `{"version":2}`})
	if err != nil {
		t.Fatalf("create reference: %v", err)
	}
	listed, err := st.ListAssetsByProject(ctx, ten.ID, proj.ID)
	if err != nil || len(listed) != 1 || listed[0].ID != photo.ID {
		t.Fatalf("expected ListAssetsByProject to exclude reference assets, got %+v", listed)
	}

	// Chronological ListRevisions (oldest -> newest)
	rev1, _ := st.CommitRevision(ctx, Revision{TenantID: ten.ID, AssetID: photo.ID, AuthorType: "user", RecipeJSON: `{"version":2}`, Summary: "v1"}, rev0.ID)
	rev2, _ := st.CommitRevision(ctx, Revision{TenantID: ten.ID, AssetID: photo.ID, AuthorType: "agent", RecipeJSON: `{"version":2}`, Summary: "v2"}, rev1.ID)
	revs, err := st.ListRevisions(ctx, ten.ID, photo.ID, 10)
	if err != nil || len(revs) != 3 || revs[0].ID != rev0.ID || revs[1].ID != rev1.ID || revs[2].ID != rev2.ID {
		t.Fatalf("expected chronological revision order [rev0, rev1, rev2], got %+v", revs)
	}

	// ListLatestRevisions returns the latest N in chronological order (never dropping head!)
	latest2, err := st.ListLatestRevisions(ctx, ten.ID, photo.ID, 2)
	if err != nil || len(latest2) != 2 || latest2[0].ID != rev1.ID || latest2[1].ID != rev2.ID {
		t.Fatalf("expected ListLatestRevisions(2) = [rev1, rev2], got %+v", latest2)
	}

	// MarkInterruptedJobsFailed marks stale runs/exports failed AND releases orphaned quota reservations
	if _, err := st.ReserveQuota(ctx, ten.ID, "run_crashed", 20); err != nil {
		t.Fatalf("ReserveQuota crashed: %v", err)
	}
	_, err = st.CreateAgentRun(ctx, AgentRun{
		ID: "run_crashed", TenantID: ten.ID, AssetID: photo.ID, BaseRevisionID: rev2.ID,
		Mode: "standard", Route: "standard", Prompt: "crash", Status: "running",
	})
	if err != nil {
		t.Fatalf("CreateAgentRun: %v", err)
	}
	_, err = st.CreateExportJob(ctx, ExportJob{
		ID: "exp_crashed", TenantID: ten.ID, ProjectID: proj.ID, Format: "zip_jpeg", Status: "running",
	})
	if err != nil {
		t.Fatalf("CreateExportJob: %v", err)
	}
	runsN, expN, err := st.MarkInterruptedJobsFailed(ctx)
	if err != nil || runsN != 1 || expN != 1 {
		t.Fatalf("MarkInterruptedJobsFailed: runs=%d exports=%d err=%v", runsN, expN, err)
	}
	crashedRun, _ := st.GetAgentRun(ctx, ten.ID, "run_crashed")
	crashedExp, _ := st.GetExportJob(ctx, ten.ID, "exp_crashed")
	if crashedRun.Status != "failed" || crashedExp.Status != "failed" {
		t.Fatalf("expected interrupted run/export marked failed, got run=%s exp=%s", crashedRun.Status, crashedExp.Status)
	}
	tenRecovered, _ := st.GetTenant(ctx, ten.ID)
	if tenRecovered.ReservedQuotaUnits != 40 { // only run_after_reset's 40 remains; run_crashed's 20 was released!
		t.Fatalf("expected orphaned 20 quota units released (40 left), got %d", tenRecovered.ReservedQuotaUnits)
	}
}
