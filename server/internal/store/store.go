package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store manages the SQLite WAL dual-pool:
//   - writeDB: MaxOpenConns=1, serialized BEGIN IMMEDIATE transactions (NEVER perform network or Rust IPC inside!)
//   - readDB:  query_only=1 concurrent reader pool
type Store struct {
	writeDB *sql.DB
	readDB  *sql.DB
}

// Open initializes the SQLite WAL dual-pool with connection-level PRAGMAs injected in the DSN,
// and executes idempotent schema migrations.
func Open(dbPath string) (*Store, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o750); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}

	slash := filepath.ToSlash(absPath)
	basePragmas := "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	writeDSN := fmt.Sprintf("file:%s?%s", slash, basePragmas)
	readDSN := fmt.Sprintf("file:%s?%s&_pragma=query_only(1)", slash, basePragmas)

	writeDB, err := sql.Open("sqlite", writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open writeDB: %w", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := writeDB.PingContext(ctx); err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping writeDB: %w", err)
	}

	readDB, err := sql.Open("sqlite", readDSN)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("open readDB: %w", err)
	}
	readers := runtime.NumCPU()
	if readers < 4 {
		readers = 4
	}
	readDB.SetMaxOpenConns(readers)
	readDB.SetMaxIdleConns(readers)
	readDB.SetConnMaxLifetime(0)

	if err := readDB.PingContext(ctx); err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		return nil, fmt.Errorf("ping readDB: %w", err)
	}

	s := &Store{writeDB: writeDB, readDB: readDB}
	if err := s.migrate(ctx); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	var firstErr error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Ping verifies both the read and write SQLite pools are responsive.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	if err := s.readDB.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		return fmt.Errorf("readDB ping: %w", err)
	}
	if err := s.writeDB.QueryRowContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		return fmt.Errorf("writeDB ping: %w", err)
	}
	return nil
}

// ReadDB exposes read-only DB handle for read-only verification in tests.
func (s *Store) ReadDB() *sql.DB { return s.readDB }

// WriteDB exposes write DB handle for diagnostics in tests.
func (s *Store) WriteDB() *sql.DB { return s.writeDB }

// withWriteTx acquires the single write connection (serialized & context-cancelable via writeDB MaxOpenConns=1)
// and runs fn inside a true BEGIN IMMEDIATE transaction. Never perform network I/O or Rust engine IPC inside fn.
func (s *Store) withWriteTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.writeDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire write conn: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			rbCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, rbErr := conn.ExecContext(rbCtx, `ROLLBACK`); rbErr != nil {
				// Discard a broken connection whose rollback failed so it never leaks an open transaction back into the pool.
				_ = conn.Raw(func(dc any) error {
					if closer, ok := dc.(driver.Conn); ok {
						_ = closer.Close()
					}
					return driver.ErrBadConn
				})
			}
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit immediate: %w", err)
	}
	committed = true
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	if err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		for _, stmt := range schemaStatements {
			stmt = strings.TrimSpace(stmt)
			if stmt == "" {
				continue
			}
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("exec migration %q: %w", firstLine(stmt), err)
			}
		}
		// Idempotent incremental migrations for pre-existing databases
		incremental := []string{
			`ALTER TABLE assets ADD COLUMN asset_role TEXT NOT NULL DEFAULT 'photo'`,
			`ALTER TABLE sessions ADD COLUMN revoked_at TEXT`,
			`ALTER TABLE taste_profiles ADD COLUMN project_fk TEXT`,
		}
		for _, alt := range incremental {
			if _, err := conn.ExecContext(ctx, alt); err != nil {
				if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
					return fmt.Errorf("exec incremental migration %q: %w", alt, err)
				}
			}
		}
		for _, idx := range indexStatements {
			if _, err := conn.ExecContext(ctx, idx); err != nil {
				return fmt.Errorf("exec index %q: %w", firstLine(idx), err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return s.migrateCompositeTenantFKs(ctx)
}

// migrateCompositeTenantFKs upgrades legacy single-column-FK SQLite databases to enforce
// composite (tenant_id, id) foreign keys across all tenant-owned parent/child tables.
// Already-migrated databases skip immediately after a single sqlite_master check.
func (s *Store) migrateCompositeTenantFKs(ctx context.Context) error {
	conn, err := s.writeDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration conn: %w", err)
	}
	defer conn.Close()

	var assetsDDL, tasteDDL string
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='assets'`).Scan(&assetsDDL)
	_ = conn.QueryRowContext(ctx, `SELECT COALESCE(sql, '') FROM sqlite_master WHERE type='table' AND name='taste_profiles'`).Scan(&tasteDDL)
	normAssets := strings.ToLower(strings.Join(strings.Fields(assetsDDL), " "))
	normTaste := strings.ToLower(strings.Join(strings.Fields(tasteDDL), " "))
	if strings.Contains(normAssets, "foreign key (tenant_id, project_id) references projects(tenant_id, id)") &&
		strings.Contains(normTaste, "foreign key (tenant_id, project_fk) references projects(tenant_id, id)") {
		return nil
	}

	// Pre-flight audit: verify ZERO cross-tenant mismatched or orphaned parent/child rows exist.
	// Fail loudly with exact details; NEVER rewrite ownership!
	if err := checkCrossTenantIntegrity(ctx, conn); err != nil {
		return err
	}

	// PRAGMA foreign_keys MUST be toggled outside any transaction in SQLite.
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
		return fmt.Errorf("disable foreign_keys for migration: %w", err)
	}
	defer func() {
		bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(bgCtx, `PRAGMA foreign_keys = ON`)
	}()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin composite fk migration: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			rbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, rbErr := conn.ExecContext(rbCtx, `ROLLBACK`); rbErr != nil {
				_ = conn.Raw(func(dc any) error {
					if closer, ok := dc.(driver.Conn); ok {
						_ = closer.Close()
					}
					return driver.ErrBadConn
				})
			}
		}
	}()

	type tableRebuild struct {
		name      string
		createNew string
		copySQL   string
	}
	rebuilds := []tableRebuild{
		{
			name: "users",
			createNew: `CREATE TABLE users__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				email TEXT NOT NULL,
				display_name TEXT NOT NULL DEFAULT '',
				role TEXT NOT NULL DEFAULT 'owner',
				password_hash TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				UNIQUE(tenant_id, id),
				UNIQUE(tenant_id, email)
			);`,
			copySQL: `INSERT INTO users__new(id, tenant_id, email, display_name, role, password_hash, created_at)
				SELECT id, tenant_id, email, display_name, role, password_hash, created_at FROM users;`,
		},
		{
			name: "sessions",
			createNew: `CREATE TABLE sessions__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				user_id TEXT NOT NULL,
				token_hash TEXT NOT NULL UNIQUE,
				expires_at TEXT NOT NULL,
				revoked_at TEXT,
				created_at TEXT NOT NULL,
				FOREIGN KEY (tenant_id, user_id) REFERENCES users(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO sessions__new(id, tenant_id, user_id, token_hash, expires_at, revoked_at, created_at)
				SELECT id, tenant_id, user_id, token_hash, expires_at, revoked_at, created_at FROM sessions;`,
		},
		{
			name: "api_keys",
			createNew: `CREATE TABLE api_keys__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				user_id TEXT NOT NULL,
				name TEXT NOT NULL,
				key_prefix TEXT NOT NULL,
				key_hash TEXT NOT NULL UNIQUE,
				last_used_at TEXT,
				revoked_at TEXT,
				created_at TEXT NOT NULL,
				FOREIGN KEY (tenant_id, user_id) REFERENCES users(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO api_keys__new(id, tenant_id, user_id, name, key_prefix, key_hash, last_used_at, revoked_at, created_at)
				SELECT id, tenant_id, user_id, name, key_prefix, key_hash, last_used_at, revoked_at, created_at FROM api_keys;`,
		},
		{
			name: "projects",
			createNew: `CREATE TABLE projects__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				name TEXT NOT NULL,
				description TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				UNIQUE(tenant_id, id)
			);`,
			copySQL: `INSERT INTO projects__new(id, tenant_id, name, description, created_at, updated_at)
				SELECT id, tenant_id, name, description, created_at, updated_at FROM projects;`,
		},
		{
			name: "assets",
			createNew: `CREATE TABLE assets__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				project_id TEXT NOT NULL,
				filename TEXT NOT NULL,
				mime_type TEXT NOT NULL DEFAULT 'image/jpeg',
				bytes INTEGER NOT NULL DEFAULT 0,
				width INTEGER NOT NULL DEFAULT 0,
				height INTEGER NOT NULL DEFAULT 0,
				work_width INTEGER NOT NULL DEFAULT 0,
				work_height INTEGER NOT NULL DEFAULT 0,
				color_space TEXT NOT NULL DEFAULT 'srgb',
				asset_role TEXT NOT NULL DEFAULT 'photo',
				status TEXT NOT NULL DEFAULT 'uploaded',
				src_key TEXT NOT NULL DEFAULT '',
				work_key TEXT NOT NULL DEFAULT '',
				thumb_key TEXT NOT NULL DEFAULT '',
				ai_proxy_key TEXT NOT NULL DEFAULT '',
				exif_json TEXT NOT NULL DEFAULT '{}',
				analysis_json TEXT NOT NULL DEFAULT '{}',
				regions_json TEXT NOT NULL DEFAULT '[]',
				head_revision_id TEXT NOT NULL DEFAULT '',
				locked_fields_json TEXT NOT NULL DEFAULT '[]',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				UNIQUE(tenant_id, id),
				FOREIGN KEY (tenant_id, project_id) REFERENCES projects(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO assets__new(
				id, tenant_id, project_id, filename, mime_type, bytes, width, height,
				work_width, work_height, color_space, asset_role, status,
				src_key, work_key, thumb_key, ai_proxy_key,
				exif_json, analysis_json, regions_json, head_revision_id, locked_fields_json,
				created_at, updated_at
			) SELECT
				id, tenant_id, project_id, filename, mime_type, bytes, width, height,
				work_width, work_height, color_space, asset_role, status,
				src_key, work_key, thumb_key, ai_proxy_key,
				exif_json, analysis_json, regions_json, head_revision_id, locked_fields_json,
				created_at, updated_at
			FROM assets;`,
		},
		{
			name: "revisions",
			createNew: `CREATE TABLE revisions__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				asset_id TEXT NOT NULL,
				parent_revision_id TEXT NOT NULL DEFAULT '',
				author_type TEXT NOT NULL,
				recipe_json TEXT NOT NULL,
				layer_meta_json TEXT NOT NULL DEFAULT '{}',
				locked_fields_json TEXT NOT NULL DEFAULT '[]',
				critic_json TEXT NOT NULL DEFAULT '',
				summary TEXT NOT NULL DEFAULT '',
				intent_tags_json TEXT NOT NULL DEFAULT '[]',
				diff_chips_json TEXT NOT NULL DEFAULT '[]',
				is_branch_conflict INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL,
				UNIQUE(tenant_id, id),
				FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO revisions__new(
				id, tenant_id, asset_id, parent_revision_id, author_type,
				recipe_json, layer_meta_json, locked_fields_json, critic_json,
				summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
			) SELECT
				id, tenant_id, asset_id, parent_revision_id, author_type,
				recipe_json, layer_meta_json, locked_fields_json, critic_json,
				summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
			FROM revisions;`,
		},
		{
			name: "custom_looks",
			createNew: `CREATE TABLE custom_looks__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				name TEXT NOT NULL,
				category TEXT NOT NULL DEFAULT 'custom',
				kind TEXT NOT NULL DEFAULT 'recipe',
				description TEXT NOT NULL DEFAULT '',
				mood_tags_json TEXT NOT NULL DEFAULT '[]',
				is_monochrome INTEGER NOT NULL DEFAULT 0,
				lut_size INTEGER NOT NULL DEFAULT 0,
				recipe_json TEXT NOT NULL DEFAULT '{}',
				cube_key TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				UNIQUE(tenant_id, id)
			);`,
			copySQL: `INSERT INTO custom_looks__new(
				id, tenant_id, name, category, kind, description, mood_tags_json,
				is_monochrome, lut_size, recipe_json, cube_key, created_at
			) SELECT
				id, tenant_id, name, category, kind, description, mood_tags_json,
				is_monochrome, lut_size, recipe_json, cube_key, created_at
			FROM custom_looks;`,
		},
		{
			name: "batches",
			createNew: `CREATE TABLE batches__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				project_id TEXT NOT NULL,
				name TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT 'clustered',
				clusters_json TEXT NOT NULL DEFAULT '[]',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				UNIQUE(tenant_id, id),
				FOREIGN KEY (tenant_id, project_id) REFERENCES projects(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO batches__new(id, tenant_id, project_id, name, status, clusters_json, created_at, updated_at)
				SELECT id, tenant_id, project_id, name, status, clusters_json, created_at, updated_at FROM batches;`,
		},
		{
			name: "batch_items",
			createNew: `CREATE TABLE batch_items__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				batch_id TEXT NOT NULL,
				asset_id TEXT NOT NULL,
				cluster_id TEXT NOT NULL,
				is_anchor INTEGER NOT NULL DEFAULT 0,
				anchor_revision_id TEXT NOT NULL DEFAULT '',
				applied_revision_id TEXT NOT NULL DEFAULT '',
				delta_ev REAL NOT NULL DEFAULT 0,
				delta_cct REAL NOT NULL DEFAULT 0,
				deviation_score REAL NOT NULL DEFAULT 0,
				is_outlier INTEGER NOT NULL DEFAULT 0,
				preview_key TEXT NOT NULL DEFAULT '',
				critic_json TEXT NOT NULL DEFAULT '{}',
				status TEXT NOT NULL DEFAULT 'pending',
				updated_at TEXT NOT NULL,
				UNIQUE(batch_id, asset_id),
				FOREIGN KEY (tenant_id, batch_id) REFERENCES batches(tenant_id, id) ON DELETE CASCADE,
				FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO batch_items__new(
				id, tenant_id, batch_id, asset_id, cluster_id, is_anchor,
				anchor_revision_id, applied_revision_id, delta_ev, delta_cct,
				deviation_score, is_outlier, preview_key, critic_json, status, updated_at
			) SELECT
				id, tenant_id, batch_id, asset_id, cluster_id, is_anchor,
				anchor_revision_id, applied_revision_id, delta_ev, delta_cct,
				deviation_score, is_outlier, preview_key, critic_json, status, updated_at
			FROM batch_items;`,
		},
		{
			name: "export_jobs",
			createNew: `CREATE TABLE export_jobs__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				project_id TEXT,
				batch_id TEXT,
				asset_id TEXT,
				format TEXT NOT NULL,
				status TEXT NOT NULL DEFAULT 'pending',
				total_items INTEGER NOT NULL DEFAULT 0,
				done_items INTEGER NOT NULL DEFAULT 0,
				output_key TEXT NOT NULL DEFAULT '',
				output_filename TEXT NOT NULL DEFAULT '',
				bytes INTEGER NOT NULL DEFAULT 0,
				meta_json TEXT NOT NULL DEFAULT '{}',
				error_msg TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				FOREIGN KEY (tenant_id, project_id) REFERENCES projects(tenant_id, id) ON DELETE CASCADE,
				FOREIGN KEY (tenant_id, batch_id) REFERENCES batches(tenant_id, id) ON DELETE CASCADE,
				FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO export_jobs__new(
				id, tenant_id, project_id, batch_id, asset_id, format, status,
				total_items, done_items, output_key, output_filename, bytes, meta_json, error_msg,
				created_at, updated_at
			) SELECT
				id, tenant_id, NULLIF(project_id, ''), NULLIF(batch_id, ''), NULLIF(asset_id, ''), format, status,
				total_items, done_items, output_key, output_filename, bytes, meta_json, error_msg,
				created_at, updated_at
			FROM export_jobs;`,
		},
		{
			name: "agent_runs",
			createNew: `CREATE TABLE agent_runs__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				asset_id TEXT,
				batch_id TEXT,
				base_revision_id TEXT NOT NULL DEFAULT '',
				mode TEXT NOT NULL DEFAULT 'auto',
				route TEXT NOT NULL DEFAULT '',
				prompt TEXT NOT NULL DEFAULT '',
				ref_asset_id TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT 'queued',
				result_revision_id TEXT NOT NULL DEFAULT '',
				usage_json TEXT NOT NULL DEFAULT '{}',
				error_msg TEXT NOT NULL DEFAULT '',
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL,
				UNIQUE(tenant_id, id),
				FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE,
				FOREIGN KEY (tenant_id, batch_id) REFERENCES batches(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO agent_runs__new(
				id, tenant_id, asset_id, batch_id, base_revision_id, mode, route,
				prompt, ref_asset_id, status, result_revision_id, usage_json, error_msg,
				created_at, updated_at
			) SELECT
				id, tenant_id, NULLIF(asset_id, ''), NULLIF(batch_id, ''), base_revision_id, mode, route,
				prompt, ref_asset_id, status, result_revision_id, usage_json, error_msg,
				created_at, updated_at
			FROM agent_runs;`,
		},
		{
			name: "agent_events",
			createNew: `CREATE TABLE agent_events__new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				run_id TEXT NOT NULL,
				event_type TEXT NOT NULL,
				payload_json TEXT NOT NULL,
				created_at TEXT NOT NULL,
				FOREIGN KEY (tenant_id, run_id) REFERENCES agent_runs(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO agent_events__new(id, tenant_id, run_id, event_type, payload_json, created_at)
				SELECT id, tenant_id, run_id, event_type, payload_json, created_at FROM agent_events;`,
		},
		{
			name: "sandbox_candidates",
			createNew: `CREATE TABLE sandbox_candidates__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				run_id TEXT NOT NULL,
				asset_id TEXT NOT NULL,
				label TEXT NOT NULL DEFAULT '',
				style_hint TEXT NOT NULL DEFAULT '',
				recipe_json TEXT NOT NULL,
				critic_json TEXT NOT NULL DEFAULT '{}',
				region_stats_json TEXT NOT NULL DEFAULT '[]',
				diff_chips_json TEXT NOT NULL DEFAULT '[]',
				blocked_locked_fields_json TEXT NOT NULL DEFAULT '[]',
				clamped_fields_json TEXT NOT NULL DEFAULT '[]',
				preview_key TEXT NOT NULL DEFAULT '',
				compare_key TEXT NOT NULL DEFAULT '',
				expires_at TEXT NOT NULL,
				created_at TEXT NOT NULL,
				FOREIGN KEY (tenant_id, run_id) REFERENCES agent_runs(tenant_id, id) ON DELETE CASCADE,
				FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO sandbox_candidates__new(
				id, tenant_id, run_id, asset_id, label, style_hint, recipe_json, critic_json,
				region_stats_json, diff_chips_json, blocked_locked_fields_json, clamped_fields_json,
				preview_key, compare_key, expires_at, created_at
			) SELECT
				id, tenant_id, run_id, asset_id, label, style_hint, recipe_json, critic_json,
				region_stats_json, diff_chips_json, blocked_locked_fields_json, clamped_fields_json,
				preview_key, compare_key, expires_at, created_at
			FROM sandbox_candidates;`,
		},
		{
			name: "taste_profiles",
			createNew: `CREATE TABLE taste_profiles__new (
				id TEXT PRIMARY KEY,
				tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
				project_id TEXT NOT NULL DEFAULT '',
				project_fk TEXT,
				content TEXT NOT NULL DEFAULT '',
				updated_at TEXT NOT NULL,
				UNIQUE(tenant_id, project_id),
				CHECK ((project_id = '' AND project_fk IS NULL) OR (project_id != '' AND project_fk = project_id)),
				FOREIGN KEY (tenant_id, project_fk) REFERENCES projects(tenant_id, id) ON DELETE CASCADE
			);`,
			copySQL: `INSERT INTO taste_profiles__new(id, tenant_id, project_id, project_fk, content, updated_at)
				SELECT id, tenant_id, project_id, NULLIF(project_id, ''), content, updated_at FROM taste_profiles;`,
		},
	}

	for _, rb := range rebuilds {
		if _, err := conn.ExecContext(ctx, rb.createNew); err != nil {
			return fmt.Errorf("composite fk migration create %s__new: %w", rb.name, err)
		}
		if _, err := conn.ExecContext(ctx, rb.copySQL); err != nil {
			return fmt.Errorf("composite fk migration copy %s: %w", rb.name, err)
		}
		if _, err := conn.ExecContext(ctx, `DROP TABLE `+rb.name); err != nil {
			return fmt.Errorf("composite fk migration drop %s: %w", rb.name, err)
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s__new RENAME TO %s`, rb.name, rb.name)); err != nil {
			return fmt.Errorf("composite fk migration rename %s: %w", rb.name, err)
		}
	}

	for _, idx := range indexStatements {
		if _, err := conn.ExecContext(ctx, idx); err != nil {
			return fmt.Errorf("composite fk migration recreate index %q: %w", firstLine(idx), err)
		}
	}

	// Verify PRAGMA foreign_key_check returns 0 violations before COMMIT!
	rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("pragma foreign_key_check: %w", err)
	}
	var violations []string
	for rows.Next() {
		var tbl, parent string
		var rowid sql.NullInt64
		var fkid int
		if serr := rows.Scan(&tbl, &rowid, &parent, &fkid); serr != nil {
			rows.Close()
			return fmt.Errorf("scan foreign_key_check: %w", serr)
		}
		violations = append(violations, fmt.Sprintf("%s(rowid=%d)->%s(fk=%d)", tbl, rowid.Int64, parent, fkid))
	}
	if rerr := rows.Err(); rerr != nil {
		rows.Close()
		return fmt.Errorf("rows foreign_key_check: %w", rerr)
	}
	_ = rows.Close()
	if len(violations) > 0 {
		return fmt.Errorf("composite fk migration aborted: foreign_key_check failed (%d violations): %s", len(violations), strings.Join(violations, "; "))
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit composite fk migration: %w", err)
	}
	committed = true

	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = ON`); err != nil {
		return fmt.Errorf("re-enable foreign_keys after migration: %w", err)
	}
	return nil
}

// checkCrossTenantIntegrity verifies ZERO cross-tenant or dangling parent/child rows exist
// before attempting composite-FK table rebuilds. Fails loudly with exact details on corruption.
func checkCrossTenantIntegrity(ctx context.Context, conn *sql.Conn) error {
	type auditCheck struct {
		name  string
		query string
	}
	checks := []auditCheck{
		{"sessions->users", `SELECT c.id FROM sessions c LEFT JOIN users p ON p.tenant_id = c.tenant_id AND p.id = c.user_id WHERE p.id IS NULL`},
		{"api_keys->users", `SELECT c.id FROM api_keys c LEFT JOIN users p ON p.tenant_id = c.tenant_id AND p.id = c.user_id WHERE p.id IS NULL`},
		{"assets->projects", `SELECT c.id FROM assets c LEFT JOIN projects p ON p.tenant_id = c.tenant_id AND p.id = c.project_id WHERE p.id IS NULL`},
		{"revisions->assets", `SELECT c.id FROM revisions c LEFT JOIN assets p ON p.tenant_id = c.tenant_id AND p.id = c.asset_id WHERE p.id IS NULL`},
		{"batches->projects", `SELECT c.id FROM batches c LEFT JOIN projects p ON p.tenant_id = c.tenant_id AND p.id = c.project_id WHERE p.id IS NULL`},
		{"batch_items->batches", `SELECT c.id FROM batch_items c LEFT JOIN batches p ON p.tenant_id = c.tenant_id AND p.id = c.batch_id WHERE p.id IS NULL`},
		{"batch_items->assets", `SELECT c.id FROM batch_items c LEFT JOIN assets p ON p.tenant_id = c.tenant_id AND p.id = c.asset_id WHERE p.id IS NULL`},
		{"export_jobs->projects", `SELECT c.id FROM export_jobs c LEFT JOIN projects p ON p.tenant_id = c.tenant_id AND p.id = c.project_id WHERE COALESCE(c.project_id, '') != '' AND p.id IS NULL`},
		{"export_jobs->batches", `SELECT c.id FROM export_jobs c LEFT JOIN batches p ON p.tenant_id = c.tenant_id AND p.id = c.batch_id WHERE COALESCE(c.batch_id, '') != '' AND p.id IS NULL`},
		{"export_jobs->assets", `SELECT c.id FROM export_jobs c LEFT JOIN assets p ON p.tenant_id = c.tenant_id AND p.id = c.asset_id WHERE COALESCE(c.asset_id, '') != '' AND p.id IS NULL`},
		{"agent_runs->assets", `SELECT c.id FROM agent_runs c LEFT JOIN assets p ON p.tenant_id = c.tenant_id AND p.id = c.asset_id WHERE COALESCE(c.asset_id, '') != '' AND p.id IS NULL`},
		{"agent_runs->batches", `SELECT c.id FROM agent_runs c LEFT JOIN batches p ON p.tenant_id = c.tenant_id AND p.id = c.batch_id WHERE COALESCE(c.batch_id, '') != '' AND p.id IS NULL`},
		{"agent_events->agent_runs", `SELECT CAST(c.id AS TEXT) FROM agent_events c LEFT JOIN agent_runs p ON p.tenant_id = c.tenant_id AND p.id = c.run_id WHERE p.id IS NULL`},
		{"sandbox_candidates->agent_runs", `SELECT c.id FROM sandbox_candidates c LEFT JOIN agent_runs p ON p.tenant_id = c.tenant_id AND p.id = c.run_id WHERE p.id IS NULL`},
		{"sandbox_candidates->assets", `SELECT c.id FROM sandbox_candidates c LEFT JOIN assets p ON p.tenant_id = c.tenant_id AND p.id = c.asset_id WHERE p.id IS NULL`},
		{"taste_profiles->projects", `SELECT c.id FROM taste_profiles c LEFT JOIN projects p ON p.tenant_id = c.tenant_id AND p.id = c.project_id WHERE COALESCE(c.project_id, '') != '' AND p.id IS NULL`},
	}

	var problems []string
	for _, ch := range checks {
		rows, err := conn.QueryContext(ctx, ch.query)
		if err != nil {
			return fmt.Errorf("cross-tenant integrity audit %s: %w", ch.name, err)
		}
		var badIDs []string
		count := 0
		for rows.Next() {
			var id string
			if serr := rows.Scan(&id); serr != nil {
				rows.Close()
				return fmt.Errorf("scan integrity audit %s: %w", ch.name, serr)
			}
			count++
			if len(badIDs) < 5 {
				badIDs = append(badIDs, id)
			}
		}
		if rerr := rows.Err(); rerr != nil {
			rows.Close()
			return fmt.Errorf("rows integrity audit %s: %w", ch.name, rerr)
		}
		_ = rows.Close()
		if count > 0 {
			problems = append(problems, fmt.Sprintf("%s: %d mismatched rows (samples: %s)", ch.name, count, strings.Join(badIDs, ",")))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("cross-tenant integrity violation detected before composite FK migration: %s", strings.Join(problems, "; "))
	}
	return nil
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return s[:idx]
	}
	return s
}

var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS tenants (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		plan TEXT NOT NULL DEFAULT 'free',
		monthly_quota_units INTEGER NOT NULL DEFAULT 10000,
		used_quota_units INTEGER NOT NULL DEFAULT 0,
		reserved_quota_units INTEGER NOT NULL DEFAULT 0,
		quota_reset_at TEXT NOT NULL,
		created_at TEXT NOT NULL
	);`,

	`CREATE TABLE IF NOT EXISTS users (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		email TEXT NOT NULL,
		display_name TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL DEFAULT 'owner',
		password_hash TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		UNIQUE(tenant_id, id),
		UNIQUE(tenant_id, email)
	);`,

	`CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		user_id TEXT NOT NULL,
		token_hash TEXT NOT NULL UNIQUE,
		expires_at TEXT NOT NULL,
		revoked_at TEXT,
		created_at TEXT NOT NULL,
		FOREIGN KEY (tenant_id, user_id) REFERENCES users(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS api_keys (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		user_id TEXT NOT NULL,
		name TEXT NOT NULL,
		key_prefix TEXT NOT NULL,
		key_hash TEXT NOT NULL UNIQUE,
		last_used_at TEXT,
		revoked_at TEXT,
		created_at TEXT NOT NULL,
		FOREIGN KEY (tenant_id, user_id) REFERENCES users(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS quota_reservations (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		run_id TEXT NOT NULL UNIQUE,
		reserved_units INTEGER NOT NULL,
		actual_units INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'reserved',
		created_at TEXT NOT NULL,
		settled_at TEXT
	);`,

	`CREATE TABLE IF NOT EXISTS projects (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		UNIQUE(tenant_id, id)
	);`,

	`CREATE TABLE IF NOT EXISTS assets (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT NOT NULL,
		filename TEXT NOT NULL,
		mime_type TEXT NOT NULL DEFAULT 'image/jpeg',
		bytes INTEGER NOT NULL DEFAULT 0,
		width INTEGER NOT NULL DEFAULT 0,
		height INTEGER NOT NULL DEFAULT 0,
		work_width INTEGER NOT NULL DEFAULT 0,
		work_height INTEGER NOT NULL DEFAULT 0,
		color_space TEXT NOT NULL DEFAULT 'srgb',
		asset_role TEXT NOT NULL DEFAULT 'photo',
		status TEXT NOT NULL DEFAULT 'uploaded',
		src_key TEXT NOT NULL DEFAULT '',
		work_key TEXT NOT NULL DEFAULT '',
		thumb_key TEXT NOT NULL DEFAULT '',
		ai_proxy_key TEXT NOT NULL DEFAULT '',
		exif_json TEXT NOT NULL DEFAULT '{}',
		analysis_json TEXT NOT NULL DEFAULT '{}',
		regions_json TEXT NOT NULL DEFAULT '[]',
		head_revision_id TEXT NOT NULL DEFAULT '',
		locked_fields_json TEXT NOT NULL DEFAULT '[]',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		UNIQUE(tenant_id, id),
		FOREIGN KEY (tenant_id, project_id) REFERENCES projects(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS revisions (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		asset_id TEXT NOT NULL,
		parent_revision_id TEXT NOT NULL DEFAULT '',
		author_type TEXT NOT NULL,
		recipe_json TEXT NOT NULL,
		layer_meta_json TEXT NOT NULL DEFAULT '{}',
		locked_fields_json TEXT NOT NULL DEFAULT '[]',
		critic_json TEXT NOT NULL DEFAULT '',
		summary TEXT NOT NULL DEFAULT '',
		intent_tags_json TEXT NOT NULL DEFAULT '[]',
		diff_chips_json TEXT NOT NULL DEFAULT '[]',
		is_branch_conflict INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		UNIQUE(tenant_id, id),
		FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS custom_looks (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		category TEXT NOT NULL DEFAULT 'custom',
		kind TEXT NOT NULL DEFAULT 'recipe',
		description TEXT NOT NULL DEFAULT '',
		mood_tags_json TEXT NOT NULL DEFAULT '[]',
		is_monochrome INTEGER NOT NULL DEFAULT 0,
		lut_size INTEGER NOT NULL DEFAULT 0,
		recipe_json TEXT NOT NULL DEFAULT '{}',
		cube_key TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		UNIQUE(tenant_id, id)
	);`,

	`CREATE TABLE IF NOT EXISTS batches (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT NOT NULL,
		name TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'clustered',
		clusters_json TEXT NOT NULL DEFAULT '[]',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		UNIQUE(tenant_id, id),
		FOREIGN KEY (tenant_id, project_id) REFERENCES projects(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS batch_items (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		batch_id TEXT NOT NULL,
		asset_id TEXT NOT NULL,
		cluster_id TEXT NOT NULL,
		is_anchor INTEGER NOT NULL DEFAULT 0,
		anchor_revision_id TEXT NOT NULL DEFAULT '',
		applied_revision_id TEXT NOT NULL DEFAULT '',
		delta_ev REAL NOT NULL DEFAULT 0,
		delta_cct REAL NOT NULL DEFAULT 0,
		deviation_score REAL NOT NULL DEFAULT 0,
		is_outlier INTEGER NOT NULL DEFAULT 0,
		preview_key TEXT NOT NULL DEFAULT '',
		critic_json TEXT NOT NULL DEFAULT '{}',
		status TEXT NOT NULL DEFAULT 'pending',
		updated_at TEXT NOT NULL,
		UNIQUE(batch_id, asset_id),
		FOREIGN KEY (tenant_id, batch_id) REFERENCES batches(tenant_id, id) ON DELETE CASCADE,
		FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS export_jobs (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT,
		batch_id TEXT,
		asset_id TEXT,
		format TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'pending',
		total_items INTEGER NOT NULL DEFAULT 0,
		done_items INTEGER NOT NULL DEFAULT 0,
		output_key TEXT NOT NULL DEFAULT '',
		output_filename TEXT NOT NULL DEFAULT '',
		bytes INTEGER NOT NULL DEFAULT 0,
		meta_json TEXT NOT NULL DEFAULT '{}',
		error_msg TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		FOREIGN KEY (tenant_id, project_id) REFERENCES projects(tenant_id, id) ON DELETE CASCADE,
		FOREIGN KEY (tenant_id, batch_id) REFERENCES batches(tenant_id, id) ON DELETE CASCADE,
		FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS agent_runs (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		asset_id TEXT,
		batch_id TEXT,
		base_revision_id TEXT NOT NULL DEFAULT '',
		mode TEXT NOT NULL DEFAULT 'auto',
		route TEXT NOT NULL DEFAULT '',
		prompt TEXT NOT NULL DEFAULT '',
		ref_asset_id TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'queued',
		result_revision_id TEXT NOT NULL DEFAULT '',
		usage_json TEXT NOT NULL DEFAULT '{}',
		error_msg TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		UNIQUE(tenant_id, id),
		FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE,
		FOREIGN KEY (tenant_id, batch_id) REFERENCES batches(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS agent_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		run_id TEXT NOT NULL,
		event_type TEXT NOT NULL,
		payload_json TEXT NOT NULL,
		created_at TEXT NOT NULL,
		FOREIGN KEY (tenant_id, run_id) REFERENCES agent_runs(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS sandbox_candidates (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		run_id TEXT NOT NULL,
		asset_id TEXT NOT NULL,
		label TEXT NOT NULL DEFAULT '',
		style_hint TEXT NOT NULL DEFAULT '',
		recipe_json TEXT NOT NULL,
		critic_json TEXT NOT NULL DEFAULT '{}',
		region_stats_json TEXT NOT NULL DEFAULT '[]',
		diff_chips_json TEXT NOT NULL DEFAULT '[]',
		blocked_locked_fields_json TEXT NOT NULL DEFAULT '[]',
		clamped_fields_json TEXT NOT NULL DEFAULT '[]',
		preview_key TEXT NOT NULL DEFAULT '',
		compare_key TEXT NOT NULL DEFAULT '',
		expires_at TEXT NOT NULL,
		created_at TEXT NOT NULL,
		FOREIGN KEY (tenant_id, run_id) REFERENCES agent_runs(tenant_id, id) ON DELETE CASCADE,
		FOREIGN KEY (tenant_id, asset_id) REFERENCES assets(tenant_id, id) ON DELETE CASCADE
	);`,

	`CREATE TABLE IF NOT EXISTS taste_profiles (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT NOT NULL DEFAULT '',
		project_fk TEXT,
		content TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL,
		UNIQUE(tenant_id, project_id),
		CHECK ((project_id = '' AND project_fk IS NULL) OR (project_id != '' AND project_fk = project_id)),
		FOREIGN KEY (tenant_id, project_fk) REFERENCES projects(tenant_id, id) ON DELETE CASCADE
	);`,
}

var indexStatements = []string{
	`CREATE INDEX IF NOT EXISTS idx_users_tenant ON users(tenant_id, email);`,
	`CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_tenant ON sessions(tenant_id, user_id);`,
	`CREATE INDEX IF NOT EXISTS idx_api_keys_tenant ON api_keys(tenant_id, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_quota_res_tenant ON quota_reservations(tenant_id, status);`,
	`CREATE INDEX IF NOT EXISTS idx_projects_tenant ON projects(tenant_id, updated_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_assets_tenant_project ON assets(tenant_id, project_id, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_assets_tenant_role ON assets(tenant_id, project_id, asset_role, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_revisions_tenant_asset ON revisions(tenant_id, asset_id, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_custom_looks_tenant ON custom_looks(tenant_id, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_batches_tenant_project ON batches(tenant_id, project_id, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_batch_items_tenant_batch ON batch_items(tenant_id, batch_id, cluster_id);`,
	`CREATE INDEX IF NOT EXISTS idx_export_jobs_tenant ON export_jobs(tenant_id, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_agent_runs_tenant_asset ON agent_runs(tenant_id, asset_id, created_at DESC);`,
	`CREATE INDEX IF NOT EXISTS idx_agent_events_tenant_run ON agent_events(tenant_id, run_id, id ASC);`,
	`CREATE INDEX IF NOT EXISTS idx_sandbox_tenant_run ON sandbox_candidates(tenant_id, run_id);`,
	`CREATE INDEX IF NOT EXISTS idx_sandbox_expires ON sandbox_candidates(expires_at);`,
	`CREATE INDEX IF NOT EXISTS idx_taste_tenant ON taste_profiles(tenant_id, project_id);`,
}
