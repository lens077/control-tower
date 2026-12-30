package data

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/lens077/control-tower/services/config/internal/biz"
	"github.com/lens077/control-tower/services/config/internal/data/models"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// This test only accepts an explicit ephemeral database. It refuses preexisting config
// schema or account names; do not point it at a real database, tunnel, or shared dev DB.
func TestRecycleBinIsolatedPostgres(t *testing.T) {
	dsn := os.Getenv("CONFIG_RECYCLE_TEST_DSN")
	if dsn == "" {
		t.Skip("explicit disposable PostgreSQL DSN required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
	require.Equal(t, "recycle_test", cfg.ConnConfig.User)
	require.Equal(t, "postgres", cfg.ConnConfig.Database)
	require.Nil(t, cfg.ConnConfig.TLSConfig)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	var exists bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname = 'config')").Scan(&exists))
	require.False(t, exists, "refusing non-empty database")
	// Rehearse baseline 3 -> 4 with stored synthetic content, not only fresh migration.
	db := stdlib.OpenDB(*cfg.ConnConfig)
	defer db.Close()
	goose.SetBaseFS(migrationsFS)
	require.NoError(t, goose.SetDialect("postgres"))
	require.NoError(t, goose.UpToContext(ctx, db, "migrations", 3))
	var oldID int64
	require.NoError(t, pool.QueryRow(ctx, "INSERT INTO config.entry(namespace,environment,key,value,is_secret,description) VALUES ('atlas','dev','legacy','a: 1',true,'metadata') RETURNING id").Scan(&oldID))
	_, err = pool.Exec(ctx, "INSERT INTO config.revision(entry_id,version,format,value) VALUES ($1,1,'yaml','a: 1')", oldID)
	require.NoError(t, err)
	require.NoError(t, runMigrations(ctx, cfg.ConnConfig, zap.NewNop()))
	repo := &configRepo{db: pool, queries: models.New(pool), log: zap.NewNop()}
	e, err := repo.GetEntry(ctx, "atlas", "dev", "legacy")
	require.NoError(t, err)
	require.Equal(t, oldID, e.ID)
	require.True(t, e.IsSecret)
	// Observe transactional Watch notification payloads independently.
	listener, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer listener.Release()
	_, err = listener.Exec(ctx, "LISTEN "+notifyChannel)
	require.NoError(t, err)
	target := func(x *biz.DeletedEntry) biz.RecycleTarget {
		return biz.RecycleTarget{DeletionID: x.DeletionID, Namespace: x.Namespace, Environment: x.Environment, Key: x.Key}
	}
	soft := func(key string, expected int64, version int32) *biz.DeletedEntry {
		x, err := repo.DeleteEntry(ctx, biz.DeleteParams{Namespace: "atlas", Environment: "dev", Key: key, Actor: "synthetic-admin", ExpectedEntryID: expected, ExpectedVersion: version})
		require.NoError(t, err)
		require.NotNil(t, x)
		return x
	}
	x := soft("legacy", e.ID, e.Version)
	require.Equal(t, 168*time.Hour, x.ExpiresAt.Sub(x.DeletedAt))
	require.Equal(t, "metadata", x.Description)
	require.True(t, x.IsSecret)
	_, err = repo.GetEntry(ctx, "atlas", "dev", "legacy")
	require.ErrorIs(t, err, biz.ErrKeyNotFound)
	_, err = repo.ListRevisions(ctx, "atlas", "dev", "legacy")
	require.ErrorIs(t, err, biz.ErrKeyNotFound)
	entries, err := repo.ListEntries(ctx, "atlas", "dev", "")
	require.NoError(t, err)
	require.Empty(t, entries)
	ns, err := repo.ListNamespaces(ctx)
	require.NoError(t, err)
	require.Empty(t, ns)
	nt, err := listener.Conn().WaitForNotification(ctx)
	require.NoError(t, err)
	require.Contains(t, nt.Payload, `"del":true`)
	items, err := repo.ListDeletedEntries(ctx)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, int32(1), items[0].HistoryCount)
	wrong := target(x)
	wrong.Namespace = "other"
	_, err = repo.RestoreDeletedEntry(ctx, wrong, nil)
	require.ErrorIs(t, err, biz.ErrRecycleNotFound)
	require.ErrorIs(t, repo.PurgeDeletedEntry(ctx, wrong), biz.ErrRecycleNotFound)
	restored, err := repo.RestoreDeletedEntry(ctx, target(x), nil)
	require.NoError(t, err)
	require.Equal(t, oldID, restored.ID)
	require.Equal(t, e.Version, restored.Version)
	require.True(t, restored.IsSecret)
	require.Equal(t, "metadata", restored.Description)
	revs, err := repo.ListRevisions(ctx, "atlas", "dev", "legacy")
	require.NoError(t, err)
	require.Len(t, revs, 1)
	require.Equal(t, oldID, revs[0].EntryID)
	nt, err = listener.Conn().WaitForNotification(ctx)
	require.NoError(t, err)
	require.Contains(t, nt.Payload, `"ver":1`)
	// Generation fencing: old undo/purge cannot act after same original is deleted again.
	x2 := soft("legacy", e.ID, e.Version)
	require.NotEqual(t, x.DeletionID, x2.DeletionID)
	_, err = repo.RestoreDeletedEntry(ctx, target(x), nil)
	require.ErrorIs(t, err, biz.ErrRecycleNotFound)
	require.ErrorIs(t, repo.PurgeDeletedEntry(ctx, target(x)), biz.ErrRecycleNotFound)
	// A recreated active key gets new identity/v1; old restore reports conflict, never overwrites.
	newEntry, _, err := repo.PutEntry(ctx, biz.PutParams{Namespace: "atlas", Environment: "dev", Key: "legacy", Format: biz.FormatYAML, Value: "a: 2", Author: "test"})
	require.NoError(t, err)
	require.NotEqual(t, oldID, newEntry.ID)
	require.Equal(t, int32(1), newEntry.Version)
	_, err = repo.RestoreDeletedEntry(ctx, target(x2), nil)
	require.ErrorIs(t, err, biz.ErrConfigConflict)
	keep, err := repo.GetEntry(ctx, "atlas", "dev", "legacy")
	require.NoError(t, err)
	require.Equal(t, newEntry.ID, keep.ID)
	require.Equal(t, "a: 2", keep.Value)
	_, err = repo.DeleteEntry(ctx, biz.DeleteParams{Namespace: "atlas", Environment: "dev", Key: "legacy", ExpectedEntryID: oldID, Actor: "test"})
	require.ErrorIs(t, err, biz.ErrConfigConflict)
	// Exact DB-clock expiry boundary; adjust only this synthetic tombstone.
	_, err = pool.Exec(ctx, "UPDATE config.entry SET deleted_at=clock_timestamp()-interval '168 hours',expires_at=clock_timestamp() WHERE id=$1", oldID)
	require.NoError(t, err)
	_, err = repo.RestoreDeletedEntry(ctx, target(x2), nil)
	require.ErrorIs(t, err, biz.ErrRecycleNotFound)
	items, err = repo.ListDeletedEntries(ctx)
	require.NoError(t, err)
	require.Empty(t, items)
	n, err := repo.purgeExpiredEntries(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	n, err = repo.purgeExpiredEntries(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	var count int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM config.revision WHERE entry_id=$1", oldID).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM config.revision WHERE entry_id=$1", newEntry.ID).Scan(&count))
	require.Equal(t, 1, count)
	// Two competing restores of one deletion: exactly one wins, original stays active.
	x3 := soft("legacy", newEntry.ID, 1)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); _, e := repo.RestoreDeletedEntry(ctx, target(x3), nil); results <- e }()
	}
	wg.Wait()
	close(results)
	success, missing := 0, 0
	for e := range results {
		if e == nil {
			success++
		} else {
			require.ErrorIs(t, e, biz.ErrRecycleNotFound)
			missing++
		}
	}
	require.Equal(t, 1, success)
	require.Equal(t, 1, missing)
	// A downgrade must not silently resurrect deleted values or discard tombstones.
	x4 := soft("legacy", newEntry.ID, 1)
	require.Error(t, goose.DownContext(ctx, db, "migrations"))
	// Explicit purge only targets the selected tombstone, with FK cascade.
	require.NoError(t, repo.PurgeDeletedEntry(ctx, target(x4)))
	require.ErrorIs(t, repo.PurgeDeletedEntry(ctx, target(x4)), biz.ErrRecycleNotFound)
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM config.revision WHERE entry_id=$1", newEntry.ID).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, goose.DownContext(ctx, db, "migrations"))
	var hasDeletedAt bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM information_schema.columns WHERE table_schema='config' AND table_name='entry' AND column_name='deleted_at')").Scan(&hasDeletedAt))
	require.False(t, hasDeletedAt)
}
