package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

func TestCompositeTenantForeignKeysAndLegacyMigration(t *testing.T) {
	ctx := context.Background()

	// 1. Fresh DB enforces composite (tenant_id, id) foreign keys directly inside SQLite!
	st := openTestStore(t)
	tenA, err := st.CreateTenant(ctx, Tenant{Name: "Tenant A"})
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}
	tenB, err := st.CreateTenant(ctx, Tenant{Name: "Tenant B"})
	if err != nil {
		t.Fatalf("CreateTenant B: %v", err)
	}
	projB, err := st.CreateProject(ctx, Project{TenantID: tenB.ID, Name: "Proj B"})
	if err != nil {
		t.Fatalf("CreateProject B: %v", err)
	}

	now := nowISO()
	// Cross-tenant asset pointing to Tenant B's project MUST fail at SQLite FK layer!
	if _, err := st.writeDB.ExecContext(ctx, `
		INSERT INTO assets(id, tenant_id, project_id, filename, created_at, updated_at)
		VALUES('ast_cross', ?, ?, 'evil.jpg', ?, ?)`, tenA.ID, projB.ID, now, now); err == nil {
		t.Fatalf("expected SQLite composite FK to reject tenant_a asset pointing to tenant_b project")
	}

	// Cross-tenant taste_profiles pointing to Tenant B's project via project_fk MUST fail!
	if _, err := st.writeDB.ExecContext(ctx, `
		INSERT INTO taste_profiles(id, tenant_id, project_id, project_fk, content, updated_at)
		VALUES('tp_cross', ?, ?, ?, 'bad', ?)`, tenA.ID, projB.ID, projB.ID, now); err == nil {
		t.Fatalf("expected SQLite composite FK to reject cross-tenant taste_profiles.project_fk")
	}

	// Tenant-wide taste profile (project_id = '', project_fk = NULL) succeeds!
	if _, err := st.UpsertTasteProfile(ctx, tenA.ID, "", "偏好通透清冷"); err != nil {
		t.Fatalf("expected tenant-wide taste profile to succeed: %v", err)
	}

	// 2. Legacy DB (single-column FKs) with valid multi-tenant rows migrates cleanly & idempotently!
	legacyPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", legacyPath)
	if err != nil {
		t.Fatalf("open raw legacy db: %v", err)
	}
	legacyDDL := []string{
		`PRAGMA foreign_keys = ON;`,
		`CREATE TABLE tenants (id TEXT PRIMARY KEY, name TEXT NOT NULL, plan TEXT NOT NULL DEFAULT 'pro', monthly_quota_units INTEGER NOT NULL DEFAULT 1000, used_quota_units INTEGER NOT NULL DEFAULT 0, reserved_quota_units INTEGER NOT NULL DEFAULT 0, quota_reset_at TEXT NOT NULL, created_at TEXT NOT NULL);`,
		`CREATE TABLE users (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), email TEXT NOT NULL, display_name TEXT NOT NULL DEFAULT '', role TEXT NOT NULL DEFAULT 'owner', password_hash TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, UNIQUE(tenant_id, email));`,
		`CREATE TABLE sessions (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), user_id TEXT NOT NULL REFERENCES users(id), token_hash TEXT NOT NULL UNIQUE, expires_at TEXT NOT NULL, revoked_at TEXT, created_at TEXT NOT NULL);`,
		`CREATE TABLE api_keys (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), user_id TEXT NOT NULL REFERENCES users(id), name TEXT NOT NULL, key_prefix TEXT NOT NULL, key_hash TEXT NOT NULL UNIQUE, last_used_at TEXT, revoked_at TEXT, created_at TEXT NOT NULL);`,
		`CREATE TABLE quota_reservations (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), run_id TEXT NOT NULL UNIQUE, reserved_units INTEGER NOT NULL, actual_units INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'reserved', created_at TEXT NOT NULL, settled_at TEXT);`,
		`CREATE TABLE projects (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), name TEXT NOT NULL, description TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);`,
		`CREATE TABLE assets (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), project_id TEXT NOT NULL REFERENCES projects(id), filename TEXT NOT NULL, mime_type TEXT NOT NULL DEFAULT 'image/jpeg', bytes INTEGER NOT NULL DEFAULT 0, width INTEGER NOT NULL DEFAULT 0, height INTEGER NOT NULL DEFAULT 0, work_width INTEGER NOT NULL DEFAULT 0, work_height INTEGER NOT NULL DEFAULT 0, color_space TEXT NOT NULL DEFAULT 'srgb', asset_role TEXT NOT NULL DEFAULT 'photo', status TEXT NOT NULL DEFAULT 'uploaded', src_key TEXT NOT NULL DEFAULT '', work_key TEXT NOT NULL DEFAULT '', thumb_key TEXT NOT NULL DEFAULT '', ai_proxy_key TEXT NOT NULL DEFAULT '', exif_json TEXT NOT NULL DEFAULT '{}', analysis_json TEXT NOT NULL DEFAULT '{}', regions_json TEXT NOT NULL DEFAULT '[]', head_revision_id TEXT NOT NULL DEFAULT '', locked_fields_json TEXT NOT NULL DEFAULT '[]', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);`,
		`CREATE TABLE revisions (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), asset_id TEXT NOT NULL REFERENCES assets(id), parent_revision_id TEXT NOT NULL DEFAULT '', author_type TEXT NOT NULL DEFAULT 'user', recipe_json TEXT NOT NULL, layer_meta_json TEXT NOT NULL DEFAULT '{}', locked_fields_json TEXT NOT NULL DEFAULT '[]', critic_json TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '', intent_tags_json TEXT NOT NULL DEFAULT '[]', diff_chips_json TEXT NOT NULL DEFAULT '[]', is_branch_conflict INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);`,
		`CREATE TABLE custom_looks (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), name TEXT NOT NULL, category TEXT NOT NULL DEFAULT 'custom', kind TEXT NOT NULL DEFAULT 'recipe', description TEXT NOT NULL DEFAULT '', mood_tags_json TEXT NOT NULL DEFAULT '[]', is_monochrome INTEGER NOT NULL DEFAULT 0, lut_size INTEGER NOT NULL DEFAULT 0, recipe_json TEXT NOT NULL DEFAULT '{}', cube_key TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL);`,
		`CREATE TABLE batches (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), project_id TEXT NOT NULL REFERENCES projects(id), name TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'clustered', clusters_json TEXT NOT NULL DEFAULT '[]', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);`,
		`CREATE TABLE batch_items (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), batch_id TEXT NOT NULL REFERENCES batches(id), asset_id TEXT NOT NULL REFERENCES assets(id), cluster_id TEXT NOT NULL DEFAULT 'c1', is_anchor INTEGER NOT NULL DEFAULT 0, anchor_revision_id TEXT NOT NULL DEFAULT '', applied_revision_id TEXT NOT NULL DEFAULT '', delta_ev REAL NOT NULL DEFAULT 0, delta_cct REAL NOT NULL DEFAULT 0, deviation_score REAL NOT NULL DEFAULT 0, is_outlier INTEGER NOT NULL DEFAULT 0, preview_key TEXT NOT NULL DEFAULT '', critic_json TEXT NOT NULL DEFAULT '{}', status TEXT NOT NULL DEFAULT 'pending', updated_at TEXT NOT NULL, UNIQUE(batch_id, asset_id));`,
		`CREATE TABLE export_jobs (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), project_id TEXT NOT NULL DEFAULT '', batch_id TEXT NOT NULL DEFAULT '', asset_id TEXT NOT NULL DEFAULT '', format TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', total_items INTEGER NOT NULL DEFAULT 0, done_items INTEGER NOT NULL DEFAULT 0, output_key TEXT NOT NULL DEFAULT '', output_filename TEXT NOT NULL DEFAULT '', bytes INTEGER NOT NULL DEFAULT 0, meta_json TEXT NOT NULL DEFAULT '{}', error_msg TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);`,
		`CREATE TABLE agent_runs (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), asset_id TEXT NOT NULL DEFAULT '', batch_id TEXT NOT NULL DEFAULT '', base_revision_id TEXT NOT NULL DEFAULT '', mode TEXT NOT NULL DEFAULT 'auto', route TEXT NOT NULL DEFAULT '', prompt TEXT NOT NULL DEFAULT '', ref_asset_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'queued', result_revision_id TEXT NOT NULL DEFAULT '', usage_json TEXT NOT NULL DEFAULT '{}', error_msg TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL);`,
		`CREATE TABLE agent_events (id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL REFERENCES tenants(id), run_id TEXT NOT NULL REFERENCES agent_runs(id), event_type TEXT NOT NULL, payload_json TEXT NOT NULL, created_at TEXT NOT NULL);`,
		`CREATE TABLE sandbox_candidates (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), run_id TEXT NOT NULL REFERENCES agent_runs(id), asset_id TEXT NOT NULL REFERENCES assets(id), label TEXT NOT NULL DEFAULT '', style_hint TEXT NOT NULL DEFAULT '', recipe_json TEXT NOT NULL, critic_json TEXT NOT NULL DEFAULT '{}', region_stats_json TEXT NOT NULL DEFAULT '[]', diff_chips_json TEXT NOT NULL DEFAULT '[]', blocked_locked_fields_json TEXT NOT NULL DEFAULT '[]', clamped_fields_json TEXT NOT NULL DEFAULT '[]', preview_key TEXT NOT NULL DEFAULT '', compare_key TEXT NOT NULL DEFAULT '', expires_at TEXT NOT NULL, created_at TEXT NOT NULL);`,
		`CREATE TABLE taste_profiles (id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL REFERENCES tenants(id), project_id TEXT NOT NULL DEFAULT '', content TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL, UNIQUE(tenant_id, project_id));`,
	}
	for _, stmt := range legacyDDL {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("legacy DDL failed: %v\nSQL: %s", err, stmt)
		}
	}
	legacyInserts := []string{
		`INSERT INTO tenants(id, name, quota_reset_at, created_at) VALUES('t1','T1','2026-05-01T00:00:00.000000000Z','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO tenants(id, name, quota_reset_at, created_at) VALUES('t2','T2','2026-05-01T00:00:00.000000000Z','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO users(id, tenant_id, email, created_at) VALUES('u1','t1','u1@t1.local','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO projects(id, tenant_id, name, created_at, updated_at) VALUES('p1','t1','P1','2026-04-01T00:00:00.000000000Z','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO projects(id, tenant_id, name, created_at, updated_at) VALUES('p2','t2','P2','2026-04-01T00:00:00.000000000Z','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO assets(id, tenant_id, project_id, filename, created_at, updated_at) VALUES('a1','t1','p1','a1.jpg','2026-04-01T00:00:00.000000000Z','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO agent_runs(id, tenant_id, asset_id, batch_id, status, created_at, updated_at) VALUES('r1','t1','a1','','committed','2026-04-01T00:00:00.000000000Z','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO agent_events(tenant_id, run_id, event_type, payload_json, created_at) VALUES('t1','r1','done','{}','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO export_jobs(id, tenant_id, project_id, batch_id, asset_id, format, status, created_at, updated_at) VALUES('e1','t1','p1','','a1','jpeg','done','2026-04-01T00:00:00.000000000Z','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO taste_profiles(id, tenant_id, project_id, content, updated_at) VALUES('tp1','t1','','tenant taste','2026-04-01T00:00:00.000000000Z');`,
		`INSERT INTO taste_profiles(id, tenant_id, project_id, content, updated_at) VALUES('tp2','t1','p1','proj taste','2026-04-01T00:00:00.000000000Z');`,
	}
	for _, stmt := range legacyInserts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("legacy insert failed: %v", err)
		}
	}
	_ = rawDB.Close()

	migrated, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("Open(legacyPath) migration failed: %v", err)
	}
	// Verify migrated data preserved
	if a, err := migrated.GetAsset(ctx, "t1", "a1"); err != nil || a.Filename != "a1.jpg" {
		t.Fatalf("migrated asset missing: %+v err=%v", a, err)
	}
	if tp, err := migrated.GetTasteProfile(ctx, "t1", "p1"); err != nil || tp.Content != "proj taste" {
		t.Fatalf("migrated project taste missing: %+v err=%v", tp, err)
	}
	if evs, err := migrated.ListAgentEventsAfter(ctx, "t1", "r1", 0); err != nil || len(evs) != 1 || evs[0].ID != 1 {
		t.Fatalf("migrated agent_events missing: %+v err=%v", evs, err)
	}
	// Verify autoincrement continues strictly above 1
	ev2, err := migrated.AppendAgentEvent(ctx, "t1", "r1", "note", `{}`)
	if err != nil || ev2.ID <= 1 {
		t.Fatalf("expected autoincrement event ID > 1 after migration, got %+v err=%v", ev2, err)
	}
	// Verify SQLite now rejects cross-tenant insert on migrated DB
	if _, err := migrated.writeDB.ExecContext(ctx, `
		INSERT INTO assets(id, tenant_id, project_id, filename, created_at, updated_at)
		VALUES('a_evil', 't1', 'p2', 'evil.jpg', ?, ?)`, now, now); err == nil {
		t.Fatalf("expected migrated DB to enforce composite FK rejecting t1->p2")
	}
	_ = migrated.Close()

	// Reopening migrated DB MUST be idempotent (zero errors, skips rebuild)
	reopened, err := Open(legacyPath)
	if err != nil {
		t.Fatalf("reopening migrated DB failed: %v", err)
	}
	_ = reopened.Close()

	// 3. Corrupted legacy DB with cross-tenant mismatch MUST fail loudly instead of silently rewriting ownership!
	corruptPath := filepath.Join(t.TempDir(), "corrupt_legacy.db")
	corruptDB, _ := sql.Open("sqlite", corruptPath)
	for _, stmt := range legacyDDL {
		_, _ = corruptDB.ExecContext(ctx, stmt)
	}
	for _, stmt := range []string{
		`INSERT INTO tenants(id, name, quota_reset_at, created_at) VALUES('t1','T1','2026-05-01T00:00:00Z','2026-04-01T00:00:00Z');`,
		`INSERT INTO tenants(id, name, quota_reset_at, created_at) VALUES('t2','T2','2026-05-01T00:00:00Z','2026-04-01T00:00:00Z');`,
		`INSERT INTO projects(id, tenant_id, name, created_at, updated_at) VALUES('p2','t2','P2','2026-04-01T00:00:00Z','2026-04-01T00:00:00Z');`,
		// Corrupted cross-tenant asset row (legacy single-col FK allowed this!)
		`INSERT INTO assets(id, tenant_id, project_id, filename, created_at, updated_at) VALUES('a_bad','t1','p2','bad.jpg','2026-04-01T00:00:00Z','2026-04-01T00:00:00Z');`,
	} {
		if _, err := corruptDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed corrupt legacy db: %v", err)
		}
	}
	_ = corruptDB.Close()

	if badSt, err := Open(corruptPath); err == nil {
		_ = badSt.Close()
		t.Fatalf("expected Open(corruptPath) to FAIL loudly on cross-tenant mismatched asset row")
	} else if !strings.Contains(err.Error(), "cross-tenant integrity") || !strings.Contains(err.Error(), "a_bad") {
		t.Fatalf("expected detailed cross-tenant integrity error mentioning a_bad, got: %v", err)
	}
}

func TestRound5AtomicRunQuotaLockCheckOrdinalAndSortableTS(t *testing.T) {
	ctx := context.Background()

	// 1. Month-end rollover clamping (no Jan 31 -> Mar 3 overflow!)
	jan31 := time.Date(2026, time.January, 31, 15, 30, 0, 0, time.UTC)
	if got := nextMonthlyReset(jan31); got.Month() != time.February || got.Day() != 28 {
		t.Fatalf("expected 2026-01-31 -> 2026-02-28, got %s", got.Format(time.RFC3339))
	}
	leapJan31 := time.Date(2024, time.January, 31, 15, 30, 0, 0, time.UTC)
	if got := nextMonthlyReset(leapJan31); got.Month() != time.February || got.Day() != 29 {
		t.Fatalf("expected leap 2024-01-31 -> 2024-02-29, got %s", got.Format(time.RFC3339))
	}
	mar31 := time.Date(2026, time.March, 31, 8, 0, 0, 0, time.UTC)
	if got := nextMonthlyReset(mar31); got.Month() != time.April || got.Day() != 30 {
		t.Fatalf("expected 2026-03-31 -> 2026-04-30, got %s", got.Format(time.RFC3339))
	}

	// 2. Fixed-width zero-padded timestamps sort strictly monotonically!
	t0 := time.Date(2026, 4, 1, 12, 0, 5, 0, time.UTC)
	t1 := time.Date(2026, 4, 1, 12, 0, 5, 100_000_000, time.UTC)
	t2 := time.Date(2026, 4, 1, 12, 0, 5, 120_000_000, time.UTC)
	s0, s1, s2 := ts(t0), ts(t1), ts(t2)
	if !(s0 < s1 && s1 < s2) || len(s0) != len(s1) || len(s1) != len(s2) {
		t.Fatalf("expected fixed-width strictly sorted timestamps, got %q, %q, %q", s0, s1, s2)
	}

	st := openTestStore(t)
	ten, _ := st.CreateTenant(ctx, Tenant{Name: "R5 Studio", MonthlyQuotaUnits: 50})
	proj, _ := st.CreateProject(ctx, Project{TenantID: ten.ID, Name: "P"})
	ast, rev0, err := st.CreateAssetWithInitialRevision(ctx, Asset{
		TenantID: ten.ID, ProjectID: proj.ID, Filename: "img.jpg",
	}, Revision{RecipeJSON: `{"version":2}`, Summary: "原片"})
	if err != nil {
		t.Fatalf("CreateAsset: %v", err)
	}

	// 3. CreateAgentRunWithQuota: over-quota fails cleanly with ZERO rows in agent_runs!
	_, err = st.CreateAgentRunWithQuota(ctx, AgentRun{
		ID: "run_over", TenantID: ten.ID, AssetID: ast.ID, BaseRevisionID: rev0.ID, Mode: "standard", Route: "standard", Status: "queued",
	}, 60)
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
	if _, gerr := st.GetAgentRun(ctx, ten.ID, "run_over"); !errors.Is(gerr, ErrNotFound) {
		t.Fatalf("expected zero agent_runs row on quota rejection, got %v", gerr)
	}

	// Valid CreateAgentRunWithQuota reserves quota & creates run atomically
	runOK, err := st.CreateAgentRunWithQuota(ctx, AgentRun{
		ID: "run_ok", TenantID: ten.ID, AssetID: ast.ID, BaseRevisionID: rev0.ID, Mode: "standard", Route: "standard", Status: "queued",
	}, 20)
	if err != nil {
		t.Fatalf("CreateAgentRunWithQuota ok: %v", err)
	}
	tenMid, _ := st.GetTenant(ctx, ten.ID)
	if tenMid.ReservedQuotaUnits != 20 {
		t.Fatalf("expected reserved=20, got %d", tenMid.ReservedQuotaUnits)
	}

	// 4. FinalizeAgentRun atomically settles quota, updates run, and appends done event WITH live quota snapshot!
	doneEv, tenAfter, err := st.FinalizeAgentRun(ctx, ten.ID, runOK.ID, "standard", "committed", rev0.ID, `{}`, "", 12, map[string]any{
		"run_id": runOK.ID, "status": "committed",
	})
	if err != nil {
		t.Fatalf("FinalizeAgentRun: %v", err)
	}
	if tenAfter.MonthlyQuotaUnits != 50 || tenAfter.UsedQuotaUnits != 12 || tenAfter.ReservedQuotaUnits != 0 {
		t.Fatalf("unexpected returned tenant after FinalizeAgentRun: %+v", tenAfter)
	}
	if doneEv.EventType != "done" || doneEv.ID <= 0 {
		t.Fatalf("unexpected done event: %+v", doneEv)
	}
	var donePayload struct {
		Quota struct {
			MonthlyQuotaUnits   int64 `json:"monthly_quota_units"`
			UsedQuotaUnits      int64 `json:"used_quota_units"`
			ReservedQuotaUnits  int64 `json:"reserved_quota_units"`
			RemainingQuotaUnits int64 `json:"remaining_quota_units"`
		} `json:"quota"`
	}
	if err := json.Unmarshal([]byte(doneEv.PayloadJSON), &donePayload); err != nil {
		t.Fatalf("unmarshal done payload: %v", err)
	}
	if donePayload.Quota.MonthlyQuotaUnits != 50 || donePayload.Quota.UsedQuotaUnits != 12 || donePayload.Quota.ReservedQuotaUnits != 0 || donePayload.Quota.RemainingQuotaUnits != 38 {
		t.Fatalf("unexpected quota snapshot in done event: %+v (raw=%s)", donePayload.Quota, doneEv.PayloadJSON)
	}

	// 5. CommitRevisionWithLockCheck detects concurrent lock modification (ErrLockChanged)!
	if err := st.UpdateAssetLocks(ctx, ten.ID, ast.ID, []string{"wb.temp"}); err != nil {
		t.Fatalf("UpdateAssetLocks: %v", err)
	}
	_, err = st.CommitRevisionWithLockCheck(ctx, Revision{
		TenantID: ten.ID, AssetID: ast.ID, AuthorType: "agent", RecipeJSON: `{"version":2}`, Summary: "stale lock commit",
	}, rev0.ID, "[]")
	if !errors.Is(err, ErrLockChanged) {
		t.Fatalf("expected ErrLockChanged when locked_fields_json mutated concurrently, got %v", err)
	}
	freshAst, _ := st.GetAsset(ctx, ten.ID, ast.ID)
	rev1, err := st.CommitRevisionWithLockCheck(ctx, Revision{
		TenantID: ten.ID, AssetID: ast.ID, AuthorType: "agent", RecipeJSON: `{"version":2}`, Summary: "matching lock commit",
	}, rev0.ID, freshAst.LockedFieldsJSON)
	if err != nil {
		t.Fatalf("CommitRevisionWithLockCheck matching locks failed: %v", err)
	}

	// 6. GetRevisionByOrdinal works reliably beyond 105 revisions!
	curHead := rev1.ID
	var rev105ID string
	for i := 2; i <= 106; i++ {
		r, cerr := st.CommitRevision(ctx, Revision{
			TenantID: ten.ID, AssetID: ast.ID, AuthorType: "manual",
			RecipeJSON: fmt.Sprintf(`{"version":2,"tone":{"exposure":%.3f}}`, float64(i)*0.01),
			Summary:    fmt.Sprintf("v%d", i),
		}, curHead)
		if cerr != nil {
			t.Fatalf("commit v%d: %v", i, cerr)
		}
		curHead = r.ID
		if i == 105 {
			rev105ID = r.ID
		}
	}
	got0, err := st.GetRevisionByOrdinal(ctx, ten.ID, ast.ID, 0)
	if err != nil || got0.ID != rev0.ID {
		t.Fatalf("ordinal 0 mismatch: got %+v err=%v want %s", got0, err, rev0.ID)
	}
	got105, err := st.GetRevisionByOrdinal(ctx, ten.ID, ast.ID, 105)
	if err != nil || got105.ID != rev105ID {
		t.Fatalf("ordinal 105 mismatch: got %+v err=%v want %s", got105, err, rev105ID)
	}
	if _, err := st.GetRevisionByOrdinal(ctx, ten.ID, ast.ID, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for out-of-range ordinal, got %v", err)
	}

	// 7. ListExpiredSandboxCandidates + DeleteSandboxCandidateByID
	cand, err := st.CreateSandboxCandidate(ctx, SandboxCandidate{
		TenantID: ten.ID, RunID: runOK.ID, AssetID: ast.ID, Label: "exp",
		RecipeJSON: `{"version":2}`, PreviewKey: "t/x/p.jpg", CompareKey: "t/x/c.jpg",
		ExpiresAt: time.Now().UTC().Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateSandboxCandidate: %v", err)
	}
	expired, err := st.ListExpiredSandboxCandidates(ctx, time.Now().UTC(), 10)
	if err != nil || len(expired) != 1 || expired[0].ID != cand.ID {
		t.Fatalf("ListExpiredSandboxCandidates mismatch: %+v err=%v", expired, err)
	}
	if err := st.DeleteSandboxCandidateByID(ctx, ten.ID, cand.ID); err != nil {
		t.Fatalf("DeleteSandboxCandidateByID: %v", err)
	}
	expiredAfter, _ := st.ListExpiredSandboxCandidates(ctx, time.Now().UTC(), 10)
	if len(expiredAfter) != 0 {
		t.Fatalf("expected 0 expired candidates after delete, got %d", len(expiredAfter))
	}
}
