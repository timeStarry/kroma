package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"kroma/server/internal/storage"
	"kroma/server/internal/store"
)

type failingDeleteStore struct {
	storage.ObjectStore
	failKey string
}

func (f *failingDeleteStore) Delete(ctx context.Context, tenantID, key string) error {
	if key == f.failKey {
		return errors.New("simulated transient disk busy")
	}
	return f.ObjectStore.Delete(ctx, tenantID, key)
}

func TestSweepExpiredSandboxCandidatesDeletesObjectsFirstAndRetriesOnFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "kroma.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	fs, err := storage.NewLocalFS(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatalf("NewLocalFS: %v", err)
	}

	ten, _ := st.CreateTenant(ctx, store.Tenant{Name: "GC Studio"})
	proj, _ := st.CreateProject(ctx, store.Project{TenantID: ten.ID, Name: "P"})
	ast, rev0, _ := st.CreateAssetWithInitialRevision(ctx, store.Asset{
		TenantID: ten.ID, ProjectID: proj.ID, Filename: "a.jpg",
	}, store.Revision{RecipeJSON: `{"version":2}`})
	run, _ := st.CreateAgentRun(ctx, store.AgentRun{
		TenantID: ten.ID, AssetID: ast.ID, BaseRevisionID: rev0.ID, Mode: "standard", Route: "standard", Status: "committed",
	})

	prevKey := storage.TenantKey(ten.ID, "sandbox", run.ID, "preview.jpg")
	cmpKey := storage.TenantKey(ten.ID, "sandbox", run.ID, "compare.jpg")
	_, _ = fs.PutBytes(ctx, ten.ID, prevKey, []byte("preview"))
	_, _ = fs.PutBytes(ctx, ten.ID, cmpKey, []byte("compare"))

	cand, err := st.CreateSandboxCandidate(ctx, store.SandboxCandidate{
		TenantID: ten.ID, RunID: run.ID, AssetID: ast.ID, Label: "c1",
		RecipeJSON: `{"version":2}`, PreviewKey: prevKey, CompareKey: cmpKey,
		ExpiresAt: time.Now().UTC().Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateSandboxCandidate: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// First sweep fails while deleting compare.jpg -> DB row MUST stay intact for retry!
	flaky := &failingDeleteStore{ObjectStore: fs, failKey: cmpKey}
	swept, removed, failures := sweepExpiredSandboxCandidates(ctx, st, flaky, time.Now().UTC(), logger)
	if swept != 1 || removed != 0 || failures != 1 {
		t.Fatalf("expected swept=1 removed=0 failures=1 on flaky delete, got %d/%d/%d", swept, removed, failures)
	}
	stillThere, _ := st.ListExpiredSandboxCandidates(ctx, time.Now().UTC(), 10)
	if len(stillThere) != 1 || stillThere[0].ID != cand.ID {
		t.Fatalf("expected failed candidate DB row to be retained for retry, got %+v", stillThere)
	}

	// Second sweep after storage recovers -> deletes remaining object (already-deleted preview is nil) & removes DB row!
	swept2, removed2, failures2 := sweepExpiredSandboxCandidates(ctx, st, fs, time.Now().UTC(), logger)
	if swept2 != 1 || removed2 != 1 || failures2 != 0 {
		t.Fatalf("expected swept=1 removed=1 failures=0 on retry, got %d/%d/%d", swept2, removed2, failures2)
	}
	after, _ := st.ListExpiredSandboxCandidates(ctx, time.Now().UTC(), 10)
	if len(after) != 0 {
		t.Fatalf("expected 0 expired candidates after retry, got %d", len(after))
	}
}
