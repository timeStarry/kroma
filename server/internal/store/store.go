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
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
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
		}
		for _, alt := range incremental {
			if _, err := conn.ExecContext(ctx, alt); err != nil {
				if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
					return fmt.Errorf("exec incremental migration %q: %w", alt, err)
				}
			}
		}
		if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_assets_tenant_role ON assets(tenant_id, project_id, asset_role, created_at DESC)`); err != nil {
			return fmt.Errorf("create idx_assets_tenant_role: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_users_email ON users(email)`); err != nil {
			return fmt.Errorf("create idx_users_email: %w", err)
		}
		return nil
	})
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
		UNIQUE(tenant_id, email)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_users_tenant ON users(tenant_id, email);`,

	`CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		token_hash TEXT NOT NULL UNIQUE,
		expires_at TEXT NOT NULL,
		revoked_at TEXT,
		created_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_tenant ON sessions(tenant_id, user_id);`,

	`CREATE TABLE IF NOT EXISTS api_keys (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		key_prefix TEXT NOT NULL,
		key_hash TEXT NOT NULL UNIQUE,
		last_used_at TEXT,
		revoked_at TEXT,
		created_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_api_keys_tenant ON api_keys(tenant_id, created_at DESC);`,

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
	`CREATE INDEX IF NOT EXISTS idx_quota_res_tenant ON quota_reservations(tenant_id, status);`,

	`CREATE TABLE IF NOT EXISTS projects (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_projects_tenant ON projects(tenant_id, updated_at DESC);`,

	`CREATE TABLE IF NOT EXISTS assets (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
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
		updated_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_assets_tenant_project ON assets(tenant_id, project_id, created_at DESC);`,

	`CREATE TABLE IF NOT EXISTS revisions (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		asset_id TEXT NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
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
		created_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_revisions_tenant_asset ON revisions(tenant_id, asset_id, created_at DESC);`,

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
		created_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_custom_looks_tenant ON custom_looks(tenant_id, created_at DESC);`,

	`CREATE TABLE IF NOT EXISTS batches (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
		name TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'clustered',
		clusters_json TEXT NOT NULL DEFAULT '[]',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_batches_tenant_project ON batches(tenant_id, project_id, created_at DESC);`,

	`CREATE TABLE IF NOT EXISTS batch_items (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		batch_id TEXT NOT NULL REFERENCES batches(id) ON DELETE CASCADE,
		asset_id TEXT NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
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
		UNIQUE(batch_id, asset_id)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_batch_items_tenant_batch ON batch_items(tenant_id, batch_id, cluster_id);`,

	`CREATE TABLE IF NOT EXISTS export_jobs (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT NOT NULL DEFAULT '',
		batch_id TEXT NOT NULL DEFAULT '',
		asset_id TEXT NOT NULL DEFAULT '',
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
		updated_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_export_jobs_tenant ON export_jobs(tenant_id, created_at DESC);`,

	`CREATE TABLE IF NOT EXISTS agent_runs (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		asset_id TEXT NOT NULL DEFAULT '',
		batch_id TEXT NOT NULL DEFAULT '',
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
		updated_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_agent_runs_tenant_asset ON agent_runs(tenant_id, asset_id, created_at DESC);`,

	`CREATE TABLE IF NOT EXISTS agent_events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		run_id TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
		event_type TEXT NOT NULL,
		payload_json TEXT NOT NULL,
		created_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_agent_events_tenant_run ON agent_events(tenant_id, run_id, id ASC);`,

	`CREATE TABLE IF NOT EXISTS sandbox_candidates (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		run_id TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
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
		created_at TEXT NOT NULL
	);`,
	`CREATE INDEX IF NOT EXISTS idx_sandbox_tenant_run ON sandbox_candidates(tenant_id, run_id);`,
	`CREATE INDEX IF NOT EXISTS idx_sandbox_expires ON sandbox_candidates(expires_at);`,

	`CREATE TABLE IF NOT EXISTS taste_profiles (
		id TEXT PRIMARY KEY,
		tenant_id TEXT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
		project_id TEXT NOT NULL DEFAULT '',
		content TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL,
		UNIQUE(tenant_id, project_id)
	);`,
	`CREATE INDEX IF NOT EXISTS idx_taste_tenant ON taste_profiles(tenant_id, project_id);`,
}
