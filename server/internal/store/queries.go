package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const fixedISOFormat = "2006-01-02T15:04:05.000000000Z"

// nowISO returns the current UTC time in zero-padded fixed-width RFC3339Nano format
// so SQLite lexicographical ORDER BY and < / > comparisons are strictly monotonic.
func nowISO() string {
	return ts(time.Now().UTC())
}

func ts(t time.Time) string {
	return t.UTC().Format(fixedISOFormat)
}

func parseTS(s string) time.Time {
	t, err := time.Parse(fixedISOFormat, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t, _ = time.Parse(time.RFC3339, s)
		}
	}
	return t
}

// nextMonthlyReset advances by one calendar month without Go's AddDate(0,1,0) overflow
// (e.g., Jan 31 clamps cleanly to Feb 28/29 instead of overflowing into March 3).
func nextMonthlyReset(now time.Time) time.Time {
	u := now.UTC()
	year, month, day := u.Date()
	nextMonth := month + 1
	nextYear := year
	if nextMonth > time.December {
		nextMonth = time.January
		nextYear++
	}
	lastDay := time.Date(nextYear, nextMonth+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(nextYear, nextMonth, day, u.Hour(), u.Minute(), u.Second(), u.Nanosecond(), time.UTC)
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func newID(prefix string) string {
	return prefix + "_" + uuid.NewString()[:12]
}

// --- Tenants, Users, Sessions, API Keys ---

func (s *Store) CreateTenant(ctx context.Context, t Tenant) (Tenant, error) {
	now := time.Now().UTC()
	if t.ID == "" {
		t.ID = newID("ten")
	}
	if t.Plan == "" {
		t.Plan = "free"
	}
	if t.MonthlyQuotaUnits <= 0 {
		t.MonthlyQuotaUnits = 10000
	}
	if t.QuotaResetAt.IsZero() {
		t.QuotaResetAt = nextMonthlyReset(now)
	}
	t.CreatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO tenants(id, name, plan, monthly_quota_units, used_quota_units, reserved_quota_units, quota_reset_at, created_at)
			 VALUES(?,?,?,?,?,?,?,?)`,
			t.ID, t.Name, t.Plan, t.MonthlyQuotaUnits, t.UsedQuotaUnits, t.ReservedQuotaUnits, ts(t.QuotaResetAt), ts(t.CreatedAt),
		)
		return err
	})
	return t, err
}

func (s *Store) GetTenant(ctx context.Context, tenantID string) (Tenant, error) {
	var t Tenant
	var resetAt, createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, name, plan, monthly_quota_units, used_quota_units, reserved_quota_units, quota_reset_at, created_at
		 FROM tenants WHERE id = ?`, tenantID,
	).Scan(&t.ID, &t.Name, &t.Plan, &t.MonthlyQuotaUnits, &t.UsedQuotaUnits, &t.ReservedQuotaUnits, &resetAt, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	t.QuotaResetAt = parseTS(resetAt)
	t.CreatedAt = parseTS(createdAt)
	return t, nil
}

func (s *Store) CreateUser(ctx context.Context, u User) (User, error) {
	now := time.Now().UTC()
	if u.ID == "" {
		u.ID = newID("usr")
	}
	if u.Role == "" {
		u.Role = "owner"
	}
	u.CreatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO users(id, tenant_id, email, display_name, role, password_hash, created_at)
			 VALUES(?,?,?,?,?,?,?)`,
			u.ID, u.TenantID, u.Email, u.DisplayName, u.Role, u.PasswordHash, ts(u.CreatedAt),
		)
		return err
	})
	return u, err
}

func (s *Store) GetTenantUserByEmail(ctx context.Context, tenantID, email string) (User, error) {
	var u User
	var createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, email, display_name, role, password_hash, created_at
		 FROM users WHERE tenant_id = ? AND lower(email) = lower(?)`, tenantID, strings.TrimSpace(email),
	).Scan(&u.ID, &u.TenantID, &u.Email, &u.DisplayName, &u.Role, &u.PasswordHash, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	u.CreatedAt = parseTS(createdAt)
	return u, nil
}

// GetUserByEmail looks up a user by email across tenants for password login.
func (s *Store) GetUserByEmail(ctx context.Context, email string) (User, error) {
	var u User
	var createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, email, display_name, role, password_hash, created_at
		 FROM users
		 WHERE lower(email) = lower(?)
		 ORDER BY CASE WHEN password_hash != '' THEN 0 ELSE 1 END, created_at ASC
		 LIMIT 1`, strings.TrimSpace(email),
	).Scan(&u.ID, &u.TenantID, &u.Email, &u.DisplayName, &u.Role, &u.PasswordHash, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	u.CreatedAt = parseTS(createdAt)
	return u, nil
}

// EnsureBootstrapAdmin idempotently creates/updates the bootstrap admin tenant and user with passwordHash.
func (s *Store) EnsureBootstrapAdmin(ctx context.Context, tenantID, email, displayName, passwordHash string, defaultQuota int64) (Tenant, User, error) {
	if tenantID == "" {
		tenantID = "ten_default"
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if displayName == "" {
		displayName = "Kroma Admin"
	}
	if defaultQuota <= 0 {
		defaultQuota = 10000
	}
	now := time.Now().UTC()
	var ten Tenant
	var usr User

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		resetAt := nextMonthlyReset(now)
		if _, err := conn.ExecContext(ctx,
			`INSERT OR IGNORE INTO tenants(id, name, plan, monthly_quota_units, used_quota_units, reserved_quota_units, quota_reset_at, created_at)
			 VALUES(?,?,?,?,0,0,?,?)`,
			tenantID, "Kroma Studio", "pro", defaultQuota, ts(resetAt), ts(now),
		); err != nil {
			return err
		}
		var tReset, tCreated string
		if err := conn.QueryRowContext(ctx,
			`SELECT id, name, plan, monthly_quota_units, used_quota_units, reserved_quota_units, quota_reset_at, created_at
			 FROM tenants WHERE id = ?`, tenantID,
		).Scan(&ten.ID, &ten.Name, &ten.Plan, &ten.MonthlyQuotaUnits, &ten.UsedQuotaUnits, &ten.ReservedQuotaUnits, &tReset, &tCreated); err != nil {
			return err
		}
		ten.QuotaResetAt = parseTS(tReset)
		ten.CreatedAt = parseTS(tCreated)

		var existingID, existingCreated string
		err := conn.QueryRowContext(ctx,
			`SELECT id, created_at FROM users WHERE tenant_id = ? AND lower(email) = lower(?)`,
			tenantID, email,
		).Scan(&existingID, &existingCreated)
		if errors.Is(err, sql.ErrNoRows) {
			usr = User{
				ID:           newID("usr"),
				TenantID:     tenantID,
				Email:        email,
				DisplayName:  displayName,
				Role:         "owner",
				PasswordHash: passwordHash,
				CreatedAt:    now,
			}
			_, err = conn.ExecContext(ctx,
				`INSERT INTO users(id, tenant_id, email, display_name, role, password_hash, created_at)
				 VALUES(?,?,?,?,?,?,?)`,
				usr.ID, usr.TenantID, usr.Email, usr.DisplayName, usr.Role, usr.PasswordHash, ts(usr.CreatedAt),
			)
			return err
		}
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			`UPDATE users SET email = ?, password_hash = ?, role = 'owner', display_name = CASE WHEN display_name = '' THEN ? ELSE display_name END
			 WHERE tenant_id = ? AND id = ?`,
			email, passwordHash, displayName, tenantID, existingID,
		); err != nil {
			return err
		}
		var uCreated string
		if err := conn.QueryRowContext(ctx,
			`SELECT id, tenant_id, email, display_name, role, password_hash, created_at
			 FROM users WHERE tenant_id = ? AND id = ?`, tenantID, existingID,
		).Scan(&usr.ID, &usr.TenantID, &usr.Email, &usr.DisplayName, &usr.Role, &usr.PasswordHash, &uCreated); err != nil {
			return err
		}
		usr.CreatedAt = parseTS(uCreated)
		return nil
	})
	return ten, usr, err
}

func (s *Store) GetUser(ctx context.Context, tenantID, userID string) (User, error) {
	var u User
	var createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, email, display_name, role, password_hash, created_at
		 FROM users WHERE tenant_id = ? AND id = ?`, tenantID, userID,
	).Scan(&u.ID, &u.TenantID, &u.Email, &u.DisplayName, &u.Role, &u.PasswordHash, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	if err != nil {
		return u, err
	}
	u.CreatedAt = parseTS(createdAt)
	return u, nil
}

func (s *Store) CreateSession(ctx context.Context, sess Session) (Session, error) {
	now := time.Now().UTC()
	if sess.ID == "" {
		sess.ID = newID("ses")
	}
	sess.CreatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO sessions(id, tenant_id, user_id, token_hash, expires_at, created_at)
			 VALUES(?,?,?,?,?,?)`,
			sess.ID, sess.TenantID, sess.UserID, sess.TokenHash, ts(sess.ExpiresAt), ts(sess.CreatedAt),
		)
		return err
	})
	return sess, err
}

func (s *Store) LookupSessionByHash(ctx context.Context, tokenHash string) (Session, error) {
	var sess Session
	var expAt, createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, user_id, token_hash, expires_at, created_at
		 FROM sessions WHERE token_hash = ? AND revoked_at IS NULL`, tokenHash,
	).Scan(&sess.ID, &sess.TenantID, &sess.UserID, &sess.TokenHash, &expAt, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return sess, ErrNotFound
	}
	if err != nil {
		return sess, err
	}
	sess.ExpiresAt = parseTS(expAt)
	sess.CreatedAt = parseTS(createdAt)
	if !time.Now().UTC().Before(sess.ExpiresAt) {
		return Session{}, ErrNotFound
	}
	return sess, nil
}

func (s *Store) RevokeSessionByHash(ctx context.Context, tokenHash string) error {
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`UPDATE sessions SET revoked_at = ? WHERE token_hash = ? AND revoked_at IS NULL`,
			now, tokenHash,
		)
		return err
	})
}

func (s *Store) CreateAPIKey(ctx context.Context, k APIKey) (APIKey, error) {
	now := time.Now().UTC()
	if k.ID == "" {
		k.ID = newID("key")
	}
	k.CreatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO api_keys(id, tenant_id, user_id, name, key_prefix, key_hash, created_at)
			 VALUES(?,?,?,?,?,?,?)`,
			k.ID, k.TenantID, k.UserID, k.Name, k.KeyPrefix, k.KeyHash, ts(k.CreatedAt),
		)
		return err
	})
	return k, err
}

func (s *Store) LookupAPIKeyByHash(ctx context.Context, keyHash string) (APIKey, error) {
	var k APIKey
	var lastUsed, revoked sql.NullString
	var createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, user_id, name, key_prefix, key_hash, last_used_at, revoked_at, created_at
		 FROM api_keys WHERE key_hash = ? AND revoked_at IS NULL`, keyHash,
	).Scan(&k.ID, &k.TenantID, &k.UserID, &k.Name, &k.KeyPrefix, &k.KeyHash, &lastUsed, &revoked, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return k, ErrNotFound
	}
	if err != nil {
		return k, err
	}
	if lastUsed.Valid {
		t := parseTS(lastUsed.String)
		k.LastUsedAt = &t
	}
	k.CreatedAt = parseTS(createdAt)
	return k, nil
}

func (s *Store) ListAPIKeys(ctx context.Context, tenantID string) ([]APIKey, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, user_id, name, key_prefix, last_used_at, revoked_at, created_at
		 FROM api_keys WHERE tenant_id = ? ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		var k APIKey
		var lastUsed, revoked sql.NullString
		var createdAt string
		if err := rows.Scan(&k.ID, &k.TenantID, &k.UserID, &k.Name, &k.KeyPrefix, &lastUsed, &revoked, &createdAt); err != nil {
			return nil, err
		}
		if lastUsed.Valid {
			t := parseTS(lastUsed.String)
			k.LastUsedAt = &t
		}
		if revoked.Valid {
			t := parseTS(revoked.String)
			k.RevokedAt = &t
		}
		k.CreatedAt = parseTS(createdAt)
		out = append(out, k)
	}
	return out, rows.Err()
}

func (s *Store) RevokeAPIKey(ctx context.Context, tenantID, keyID string) error {
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			`UPDATE api_keys SET revoked_at = ? WHERE tenant_id = ? AND id = ? AND revoked_at IS NULL`,
			now, tenantID, keyID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// --- Atomic Quota Reservation & Settlement (Zero TOCTOU) ---

// ReserveQuota atomically checks available tenant quota (auto-rolling expired quota_reset_at)
// and reserves maxUnits inside a single BEGIN IMMEDIATE transaction before an agent run starts.
func (s *Store) ReserveQuota(ctx context.Context, tenantID, runID string, maxUnits int64) (QuotaReservation, error) {
	if maxUnits < 0 {
		maxUnits = 0
	}
	now := time.Now().UTC()
	res := QuotaReservation{
		ID:            newID("qres"),
		TenantID:      tenantID,
		RunID:         runID,
		ReservedUnits: maxUnits,
		Status:        "reserved",
		CreatedAt:     now,
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var monthly, used, reserved int64
		var resetAtStr string
		err := conn.QueryRowContext(ctx,
			`SELECT monthly_quota_units, used_quota_units, reserved_quota_units, quota_reset_at FROM tenants WHERE id = ?`,
			tenantID,
		).Scan(&monthly, &used, &reserved, &resetAtStr)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		// Monthly quota auto-rollover when quota_reset_at has elapsed
		if resetAt := parseTS(resetAtStr); !resetAt.IsZero() && now.After(resetAt) {
			used = 0
			nextReset := nextMonthlyReset(now)
			if _, err := conn.ExecContext(ctx,
				`UPDATE tenants SET used_quota_units = 0, quota_reset_at = ? WHERE id = ?`,
				ts(nextReset), tenantID,
			); err != nil {
				return err
			}
		}
		if used+reserved+maxUnits > monthly {
			return ErrQuotaExceeded
		}
		if _, err := conn.ExecContext(ctx,
			`UPDATE tenants SET reserved_quota_units = reserved_quota_units + ? WHERE id = ?`,
			maxUnits, tenantID,
		); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx,
			`INSERT INTO quota_reservations(id, tenant_id, run_id, reserved_units, actual_units, status, created_at)
			 VALUES(?,?,?,?,0,'reserved',?)`,
			res.ID, tenantID, runID, maxUnits, ts(res.CreatedAt),
		)
		return err
	})
	return res, err
}

// SettleQuota atomically converts a reservation into actual consumed units and refunds any unused
// portion (or charges overrun if actual > reserved). Idempotent if already settled.
func (s *Store) SettleQuota(ctx context.Context, tenantID, runID string, actualUnits int64) error {
	if actualUnits < 0 {
		actualUnits = 0
	}
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var resID string
		var reserved int64
		var status string
		err := conn.QueryRowContext(ctx,
			`SELECT id, reserved_units, status FROM quota_reservations WHERE tenant_id = ? AND run_id = ?`,
			tenantID, runID,
		).Scan(&resID, &reserved, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if status != "reserved" {
			return nil // already settled/released
		}
		newStatus := "settled"
		if actualUnits == 0 {
			newStatus = "released"
		}
		if _, err := conn.ExecContext(ctx,
			`UPDATE quota_reservations SET actual_units = ?, status = ?, settled_at = ? WHERE tenant_id = ? AND id = ?`,
			actualUnits, newStatus, now, tenantID, resID,
		); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx,
			`UPDATE tenants
			 SET reserved_quota_units = MAX(0, reserved_quota_units - ?),
			     used_quota_units = used_quota_units + ?
			 WHERE id = ?`,
			reserved, actualUnits, tenantID,
		)
		return err
	})
}

// --- Projects ---

func (s *Store) CreateProject(ctx context.Context, p Project) (Project, error) {
	now := time.Now().UTC()
	if p.ID == "" {
		p.ID = newID("prj")
	}
	p.CreatedAt = now
	p.UpdatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO projects(id, tenant_id, name, description, created_at, updated_at) VALUES(?,?,?,?,?,?)`,
			p.ID, p.TenantID, p.Name, p.Description, ts(p.CreatedAt), ts(p.UpdatedAt),
		)
		return err
	})
	return p, err
}

func (s *Store) GetProject(ctx context.Context, tenantID, projectID string) (Project, error) {
	var p Project
	var createdAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, name, description, created_at, updated_at
		 FROM projects WHERE tenant_id = ? AND id = ?`, tenantID, projectID,
	).Scan(&p.ID, &p.TenantID, &p.Name, &p.Description, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	p.CreatedAt = parseTS(createdAt)
	p.UpdatedAt = parseTS(updatedAt)
	return p, nil
}

func (s *Store) ListProjects(ctx context.Context, tenantID string) ([]Project, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, name, description, created_at, updated_at
		 FROM projects WHERE tenant_id = ? ORDER BY updated_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Project, 0)
	for rows.Next() {
		var p Project
		var createdAt, updatedAt string
		if err := rows.Scan(&p.ID, &p.TenantID, &p.Name, &p.Description, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		p.CreatedAt = parseTS(createdAt)
		p.UpdatedAt = parseTS(updatedAt)
		out = append(out, p)
	}
	return out, rows.Err()
}

// --- Assets ---

func (s *Store) CreateAssetWithInitialRevision(ctx context.Context, a Asset, initialRev Revision) (Asset, Revision, error) {
	now := time.Now().UTC()
	if a.ID == "" {
		a.ID = newID("ast")
	}
	if initialRev.ID == "" {
		initialRev.ID = newID("rev")
	}
	initialRev.TenantID = a.TenantID
	initialRev.AssetID = a.ID
	if initialRev.AuthorType == "" {
		initialRev.AuthorType = "original"
	}
	if initialRev.Summary == "" {
		initialRev.Summary = "原片"
	}
	if initialRev.LayerMetaJSON == "" {
		initialRev.LayerMetaJSON = "{}"
	}
	if initialRev.LockedFieldsJSON == "" {
		initialRev.LockedFieldsJSON = "[]"
	}
	if initialRev.IntentTagsJSON == "" {
		initialRev.IntentTagsJSON = "[]"
	}
	if initialRev.DiffChipsJSON == "" {
		initialRev.DiffChipsJSON = "[]"
	}
	initialRev.CreatedAt = now

	a.HeadRevisionID = initialRev.ID
	if a.ExifJSON == "" {
		a.ExifJSON = "{}"
	}
	if a.AnalysisJSON == "" {
		a.AnalysisJSON = "{}"
	}
	if a.RegionsJSON == "" {
		a.RegionsJSON = "[]"
	}
	if a.LockedFieldsJSON == "" {
		a.LockedFieldsJSON = "[]"
	}
	if a.ColorSpace == "" {
		a.ColorSpace = "srgb"
	}
	if a.AssetRole == "" {
		a.AssetRole = "photo"
	}
	if a.Status == "" {
		a.Status = "work_ready"
	}
	a.CreatedAt = now
	a.UpdatedAt = now

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		// Verify project belongs to tenant
		var pid string
		if err := conn.QueryRowContext(ctx,
			`SELECT id FROM projects WHERE tenant_id = ? AND id = ?`, a.TenantID, a.ProjectID,
		).Scan(&pid); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}

		if _, err := conn.ExecContext(ctx,
			`INSERT INTO assets(
				id, tenant_id, project_id, filename, mime_type, bytes, width, height,
				work_width, work_height, color_space, asset_role, status,
				src_key, work_key, thumb_key, ai_proxy_key,
				exif_json, analysis_json, regions_json, head_revision_id, locked_fields_json,
				created_at, updated_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			a.ID, a.TenantID, a.ProjectID, a.Filename, a.MimeType, a.Bytes, a.Width, a.Height,
			a.WorkWidth, a.WorkHeight, a.ColorSpace, a.AssetRole, a.Status,
			a.SrcKey, a.WorkKey, a.ThumbKey, a.AIProxyKey,
			a.ExifJSON, a.AnalysisJSON, a.RegionsJSON, a.HeadRevisionID, a.LockedFieldsJSON,
			ts(a.CreatedAt), ts(a.UpdatedAt),
		); err != nil {
			return err
		}

		_, err := conn.ExecContext(ctx,
			`INSERT INTO revisions(
				id, tenant_id, asset_id, parent_revision_id, author_type,
				recipe_json, layer_meta_json, locked_fields_json, critic_json,
				summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0,?)`,
			initialRev.ID, initialRev.TenantID, initialRev.AssetID, initialRev.ParentRevisionID, initialRev.AuthorType,
			initialRev.RecipeJSON, initialRev.LayerMetaJSON, initialRev.LockedFieldsJSON, initialRev.CriticJSON,
			initialRev.Summary, initialRev.IntentTagsJSON, initialRev.DiffChipsJSON, ts(initialRev.CreatedAt),
		)
		return err
	})
	return a, initialRev, err
}

func (s *Store) GetAsset(ctx context.Context, tenantID, assetID string) (Asset, error) {
	var a Asset
	var createdAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, project_id, filename, mime_type, bytes, width, height,
		        work_width, work_height, color_space, asset_role, status,
		        src_key, work_key, thumb_key, ai_proxy_key,
		        exif_json, analysis_json, regions_json, head_revision_id, locked_fields_json,
		        created_at, updated_at
		 FROM assets WHERE tenant_id = ? AND id = ?`, tenantID, assetID,
	).Scan(
		&a.ID, &a.TenantID, &a.ProjectID, &a.Filename, &a.MimeType, &a.Bytes, &a.Width, &a.Height,
		&a.WorkWidth, &a.WorkHeight, &a.ColorSpace, &a.AssetRole, &a.Status,
		&a.SrcKey, &a.WorkKey, &a.ThumbKey, &a.AIProxyKey,
		&a.ExifJSON, &a.AnalysisJSON, &a.RegionsJSON, &a.HeadRevisionID, &a.LockedFieldsJSON,
		&createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	a.CreatedAt = parseTS(createdAt)
	a.UpdatedAt = parseTS(updatedAt)
	return a, nil
}

// ListAssetsByProject returns primary photographic assets in the project (filtering out reference uploads).
func (s *Store) ListAssetsByProject(ctx context.Context, tenantID, projectID string) ([]Asset, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, project_id, filename, mime_type, bytes, width, height,
		        work_width, work_height, color_space, asset_role, status,
		        src_key, work_key, thumb_key, ai_proxy_key,
		        exif_json, analysis_json, regions_json, head_revision_id, locked_fields_json,
		        created_at, updated_at
		 FROM assets
		 WHERE tenant_id = ? AND project_id = ? AND asset_role != 'reference'
		 ORDER BY created_at DESC`,
		tenantID, projectID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Asset, 0)
	for rows.Next() {
		var a Asset
		var createdAt, updatedAt string
		if err := rows.Scan(
			&a.ID, &a.TenantID, &a.ProjectID, &a.Filename, &a.MimeType, &a.Bytes, &a.Width, &a.Height,
			&a.WorkWidth, &a.WorkHeight, &a.ColorSpace, &a.AssetRole, &a.Status,
			&a.SrcKey, &a.WorkKey, &a.ThumbKey, &a.AIProxyKey,
			&a.ExifJSON, &a.AnalysisJSON, &a.RegionsJSON, &a.HeadRevisionID, &a.LockedFieldsJSON,
			&createdAt, &updatedAt,
		); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTS(createdAt)
		a.UpdatedAt = parseTS(updatedAt)
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAssetRegions(ctx context.Context, tenantID, assetID, regionsJSON, status string) error {
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			`UPDATE assets SET regions_json = ?, status = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`,
			regionsJSON, status, now, tenantID, assetID,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) UpdateAssetAnalysis(ctx context.Context, tenantID, assetID, analysisJSON string) error {
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			`UPDATE assets SET analysis_json = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`,
			analysisJSON, now, tenantID, assetID,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *Store) UpdateAssetLocks(ctx context.Context, tenantID, assetID string, lockedFields []string) error {
	if lockedFields == nil {
		lockedFields = []string{}
	}
	b, err := json.Marshal(lockedFields)
	if err != nil {
		return err
	}
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			`UPDATE assets SET locked_fields_json = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`,
			string(b), now, tenantID, assetID,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// --- Revisions DAG & Optimistic Concurrency ---

// CommitRevision inserts a new revision and atomically advances assets.head_revision_id
// iff expectedHeadID matches the current head (or expectedHeadID == "").
func (s *Store) CommitRevision(ctx context.Context, rev Revision, expectedHeadID string) (Revision, error) {
	return s.CommitRevisionWithLockCheck(ctx, rev, expectedHeadID, "")
}

// CommitRevisionWithLockCheck inserts a new revision and atomically verifies BOTH
// head_revision_id (if expectedHeadID != "") AND locked_fields_json (if expectedLocksJSON != "")
// inside a single BEGIN IMMEDIATE write transaction, returning ErrHeadConflict or ErrLockChanged on race.
func (s *Store) CommitRevisionWithLockCheck(ctx context.Context, rev Revision, expectedHeadID, expectedLocksJSON string) (Revision, error) {
	now := time.Now().UTC()
	if rev.ID == "" {
		rev.ID = newID("rev")
	}
	if rev.LayerMetaJSON == "" {
		rev.LayerMetaJSON = "{}"
	}
	if rev.LockedFieldsJSON == "" {
		rev.LockedFieldsJSON = "[]"
	}
	if rev.IntentTagsJSON == "" {
		rev.IntentTagsJSON = "[]"
	}
	if rev.DiffChipsJSON == "" {
		rev.DiffChipsJSON = "[]"
	}
	rev.CreatedAt = now

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var currentHead, currentLocks string
		err := conn.QueryRowContext(ctx,
			`SELECT head_revision_id, locked_fields_json FROM assets WHERE tenant_id = ? AND id = ?`,
			rev.TenantID, rev.AssetID,
		).Scan(&currentHead, &currentLocks)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if expectedHeadID != "" && currentHead != expectedHeadID {
			return ErrHeadConflict{ExpectedHeadID: expectedHeadID, CurrentHeadID: currentHead}
		}
		if expectedLocksJSON != "" && currentLocks != expectedLocksJSON {
			return ErrLockChanged
		}
		if rev.ParentRevisionID == "" {
			rev.ParentRevisionID = currentHead
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO revisions(
				id, tenant_id, asset_id, parent_revision_id, author_type,
				recipe_json, layer_meta_json, locked_fields_json, critic_json,
				summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			rev.ID, rev.TenantID, rev.AssetID, rev.ParentRevisionID, rev.AuthorType,
			rev.RecipeJSON, rev.LayerMetaJSON, rev.LockedFieldsJSON, rev.CriticJSON,
			rev.Summary, rev.IntentTagsJSON, rev.DiffChipsJSON, boolToInt(rev.IsBranchConflict), ts(rev.CreatedAt),
		); err != nil {
			return err
		}
		var res sql.Result
		if expectedLocksJSON != "" {
			res, err = conn.ExecContext(ctx,
				`UPDATE assets SET head_revision_id = ?, updated_at = ?
				 WHERE tenant_id = ? AND id = ? AND head_revision_id = ? AND locked_fields_json = ?`,
				rev.ID, ts(now), rev.TenantID, rev.AssetID, currentHead, expectedLocksJSON,
			)
		} else {
			res, err = conn.ExecContext(ctx,
				`UPDATE assets SET head_revision_id = ?, updated_at = ?
				 WHERE tenant_id = ? AND id = ? AND head_revision_id = ?`,
				rev.ID, ts(now), rev.TenantID, rev.AssetID, currentHead,
			)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if expectedLocksJSON != "" {
				return ErrLockChanged
			}
			return ErrHeadConflict{ExpectedHeadID: expectedHeadID, CurrentHeadID: currentHead}
		}
		return nil
	})
	return rev, err
}

// GetRevisionByOrdinal fetches the 0-based chronological revision (v0=0, v1=1, ...) directly
// via SQL OFFSET so rollback works reliably even past 100/200 revisions.
func (s *Store) GetRevisionByOrdinal(ctx context.Context, tenantID, assetID string, ordinal int) (Revision, error) {
	if ordinal < 0 {
		return Revision{}, ErrNotFound
	}
	var r Revision
	var conflict int
	var createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, asset_id, parent_revision_id, author_type,
		        recipe_json, layer_meta_json, locked_fields_json, critic_json,
		        summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
		 FROM revisions
		 WHERE tenant_id = ? AND asset_id = ?
		 ORDER BY created_at ASC, rowid ASC
		 LIMIT 1 OFFSET ?`, tenantID, assetID, ordinal,
	).Scan(
		&r.ID, &r.TenantID, &r.AssetID, &r.ParentRevisionID, &r.AuthorType,
		&r.RecipeJSON, &r.LayerMetaJSON, &r.LockedFieldsJSON, &r.CriticJSON,
		&r.Summary, &r.IntentTagsJSON, &r.DiffChipsJSON, &conflict, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.IsBranchConflict = conflict != 0
	r.CreatedAt = parseTS(createdAt)
	return r, nil
}

// CreateBranchRevision inserts a parallel branch revision without moving assets.head_revision_id.
func (s *Store) CreateBranchRevision(ctx context.Context, rev Revision) (Revision, error) {
	now := time.Now().UTC()
	if rev.ID == "" {
		rev.ID = newID("rev")
	}
	if rev.LayerMetaJSON == "" {
		rev.LayerMetaJSON = "{}"
	}
	if rev.LockedFieldsJSON == "" {
		rev.LockedFieldsJSON = "[]"
	}
	if rev.IntentTagsJSON == "" {
		rev.IntentTagsJSON = "[]"
	}
	if rev.DiffChipsJSON == "" {
		rev.DiffChipsJSON = "[]"
	}
	rev.CreatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var exists string
		if err := conn.QueryRowContext(ctx,
			`SELECT id FROM assets WHERE tenant_id = ? AND id = ?`, rev.TenantID, rev.AssetID,
		).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		_, err := conn.ExecContext(ctx,
			`INSERT INTO revisions(
				id, tenant_id, asset_id, parent_revision_id, author_type,
				recipe_json, layer_meta_json, locked_fields_json, critic_json,
				summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			rev.ID, rev.TenantID, rev.AssetID, rev.ParentRevisionID, rev.AuthorType,
			rev.RecipeJSON, rev.LayerMetaJSON, rev.LockedFieldsJSON, rev.CriticJSON,
			rev.Summary, rev.IntentTagsJSON, rev.DiffChipsJSON, boolToInt(rev.IsBranchConflict), ts(rev.CreatedAt),
		)
		return err
	})
	return rev, err
}

// SetAssetHead switches assets.head_revision_id to an existing revision belonging to the same tenant+asset.
func (s *Store) SetAssetHead(ctx context.Context, tenantID, assetID, revisionID string) error {
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var rid string
		if err := conn.QueryRowContext(ctx,
			`SELECT id FROM revisions WHERE tenant_id = ? AND asset_id = ? AND id = ?`,
			tenantID, assetID, revisionID,
		).Scan(&rid); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		_, err := conn.ExecContext(ctx,
			`UPDATE assets SET head_revision_id = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`,
			revisionID, now, tenantID, assetID,
		)
		return err
	})
}

func (s *Store) GetRevision(ctx context.Context, tenantID, revisionID string) (Revision, error) {
	var r Revision
	var conflict int
	var createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, asset_id, parent_revision_id, author_type,
		        recipe_json, layer_meta_json, locked_fields_json, critic_json,
		        summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
		 FROM revisions WHERE tenant_id = ? AND id = ?`, tenantID, revisionID,
	).Scan(
		&r.ID, &r.TenantID, &r.AssetID, &r.ParentRevisionID, &r.AuthorType,
		&r.RecipeJSON, &r.LayerMetaJSON, &r.LockedFieldsJSON, &r.CriticJSON,
		&r.Summary, &r.IntentTagsJSON, &r.DiffChipsJSON, &conflict, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.IsBranchConflict = conflict != 0
	r.CreatedAt = parseTS(createdAt)
	return r, nil
}

// ListLatestRevisions returns the most recent N revisions in chronological ascending order
// (oldest -> newest) so histories with >100 revisions never truncate the current head.
func (s *Store) ListLatestRevisions(ctx context.Context, tenantID, assetID string, limit int) ([]Revision, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, asset_id, parent_revision_id, author_type,
		        recipe_json, layer_meta_json, locked_fields_json, critic_json,
		        summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
		 FROM revisions WHERE tenant_id = ? AND asset_id = ?
		 ORDER BY created_at DESC, rowid DESC LIMIT ?`, tenantID, assetID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Revision, 0)
	for rows.Next() {
		var r Revision
		var conflict int
		var createdAt string
		if err := rows.Scan(
			&r.ID, &r.TenantID, &r.AssetID, &r.ParentRevisionID, &r.AuthorType,
			&r.RecipeJSON, &r.LayerMetaJSON, &r.LockedFieldsJSON, &r.CriticJSON,
			&r.Summary, &r.IntentTagsJSON, &r.DiffChipsJSON, &conflict, &createdAt,
		); err != nil {
			return nil, err
		}
		r.IsBranchConflict = conflict != 0
		r.CreatedAt = parseTS(createdAt)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to chronological ascending order
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// AdoptSandboxCandidate atomically validates a sandbox candidate (tenant+asset ownership, non-expired,
// critic verdict PASS/WARN, optional optimistic expectedHeadID), creates a variant revision, and advances head.
func (s *Store) AdoptSandboxCandidate(ctx context.Context, tenantID, assetID, candidateID, expectedHeadID string) (Revision, error) {
	now := time.Now().UTC()
	var rev Revision
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var cand SandboxCandidate
		var expAt, createdAt string
		err := conn.QueryRowContext(ctx,
			`SELECT id, tenant_id, run_id, asset_id, label, style_hint, recipe_json, critic_json,
			        region_stats_json, diff_chips_json, blocked_locked_fields_json, clamped_fields_json,
			        preview_key, compare_key, expires_at, created_at
			 FROM sandbox_candidates WHERE tenant_id = ? AND id = ?`, tenantID, candidateID,
		).Scan(
			&cand.ID, &cand.TenantID, &cand.RunID, &cand.AssetID, &cand.Label, &cand.StyleHint, &cand.RecipeJSON, &cand.CriticJSON,
			&cand.RegionStatsJSON, &cand.DiffChipsJSON, &cand.BlockedLockedFieldsJSON, &cand.ClampedFieldsJSON,
			&cand.PreviewKey, &cand.CompareKey, &expAt, &createdAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cand.AssetID != assetID {
			return ErrNotFound
		}
		cand.ExpiresAt = parseTS(expAt)
		if !now.Before(cand.ExpiresAt) {
			return ErrCandidateExpired
		}
		var crit struct {
			Verdict string `json:"verdict"`
		}
		if err := json.Unmarshal([]byte(cand.CriticJSON), &crit); err != nil || (crit.Verdict != "PASS" && crit.Verdict != "WARN") {
			return ErrCandidateRejected
		}

		var currentHead, assetLocks string
		err = conn.QueryRowContext(ctx,
			`SELECT head_revision_id, locked_fields_json FROM assets WHERE tenant_id = ? AND id = ?`,
			tenantID, assetID,
		).Scan(&currentHead, &assetLocks)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if expectedHeadID != "" && currentHead != expectedHeadID {
			return ErrHeadConflict{ExpectedHeadID: expectedHeadID, CurrentHeadID: currentHead}
		}

		diffChips := cand.DiffChipsJSON
		if diffChips == "" {
			diffChips = "[]"
		}
		if assetLocks == "" {
			assetLocks = "[]"
		}
		summary := "采纳方案 " + cand.Label
		if strings.TrimSpace(cand.Label) == "" {
			summary = "采纳沙箱候选"
		}
		rev = Revision{
			ID:               newID("rev"),
			TenantID:         tenantID,
			AssetID:          assetID,
			ParentRevisionID: currentHead,
			AuthorType:       "variant",
			RecipeJSON:       cand.RecipeJSON,
			LayerMetaJSON:    "{}",
			LockedFieldsJSON: assetLocks,
			CriticJSON:       cand.CriticJSON,
			Summary:          summary,
			IntentTagsJSON:   "[]",
			DiffChipsJSON:    diffChips,
			CreatedAt:        now,
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO revisions(
				id, tenant_id, asset_id, parent_revision_id, author_type,
				recipe_json, layer_meta_json, locked_fields_json, critic_json,
				summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,0,?)`,
			rev.ID, rev.TenantID, rev.AssetID, rev.ParentRevisionID, rev.AuthorType,
			rev.RecipeJSON, rev.LayerMetaJSON, rev.LockedFieldsJSON, rev.CriticJSON,
			rev.Summary, rev.IntentTagsJSON, rev.DiffChipsJSON, ts(rev.CreatedAt),
		); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx,
			`UPDATE assets SET head_revision_id = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`,
			rev.ID, ts(now), tenantID, assetID,
		)
		return err
	})
	return rev, err
}

// MarkInterruptedJobsFailed marks stale queued/running agent runs and export jobs from a prior crash
// as failed and releases any orphaned quota reservations atomically on startup.
func (s *Store) MarkInterruptedJobsFailed(ctx context.Context) (runsAffected int64, exportsAffected int64, err error) {
	now := ts(time.Now().UTC())
	const msg = "interrupted by server restart"
	err = s.withWriteTx(ctx, func(conn *sql.Conn) error {
		// Release orphaned quota reservations belonging to interrupted runs first.
		rows, err := conn.QueryContext(ctx,
			`SELECT q.id, q.tenant_id, q.reserved_units
			 FROM quota_reservations q
			 JOIN agent_runs r ON r.id = q.run_id AND r.tenant_id = q.tenant_id
			 WHERE q.status = 'reserved' AND r.status IN ('queued', 'running')`,
		)
		if err != nil {
			return err
		}
		type qrec struct {
			id, tenantID string
			reserved     int64
		}
		var orphaned []qrec
		for rows.Next() {
			var q qrec
			if err := rows.Scan(&q.id, &q.tenantID, &q.reserved); err != nil {
				rows.Close()
				return err
			}
			orphaned = append(orphaned, q)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, q := range orphaned {
			if _, err := conn.ExecContext(ctx,
				`UPDATE quota_reservations SET status = 'released', actual_units = 0, settled_at = ? WHERE tenant_id = ? AND id = ?`,
				now, q.tenantID, q.id,
			); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx,
				`UPDATE tenants SET reserved_quota_units = MAX(0, reserved_quota_units - ?) WHERE id = ?`,
				q.reserved, q.tenantID,
			); err != nil {
				return err
			}
		}

		resRuns, err := conn.ExecContext(ctx,
			`UPDATE agent_runs SET status = 'failed', error_msg = ?, updated_at = ?
			 WHERE status IN ('queued', 'running')`,
			msg, now,
		)
		if err != nil {
			return err
		}
		runsAffected, _ = resRuns.RowsAffected()

		resExp, err := conn.ExecContext(ctx,
			`UPDATE export_jobs SET status = 'failed', error_msg = ?, updated_at = ?
			 WHERE status IN ('pending', 'queued', 'running')`,
			msg, now,
		)
		if err != nil {
			return err
		}
		exportsAffected, _ = resExp.RowsAffected()
		return nil
	})
	return runsAffected, exportsAffected, err
}

// ListRevisions returns revisions in chronological order (oldest -> newest) so the Revision DAG
// renders naturally from v0 original to current head.
func (s *Store) ListRevisions(ctx context.Context, tenantID, assetID string, limit int) ([]Revision, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, asset_id, parent_revision_id, author_type,
		        recipe_json, layer_meta_json, locked_fields_json, critic_json,
		        summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
		 FROM revisions WHERE tenant_id = ? AND asset_id = ?
		 ORDER BY created_at ASC, rowid ASC LIMIT ?`, tenantID, assetID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Revision, 0)
	for rows.Next() {
		var r Revision
		var conflict int
		var createdAt string
		if err := rows.Scan(
			&r.ID, &r.TenantID, &r.AssetID, &r.ParentRevisionID, &r.AuthorType,
			&r.RecipeJSON, &r.LayerMetaJSON, &r.LockedFieldsJSON, &r.CriticJSON,
			&r.Summary, &r.IntentTagsJSON, &r.DiffChipsJSON, &conflict, &createdAt,
		); err != nil {
			return nil, err
		}
		r.IsBranchConflict = conflict != 0
		r.CreatedAt = parseTS(createdAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListRecentAgentRuns returns the latest N completed/committed runs for an asset (chronological oldest->newest)
// so PRE_PERCEIVE can inject a compact multi-turn text ledger (user prompt + AI diff_chips).
func (s *Store) ListRecentAgentRuns(ctx context.Context, tenantID, assetID string, limit int) ([]AgentRun, error) {
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, asset_id, batch_id, base_revision_id, mode, route,
		        prompt, ref_asset_id, status, result_revision_id, usage_json, error_msg,
		        created_at, updated_at
		 FROM (
			SELECT id, tenant_id, asset_id, batch_id, base_revision_id, mode, route,
			       prompt, ref_asset_id, status, result_revision_id, usage_json, error_msg,
			       created_at, updated_at, rowid
			FROM agent_runs
			WHERE tenant_id = ? AND asset_id = ? AND status IN ('committed', 'conflict', 'awaiting_selection')
			ORDER BY created_at DESC, rowid DESC LIMIT ?
		 ) ORDER BY created_at ASC, rowid ASC`,
		tenantID, assetID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentRun, 0)
	for rows.Next() {
		var r AgentRun
		var assetID, batchID sql.NullString
		var createdAt, updatedAt string
		if err := rows.Scan(
			&r.ID, &r.TenantID, &assetID, &batchID, &r.BaseRevisionID, &r.Mode, &r.Route,
			&r.Prompt, &r.RefAssetID, &r.Status, &r.ResultRevisionID, &r.UsageJSON, &r.ErrorMsg,
			&createdAt, &updatedAt,
		); err != nil {
			return nil, err
		}
		r.AssetID = assetID.String
		r.BatchID = batchID.String
		r.CreatedAt = parseTS(createdAt)
		r.UpdatedAt = parseTS(updatedAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- Custom Looks ---

func (s *Store) CreateCustomLook(ctx context.Context, l CustomLook) (CustomLook, error) {
	now := time.Now().UTC()
	if l.ID == "" {
		l.ID = newID("clook")
	}
	if l.MoodTagsJSON == "" {
		l.MoodTagsJSON = "[]"
	}
	if l.RecipeJSON == "" {
		l.RecipeJSON = "{}"
	}
	l.CreatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO custom_looks(
				id, tenant_id, name, category, kind, description, mood_tags_json,
				is_monochrome, lut_size, recipe_json, cube_key, created_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			l.ID, l.TenantID, l.Name, l.Category, l.Kind, l.Description, l.MoodTagsJSON,
			boolToInt(l.IsMonochrome), l.LUTSize, l.RecipeJSON, l.CubeKey, ts(l.CreatedAt),
		)
		return err
	})
	return l, err
}

func (s *Store) GetCustomLook(ctx context.Context, tenantID, lookID string) (CustomLook, error) {
	var l CustomLook
	var mono int
	var createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, name, category, kind, description, mood_tags_json,
		        is_monochrome, lut_size, recipe_json, cube_key, created_at
		 FROM custom_looks WHERE tenant_id = ? AND id = ?`, tenantID, lookID,
	).Scan(
		&l.ID, &l.TenantID, &l.Name, &l.Category, &l.Kind, &l.Description, &l.MoodTagsJSON,
		&mono, &l.LUTSize, &l.RecipeJSON, &l.CubeKey, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrNotFound
	}
	if err != nil {
		return l, err
	}
	l.IsMonochrome = mono != 0
	l.CreatedAt = parseTS(createdAt)
	return l, nil
}

func (s *Store) ListCustomLooks(ctx context.Context, tenantID string) ([]CustomLook, error) {
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, name, category, kind, description, mood_tags_json,
		        is_monochrome, lut_size, recipe_json, cube_key, created_at
		 FROM custom_looks WHERE tenant_id = ? ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CustomLook, 0)
	for rows.Next() {
		var l CustomLook
		var mono int
		var createdAt string
		if err := rows.Scan(
			&l.ID, &l.TenantID, &l.Name, &l.Category, &l.Kind, &l.Description, &l.MoodTagsJSON,
			&mono, &l.LUTSize, &l.RecipeJSON, &l.CubeKey, &createdAt,
		); err != nil {
			return nil, err
		}
		l.IsMonochrome = mono != 0
		l.CreatedAt = parseTS(createdAt)
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) DeleteCustomLook(ctx context.Context, tenantID, lookID string) (CustomLook, error) {
	l, err := s.GetCustomLook(ctx, tenantID, lookID)
	if err != nil {
		return l, err
	}
	err = s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			`DELETE FROM custom_looks WHERE tenant_id = ? AND id = ?`, tenantID, lookID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
	return l, err
}

// --- Taste Profiles (<= 600 runes / 2048 bytes) ---

func (s *Store) UpsertTasteProfile(ctx context.Context, tenantID, projectID, content string) (TasteProfile, error) {
	if utf8.RuneCountInString(content) > 600 || len(content) > 2048 {
		return TasteProfile{}, ErrTasteProfileTooLong
	}
	now := time.Now().UTC()
	tp := TasteProfile{
		ID:        newID("tst"),
		TenantID:  tenantID,
		ProjectID: projectID,
		Content:   content,
		UpdatedAt: now,
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO taste_profiles(id, tenant_id, project_id, project_fk, content, updated_at)
			 VALUES(?,?,?,?,?,?)
			 ON CONFLICT(tenant_id, project_id) DO UPDATE SET project_fk = excluded.project_fk, content = excluded.content, updated_at = excluded.updated_at`,
			tp.ID, tp.TenantID, tp.ProjectID, nullStr(tp.ProjectID), tp.Content, ts(tp.UpdatedAt),
		)
		return err
	})
	return tp, err
}

func (s *Store) GetTasteProfile(ctx context.Context, tenantID, projectID string) (TasteProfile, error) {
	var tp TasteProfile
	var updatedAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, project_id, content, updated_at
		 FROM taste_profiles WHERE tenant_id = ? AND project_id = ?`, tenantID, projectID,
	).Scan(&tp.ID, &tp.TenantID, &tp.ProjectID, &tp.Content, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return TasteProfile{TenantID: tenantID, ProjectID: projectID}, nil
	}
	if err != nil {
		return tp, err
	}
	tp.UpdatedAt = parseTS(updatedAt)
	return tp, nil
}

// --- Agent Runs, Events & Sandbox Candidates ---

func (s *Store) CreateAgentRun(ctx context.Context, run AgentRun) (AgentRun, error) {
	return s.CreateAgentRunWithQuota(ctx, run, 0)
}

// CreateAgentRunWithQuota atomically checks/rolls over tenant quota, reserves reserveUnits
// (when > 0), and inserts the agent_runs row inside ONE BEGIN IMMEDIATE transaction.
func (s *Store) CreateAgentRunWithQuota(ctx context.Context, run AgentRun, reserveUnits int64) (AgentRun, error) {
	if reserveUnits < 0 {
		reserveUnits = 0
	}
	now := time.Now().UTC()
	if run.ID == "" {
		run.ID = newID("run")
	}
	if run.Status == "" {
		run.Status = "queued"
	}
	if run.UsageJSON == "" {
		run.UsageJSON = "{}"
	}
	run.CreatedAt = now
	run.UpdatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if reserveUnits > 0 {
			var monthly, used, reserved int64
			var resetAtStr string
			err := conn.QueryRowContext(ctx,
				`SELECT monthly_quota_units, used_quota_units, reserved_quota_units, quota_reset_at FROM tenants WHERE id = ?`,
				run.TenantID,
			).Scan(&monthly, &used, &reserved, &resetAtStr)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if resetAt := parseTS(resetAtStr); !resetAt.IsZero() && now.After(resetAt) {
				used = 0
				nextReset := nextMonthlyReset(now)
				if _, err := conn.ExecContext(ctx,
					`UPDATE tenants SET used_quota_units = 0, quota_reset_at = ? WHERE id = ?`,
					ts(nextReset), run.TenantID,
				); err != nil {
					return err
				}
			}
			if used+reserved+reserveUnits > monthly {
				return ErrQuotaExceeded
			}
			if _, err := conn.ExecContext(ctx,
				`UPDATE tenants SET reserved_quota_units = reserved_quota_units + ? WHERE id = ?`,
				reserveUnits, run.TenantID,
			); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx,
				`INSERT INTO quota_reservations(id, tenant_id, run_id, reserved_units, actual_units, status, created_at)
				 VALUES(?,?,?,?,0,'reserved',?)`,
				newID("qres"), run.TenantID, run.ID, reserveUnits, ts(now),
			); err != nil {
				return err
			}
		}

		_, err := conn.ExecContext(ctx,
			`INSERT INTO agent_runs(
				id, tenant_id, asset_id, batch_id, base_revision_id, mode, route,
				prompt, ref_asset_id, status, result_revision_id, usage_json, error_msg,
				created_at, updated_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			run.ID, run.TenantID, nullStr(run.AssetID), nullStr(run.BatchID), run.BaseRevisionID, run.Mode, run.Route,
			run.Prompt, run.RefAssetID, run.Status, run.ResultRevisionID, run.UsageJSON, run.ErrorMsg,
			ts(run.CreatedAt), ts(run.UpdatedAt),
		)
		return err
	})
	return run, err
}

// FinalizeAgentRun atomically settles quota, updates agent_runs terminal status, injects the live
// tenant quota snapshot into doneEventPayload, and persists the terminal "done" agent_events row
// inside ONE BEGIN IMMEDIATE transaction. Caller broadcasts to SSE Broker ONLY after commit!
func (s *Store) FinalizeAgentRun(
	ctx context.Context,
	tenantID, runID, route, status, resultRevID, usageJSON, errMsg string,
	actualUnits int64,
	doneEventPayload map[string]any,
) (AgentEvent, Tenant, error) {
	if actualUnits < 0 {
		actualUnits = 0
	}
	now := time.Now().UTC()
	nowStr := ts(now)
	var doneEv AgentEvent
	var ten Tenant

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		// 1. Settle quota reservation idempotently
		var resID, qStatus string
		var reserved int64
		qerr := conn.QueryRowContext(ctx,
			`SELECT id, reserved_units, status FROM quota_reservations WHERE tenant_id = ? AND run_id = ?`,
			tenantID, runID,
		).Scan(&resID, &reserved, &qStatus)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		if qerr == nil && qStatus == "reserved" {
			newStatus := "settled"
			if actualUnits == 0 {
				newStatus = "released"
			}
			if _, err := conn.ExecContext(ctx,
				`UPDATE quota_reservations SET actual_units = ?, status = ?, settled_at = ? WHERE tenant_id = ? AND id = ?`,
				actualUnits, newStatus, nowStr, tenantID, resID,
			); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx,
				`UPDATE tenants
				 SET reserved_quota_units = MAX(0, reserved_quota_units - ?),
				     used_quota_units = used_quota_units + ?
				 WHERE id = ?`,
				reserved, actualUnits, tenantID,
			); err != nil {
				return err
			}
		}

		// 2. Read updated tenant quota snapshot
		var tReset, tCreated string
		if err := conn.QueryRowContext(ctx,
			`SELECT id, name, plan, monthly_quota_units, used_quota_units, reserved_quota_units, quota_reset_at, created_at
			 FROM tenants WHERE id = ?`, tenantID,
		).Scan(&ten.ID, &ten.Name, &ten.Plan, &ten.MonthlyQuotaUnits, &ten.UsedQuotaUnits, &ten.ReservedQuotaUnits, &tReset, &tCreated); err != nil {
			return err
		}
		ten.QuotaResetAt = parseTS(tReset)
		ten.CreatedAt = parseTS(tCreated)

		// 3. Update agent_runs terminal record
		if _, err := conn.ExecContext(ctx,
			`UPDATE agent_runs
			 SET route = CASE WHEN ? != '' THEN ? ELSE route END,
			     status = ?,
			     result_revision_id = CASE WHEN ? != '' THEN ? ELSE result_revision_id END,
			     usage_json = CASE WHEN ? != '' THEN ? ELSE usage_json END,
			     error_msg = ?,
			     updated_at = ?
			 WHERE tenant_id = ? AND id = ?`,
			route, route, status, resultRevID, resultRevID, usageJSON, usageJSON, errMsg, nowStr, tenantID, runID,
		); err != nil {
			return err
		}

		// 4. Persist terminal "done" event with live quota snapshot
		payloadCopy := make(map[string]any, len(doneEventPayload)+1)
		for k, v := range doneEventPayload {
			payloadCopy[k] = v
		}
		remaining := ten.MonthlyQuotaUnits - ten.UsedQuotaUnits - ten.ReservedQuotaUnits
		if remaining < 0 {
			remaining = 0
		}
		payloadCopy["quota"] = map[string]any{
			"monthly_quota_units":   ten.MonthlyQuotaUnits,
			"used_quota_units":      ten.UsedQuotaUnits,
			"reserved_quota_units":  ten.ReservedQuotaUnits,
			"remaining_quota_units": remaining,
		}
		payloadBytes, merr := json.Marshal(payloadCopy)
		if merr != nil {
			payloadBytes = []byte(`{}`)
		}
		res, err := conn.ExecContext(ctx,
			`INSERT INTO agent_events(tenant_id, run_id, event_type, payload_json, created_at)
			 VALUES(?,?,?,?,?)`,
			tenantID, runID, "done", string(payloadBytes), nowStr,
		)
		if err != nil {
			return err
		}
		evID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		doneEv = AgentEvent{
			ID:          evID,
			TenantID:    tenantID,
			RunID:       runID,
			EventType:   "done",
			PayloadJSON: string(payloadBytes),
			CreatedAt:   now,
		}
		return nil
	})
	return doneEv, ten, err
}

func (s *Store) UpdateAgentRun(ctx context.Context, tenantID, runID, route, status, resultRevID, usageJSON, errMsg string) error {
	now := nowISO()
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`UPDATE agent_runs
			 SET route = CASE WHEN ? != '' THEN ? ELSE route END,
			     status = ?,
			     result_revision_id = CASE WHEN ? != '' THEN ? ELSE result_revision_id END,
			     usage_json = CASE WHEN ? != '' THEN ? ELSE usage_json END,
			     error_msg = ?,
			     updated_at = ?
			 WHERE tenant_id = ? AND id = ?`,
			route, route, status, resultRevID, resultRevID, usageJSON, usageJSON, errMsg, now, tenantID, runID,
		)
		return err
	})
}

func (s *Store) GetAgentRun(ctx context.Context, tenantID, runID string) (AgentRun, error) {
	var r AgentRun
	var assetID, batchID sql.NullString
	var createdAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, asset_id, batch_id, base_revision_id, mode, route,
		        prompt, ref_asset_id, status, result_revision_id, usage_json, error_msg,
		        created_at, updated_at
		 FROM agent_runs WHERE tenant_id = ? AND id = ?`, tenantID, runID,
	).Scan(
		&r.ID, &r.TenantID, &assetID, &batchID, &r.BaseRevisionID, &r.Mode, &r.Route,
		&r.Prompt, &r.RefAssetID, &r.Status, &r.ResultRevisionID, &r.UsageJSON, &r.ErrorMsg,
		&createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	r.AssetID = assetID.String
	r.BatchID = batchID.String
	r.CreatedAt = parseTS(createdAt)
	r.UpdatedAt = parseTS(updatedAt)
	return r, nil
}

func (s *Store) AppendAgentEvent(ctx context.Context, tenantID, runID, eventType, payloadJSON string) (AgentEvent, error) {
	now := time.Now().UTC()
	ev := AgentEvent{
		TenantID:    tenantID,
		RunID:       runID,
		EventType:   eventType,
		PayloadJSON: payloadJSON,
		CreatedAt:   now,
	}
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx,
			`INSERT INTO agent_events(tenant_id, run_id, event_type, payload_json, created_at)
			 VALUES(?,?,?,?,?)`,
			tenantID, runID, eventType, payloadJSON, ts(now),
		)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		ev.ID = id
		return nil
	})
	return ev, err
}

func (s *Store) ListAgentEventsAfter(ctx context.Context, tenantID, runID string, afterID int64) ([]AgentEvent, error) {
	return s.ListAgentEventsAfterPaginated(ctx, tenantID, runID, afterID, 500)
}

func (s *Store) ListAgentEventsAfterPaginated(ctx context.Context, tenantID, runID string, afterID int64, limit int) ([]AgentEvent, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, run_id, event_type, payload_json, created_at
		 FROM agent_events
		 WHERE tenant_id = ? AND run_id = ? AND id > ?
		 ORDER BY id ASC LIMIT ?`, tenantID, runID, afterID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentEvent, 0)
	for rows.Next() {
		var e AgentEvent
		var createdAt string
		if err := rows.Scan(&e.ID, &e.TenantID, &e.RunID, &e.EventType, &e.PayloadJSON, &createdAt); err != nil {
			return nil, err
		}
		e.CreatedAt = parseTS(createdAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) CreateSandboxCandidate(ctx context.Context, c SandboxCandidate) (SandboxCandidate, error) {
	now := time.Now().UTC()
	if c.ID == "" {
		c.ID = newID("cand")
	}
	if c.ExpiresAt.IsZero() {
		c.ExpiresAt = now.Add(24 * time.Hour)
	}
	if c.CriticJSON == "" {
		c.CriticJSON = "{}"
	}
	if c.RegionStatsJSON == "" {
		c.RegionStatsJSON = "[]"
	}
	if c.DiffChipsJSON == "" {
		c.DiffChipsJSON = "[]"
	}
	if c.BlockedLockedFieldsJSON == "" {
		c.BlockedLockedFieldsJSON = "[]"
	}
	if c.ClampedFieldsJSON == "" {
		c.ClampedFieldsJSON = "[]"
	}
	c.CreatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO sandbox_candidates(
				id, tenant_id, run_id, asset_id, label, style_hint, recipe_json, critic_json,
				region_stats_json, diff_chips_json, blocked_locked_fields_json, clamped_fields_json,
				preview_key, compare_key, expires_at, created_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			c.ID, c.TenantID, c.RunID, c.AssetID, c.Label, c.StyleHint, c.RecipeJSON, c.CriticJSON,
			c.RegionStatsJSON, c.DiffChipsJSON, c.BlockedLockedFieldsJSON, c.ClampedFieldsJSON,
			c.PreviewKey, c.CompareKey, ts(c.ExpiresAt), ts(c.CreatedAt),
		)
		return err
	})
	return c, err
}

func (s *Store) GetSandboxCandidate(ctx context.Context, tenantID, candidateID string) (SandboxCandidate, error) {
	var c SandboxCandidate
	var expAt, createdAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, run_id, asset_id, label, style_hint, recipe_json, critic_json,
		        region_stats_json, diff_chips_json, blocked_locked_fields_json, clamped_fields_json,
		        preview_key, compare_key, expires_at, created_at
		 FROM sandbox_candidates WHERE tenant_id = ? AND id = ?`, tenantID, candidateID,
	).Scan(
		&c.ID, &c.TenantID, &c.RunID, &c.AssetID, &c.Label, &c.StyleHint, &c.RecipeJSON, &c.CriticJSON,
		&c.RegionStatsJSON, &c.DiffChipsJSON, &c.BlockedLockedFieldsJSON, &c.ClampedFieldsJSON,
		&c.PreviewKey, &c.CompareKey, &expAt, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, err
	}
	c.ExpiresAt = parseTS(expAt)
	c.CreatedAt = parseTS(createdAt)
	return c, nil
}

// ExpiredObject represents an expired sandbox file to GC from ObjectStore.
type ExpiredObject struct {
	TenantID string
	Key      string
}

// ListExpiredSandboxCandidates lists up to limit expired sandbox candidates so GC can
// delete object blobs first and remove DB rows ONLY after object deletion succeeds.
func (s *Store) ListExpiredSandboxCandidates(ctx context.Context, before time.Time, limit int) ([]SandboxCandidate, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	cutoff := ts(before)
	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, run_id, asset_id, preview_key, compare_key, expires_at, created_at
		 FROM sandbox_candidates
		 WHERE expires_at < ?
		 ORDER BY expires_at ASC LIMIT ?`, cutoff, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SandboxCandidate, 0)
	for rows.Next() {
		var c SandboxCandidate
		var expAt, createdAt string
		if err := rows.Scan(&c.ID, &c.TenantID, &c.RunID, &c.AssetID, &c.PreviewKey, &c.CompareKey, &expAt, &createdAt); err != nil {
			return nil, err
		}
		c.ExpiresAt = parseTS(expAt)
		c.CreatedAt = parseTS(createdAt)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteSandboxCandidateByID deletes a single expired candidate row after its objects have been removed.
func (s *Store) DeleteSandboxCandidateByID(ctx context.Context, tenantID, candidateID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`DELETE FROM sandbox_candidates WHERE tenant_id = ? AND id = ?`,
			tenantID, candidateID,
		)
		return err
	})
}

func (s *Store) DeleteExpiredSandboxCandidates(ctx context.Context, before time.Time) ([]ExpiredObject, error) {
	cutoff := ts(before)
	var objs []ExpiredObject
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx,
			`SELECT tenant_id, preview_key, compare_key FROM sandbox_candidates WHERE expires_at < ?`, cutoff)
		if err != nil {
			return err
		}
		for rows.Next() {
			var tid, pk, ck string
			if err := rows.Scan(&tid, &pk, &ck); err != nil {
				rows.Close()
				return err
			}
			if pk != "" {
				objs = append(objs, ExpiredObject{TenantID: tid, Key: pk})
			}
			if ck != "" {
				objs = append(objs, ExpiredObject{TenantID: tid, Key: ck})
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `DELETE FROM sandbox_candidates WHERE expires_at < ?`, cutoff)
		return err
	})
	return objs, err
}

// --- Batches & Batch Items ---

func (s *Store) CreateBatchWithItems(ctx context.Context, b Batch, items []BatchItem) (Batch, []BatchItem, error) {
	now := time.Now().UTC()
	if b.ID == "" {
		b.ID = newID("bat")
	}
	if b.Status == "" {
		b.Status = "clustered"
	}
	if b.ClustersJSON == "" {
		b.ClustersJSON = "[]"
	}
	b.CreatedAt = now
	b.UpdatedAt = now

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO batches(id, tenant_id, project_id, name, status, clusters_json, created_at, updated_at)
			 VALUES(?,?,?,?,?,?,?,?)`,
			b.ID, b.TenantID, b.ProjectID, b.Name, b.Status, b.ClustersJSON, ts(b.CreatedAt), ts(b.UpdatedAt),
		); err != nil {
			return err
		}
		for i := range items {
			if items[i].ID == "" {
				items[i].ID = newID("bit")
			}
			items[i].TenantID = b.TenantID
			items[i].BatchID = b.ID
			if items[i].CriticJSON == "" {
				items[i].CriticJSON = "{}"
			}
			if items[i].Status == "" {
				items[i].Status = "clustered"
			}
			items[i].UpdatedAt = now
			if _, err := conn.ExecContext(ctx,
				`INSERT INTO batch_items(
					id, tenant_id, batch_id, asset_id, cluster_id, is_anchor,
					anchor_revision_id, applied_revision_id, delta_ev, delta_cct,
					deviation_score, is_outlier, preview_key, critic_json, status, updated_at
				) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				items[i].ID, items[i].TenantID, items[i].BatchID, items[i].AssetID, items[i].ClusterID,
				boolToInt(items[i].IsAnchor), items[i].AnchorRevisionID, items[i].AppliedRevisionID,
				items[i].DeltaEV, items[i].DeltaCCT, items[i].DeviationScore, boolToInt(items[i].IsOutlier),
				items[i].PreviewKey, items[i].CriticJSON, items[i].Status, ts(items[i].UpdatedAt),
			); err != nil {
				return err
			}
		}
		return nil
	})
	return b, items, err
}

func (s *Store) GetBatch(ctx context.Context, tenantID, batchID string) (Batch, []BatchItem, error) {
	var b Batch
	var createdAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, project_id, name, status, clusters_json, created_at, updated_at
		 FROM batches WHERE tenant_id = ? AND id = ?`, tenantID, batchID,
	).Scan(&b.ID, &b.TenantID, &b.ProjectID, &b.Name, &b.Status, &b.ClustersJSON, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return b, nil, ErrNotFound
	}
	if err != nil {
		return b, nil, err
	}
	b.CreatedAt = parseTS(createdAt)
	b.UpdatedAt = parseTS(updatedAt)

	rows, err := s.readDB.QueryContext(ctx,
		`SELECT id, tenant_id, batch_id, asset_id, cluster_id, is_anchor,
		        anchor_revision_id, applied_revision_id, delta_ev, delta_cct,
		        deviation_score, is_outlier, preview_key, critic_json, status, updated_at
		 FROM batch_items WHERE tenant_id = ? AND batch_id = ? ORDER BY cluster_id, is_anchor DESC, deviation_score DESC`,
		tenantID, batchID,
	)
	if err != nil {
		return b, nil, err
	}
	defer rows.Close()
	items := make([]BatchItem, 0)
	for rows.Next() {
		var it BatchItem
		var anchor, outlier int
		var uAt string
		if err := rows.Scan(
			&it.ID, &it.TenantID, &it.BatchID, &it.AssetID, &it.ClusterID, &anchor,
			&it.AnchorRevisionID, &it.AppliedRevisionID, &it.DeltaEV, &it.DeltaCCT,
			&it.DeviationScore, &outlier, &it.PreviewKey, &it.CriticJSON, &it.Status, &uAt,
		); err != nil {
			return b, nil, err
		}
		it.IsAnchor = anchor != 0
		it.IsOutlier = outlier != 0
		it.UpdatedAt = parseTS(uAt)
		items = append(items, it)
	}
	return b, items, rows.Err()
}

func (s *Store) UpdateBatchClusters(ctx context.Context, tenantID, batchID, clustersJSON string, items []BatchItem) error {
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var exists string
		err := conn.QueryRowContext(ctx,
			`SELECT id FROM batches WHERE tenant_id = ? AND id = ?`, tenantID, batchID,
		).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		// Validate complete, unique member set and anchor membership inside the write transaction.
		rows, err := conn.QueryContext(ctx,
			`SELECT asset_id FROM batch_items WHERE tenant_id = ? AND batch_id = ?`,
			tenantID, batchID,
		)
		if err != nil {
			return err
		}
		existingAssets := make(map[string]struct{})
		for rows.Next() {
			var aid string
			if err := rows.Scan(&aid); err != nil {
				rows.Close()
				return err
			}
			existingAssets[aid] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		seen := make(map[string]struct{}, len(items))
		clusterAnchors := make(map[string]int)
		clusterMembers := make(map[string]int)
		for _, it := range items {
			if it.AssetID == "" || it.ClusterID == "" {
				return fmt.Errorf("%w: empty asset_id or cluster_id", ErrInvalidBatchClusters)
			}
			if _, ok := existingAssets[it.AssetID]; !ok {
				return fmt.Errorf("%w: unknown asset_id %s", ErrInvalidBatchClusters, it.AssetID)
			}
			if _, dup := seen[it.AssetID]; dup {
				return fmt.Errorf("%w: duplicate asset_id %s", ErrInvalidBatchClusters, it.AssetID)
			}
			seen[it.AssetID] = struct{}{}
			clusterMembers[it.ClusterID]++
			if it.IsAnchor {
				clusterAnchors[it.ClusterID]++
			}
		}
		if len(seen) != len(existingAssets) {
			return fmt.Errorf("%w: expected %d batch assets, got %d", ErrInvalidBatchClusters, len(existingAssets), len(seen))
		}
		for cid := range clusterMembers {
			if clusterAnchors[cid] != 1 {
				return fmt.Errorf("%w: cluster %s must have exactly 1 anchor within its members (got %d)", ErrInvalidBatchClusters, cid, clusterAnchors[cid])
			}
		}

		if _, err := conn.ExecContext(ctx,
			`UPDATE batches SET clusters_json = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`,
			clustersJSON, now, tenantID, batchID,
		); err != nil {
			return err
		}
		for _, it := range items {
			if _, err := conn.ExecContext(ctx,
				`UPDATE batch_items
				 SET cluster_id = ?, is_anchor = ?, updated_at = ?
				 WHERE tenant_id = ? AND batch_id = ? AND asset_id = ?`,
				it.ClusterID, boolToInt(it.IsAnchor), now, tenantID, batchID, it.AssetID,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// CommitBatchItemPropagation atomically commits a propagated target revision (with optimistic expectedHeadID)
// and updates the corresponding batch_items row in a single write transaction.
func (s *Store) CommitBatchItemPropagation(ctx context.Context, tenantID, batchID string, rev Revision, expectedHeadID string, bi BatchItem) (Revision, error) {
	now := time.Now().UTC()
	if rev.ID == "" {
		rev.ID = newID("rev")
	}
	if rev.LayerMetaJSON == "" {
		rev.LayerMetaJSON = "{}"
	}
	if rev.LockedFieldsJSON == "" {
		rev.LockedFieldsJSON = "[]"
	}
	if rev.IntentTagsJSON == "" {
		rev.IntentTagsJSON = "[]"
	}
	if rev.DiffChipsJSON == "" {
		rev.DiffChipsJSON = "[]"
	}
	rev.TenantID = tenantID
	rev.CreatedAt = now

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		var currentHead string
		err := conn.QueryRowContext(ctx,
			`SELECT head_revision_id FROM assets WHERE tenant_id = ? AND id = ?`,
			tenantID, rev.AssetID,
		).Scan(&currentHead)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if expectedHeadID != "" && currentHead != expectedHeadID {
			return ErrHeadConflict{ExpectedHeadID: expectedHeadID, CurrentHeadID: currentHead}
		}
		if rev.ParentRevisionID == "" {
			rev.ParentRevisionID = currentHead
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO revisions(
				id, tenant_id, asset_id, parent_revision_id, author_type,
				recipe_json, layer_meta_json, locked_fields_json, critic_json,
				summary, intent_tags_json, diff_chips_json, is_branch_conflict, created_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			rev.ID, rev.TenantID, rev.AssetID, rev.ParentRevisionID, rev.AuthorType,
			rev.RecipeJSON, rev.LayerMetaJSON, rev.LockedFieldsJSON, rev.CriticJSON,
			rev.Summary, rev.IntentTagsJSON, rev.DiffChipsJSON, boolToInt(rev.IsBranchConflict), ts(rev.CreatedAt),
		); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx,
			`UPDATE assets SET head_revision_id = ?, updated_at = ? WHERE tenant_id = ? AND id = ?`,
			rev.ID, ts(now), tenantID, rev.AssetID,
		); err != nil {
			return err
		}
		bi.AppliedRevisionID = rev.ID
		_, err = conn.ExecContext(ctx,
			`UPDATE batch_items
			 SET anchor_revision_id = ?, applied_revision_id = ?, delta_ev = ?, delta_cct = ?,
			     deviation_score = ?, is_outlier = ?, preview_key = ?, critic_json = ?, status = ?, updated_at = ?
			 WHERE tenant_id = ? AND batch_id = ? AND asset_id = ?`,
			bi.AnchorRevisionID, bi.AppliedRevisionID, bi.DeltaEV, bi.DeltaCCT,
			bi.DeviationScore, boolToInt(bi.IsOutlier), bi.PreviewKey, bi.CriticJSON, bi.Status, ts(now),
			tenantID, batchID, bi.AssetID,
		)
		return err
	})
	return rev, err
}

func (s *Store) UpdateBatchItemPropagation(ctx context.Context, tenantID, batchID string, it BatchItem) error {
	now := ts(time.Now().UTC())
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`UPDATE batch_items
			 SET anchor_revision_id = ?, applied_revision_id = ?, delta_ev = ?, delta_cct = ?,
			     deviation_score = ?, is_outlier = ?, preview_key = ?, critic_json = ?, status = ?, updated_at = ?
			 WHERE tenant_id = ? AND batch_id = ? AND asset_id = ?`,
			it.AnchorRevisionID, it.AppliedRevisionID, it.DeltaEV, it.DeltaCCT,
			it.DeviationScore, boolToInt(it.IsOutlier), it.PreviewKey, it.CriticJSON, it.Status, now,
			tenantID, batchID, it.AssetID,
		)
		return err
	})
}

// --- Export Jobs ---

func (s *Store) CreateExportJob(ctx context.Context, j ExportJob) (ExportJob, error) {
	now := time.Now().UTC()
	if j.ID == "" {
		j.ID = newID("exp")
	}
	if j.Status == "" {
		j.Status = "pending"
	}
	if j.MetaJSON == "" {
		j.MetaJSON = "{}"
	}
	j.CreatedAt = now
	j.UpdatedAt = now
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO export_jobs(
				id, tenant_id, project_id, batch_id, asset_id, format, status,
				total_items, done_items, output_key, output_filename, bytes, meta_json, error_msg,
				created_at, updated_at
			) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			j.ID, j.TenantID, nullStr(j.ProjectID), nullStr(j.BatchID), nullStr(j.AssetID), j.Format, j.Status,
			j.TotalItems, j.DoneItems, j.OutputKey, j.OutputFilename, j.Bytes, j.MetaJSON, j.ErrorMsg,
			ts(j.CreatedAt), ts(j.UpdatedAt),
		)
		return err
	})
	return j, err
}

func (s *Store) UpdateExportJob(ctx context.Context, j ExportJob) error {
	now := nowISO()
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			`UPDATE export_jobs
			 SET status = ?, done_items = ?, total_items = ?, output_key = ?, output_filename = ?,
			     bytes = ?, meta_json = ?, error_msg = ?, updated_at = ?
			 WHERE tenant_id = ? AND id = ?`,
			j.Status, j.DoneItems, j.TotalItems, j.OutputKey, j.OutputFilename,
			j.Bytes, j.MetaJSON, j.ErrorMsg, now, j.TenantID, j.ID,
		)
		return err
	})
}

func (s *Store) GetExportJob(ctx context.Context, tenantID, jobID string) (ExportJob, error) {
	var j ExportJob
	var projID, batchID, assetID sql.NullString
	var createdAt, updatedAt string
	err := s.readDB.QueryRowContext(ctx,
		`SELECT id, tenant_id, project_id, batch_id, asset_id, format, status,
		        total_items, done_items, output_key, output_filename, bytes, meta_json, error_msg,
		        created_at, updated_at
		 FROM export_jobs WHERE tenant_id = ? AND id = ?`, tenantID, jobID,
	).Scan(
		&j.ID, &j.TenantID, &projID, &batchID, &assetID, &j.Format, &j.Status,
		&j.TotalItems, &j.DoneItems, &j.OutputKey, &j.OutputFilename, &j.Bytes, &j.MetaJSON, &j.ErrorMsg,
		&createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, err
	}
	j.ProjectID = projID.String
	j.BatchID = batchID.String
	j.AssetID = assetID.String
	j.CreatedAt = parseTS(createdAt)
	j.UpdatedAt = parseTS(updatedAt)
	return j, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
