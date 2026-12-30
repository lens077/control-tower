package service

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	v1 "github.com/lens077/control-tower/api/config/v1"
	"github.com/lens077/control-tower/api/config/v1/configv1connect"
	"github.com/lens077/control-tower/services/config/internal/biz"
	"github.com/lens077/control-tower/services/config/internal/data"
	"github.com/lens077/control-tower/services/config/internal/presence"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx/fxtest"
	"go.uber.org/zap"
)

type isolatedWatchRepo struct {
	biz.ConfigRepo
	mu     sync.Mutex
	active bool
	events chan biz.ChangeEvent
}

func (r *isolatedWatchRepo) GetEntry(_ context.Context, ns, env, key string) (*biz.ConfigEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active {
		return nil, biz.ErrKeyNotFound
	}
	return &biz.ConfigEntry{ID: 1, Namespace: ns, Environment: env, Key: key, Version: 2, Format: biz.FormatYAML, Value: "synthetic: 2"}, nil
}
func (r *isolatedWatchRepo) Subscribe(_, _ string, _ []string) (<-chan biz.ChangeEvent, func()) {
	return r.events, func() {}
}
func (r *isolatedWatchRepo) DeleteEntry(_ context.Context, in biz.DeleteParams) (*biz.DeletedEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active = false
	r.events <- biz.ChangeEvent{Namespace: in.Namespace, Environment: in.Environment, Key: in.Key, Deleted: true}
	return &biz.DeletedEntry{ID: 1, DeletionID: "synthetic", Namespace: in.Namespace, Environment: in.Environment, Key: in.Key, Version: 2, DeletedAt: time.Now(), ExpiresAt: time.Now().Add(168 * time.Hour)}, nil
}
func (r *isolatedWatchRepo) RestoreDeletedEntry(_ context.Context, in biz.RecycleTarget, validate func(*biz.ConfigEntry) error) (*biz.ConfigEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := &biz.ConfigEntry{ID: 1, Namespace: in.Namespace, Environment: in.Environment, Key: in.Key, Version: 2, Format: biz.FormatYAML, Value: "synthetic: 2"}
	if err := validate(e); err != nil {
		return nil, err
	}
	r.active = true
	r.events <- biz.ChangeEvent{Namespace: in.Namespace, Environment: in.Environment, Key: in.Key, Version: 2}
	return e, nil
}
func TestIndependentRecycleWatchStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := &isolatedWatchRepo{active: true, events: make(chan biz.ChangeEvent, 8)}
	svc := &ConfigService{uc: biz.NewConfigUseCase(r, r, nil, zap.NewNop()), presence: presence.NewRegistry(), log: zap.NewNop()}
	s := connect.NewServer()
	configv1connect.RegisterConfigServiceHandler(s, svc)
	c := configv1connect.NewConfigServiceClient(connect.NewClient(connectinprocess.New(s)))
	stream, err := c.WatchKeys(ctx, &v1.WatchKeysRequest{Namespace: "synthetic", Environment: "dev", Keys: []string{"x"}})
	require.NoError(t, err)
	defer stream.Close()
	snap, err := stream.Receive()
	require.NoError(t, err)
	require.Equal(t, v1.WatchEventType_WATCH_EVENT_TYPE_SNAPSHOT, snap.Type)
	require.Equal(t, "synthetic: 2", snap.Entry.Value)
	del, err := c.RecycleKey(ctx, &v1.RecycleKeyRequest{Namespace: "synthetic", Environment: "dev", Key: "x", ExpectedEntryId: 1, ExpectedVersion: 2})
	require.NoError(t, err)
	require.NotNil(t, del.Recycled)
	deleted, err := stream.Receive()
	require.NoError(t, err)
	require.Equal(t, v1.WatchEventType_WATCH_EVENT_TYPE_DELETE, deleted.Type)
	require.Empty(t, deleted.Entry.Value)
	_, err = c.GetKey(ctx, &v1.GetKeyRequest{Namespace: "synthetic", Environment: "dev", Key: "x"})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	res, err := c.RestoreDeletedKey(ctx, &v1.RestoreDeletedKeyRequest{Namespace: "synthetic", Environment: "dev", Key: "x", DeletionId: del.Recycled.DeletionId})
	require.NoError(t, err)
	require.Equal(t, int32(2), res.Entry.Version)
	require.Empty(t, res.Entry.Value)
	put, err := stream.Receive()
	require.NoError(t, err)
	require.Equal(t, v1.WatchEventType_WATCH_EVENT_TYPE_PUT, put.Type)
	require.Equal(t, int32(2), put.Entry.Version)
	require.Equal(t, "synthetic: 2", put.Entry.Value)
}

func TestIndependentRecycleWatchStreamPG(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	t.Setenv("CONFIG_RECYCLE_PURGE_ENABLED", "false")
	dsn := os.Getenv("CONFIG_RECYCLE_WATCH_DSN")
	if dsn == "" {
		t.Skip("requires explicit disposable PostgreSQL DSN")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", cfg.ConnConfig.Host)
	require.Equal(t, "recycle_test", cfg.ConnConfig.User)
	require.Equal(t, "postgres", cfg.ConnConfig.Database)
	require.Nil(t, cfg.ConnConfig.TLSConfig)
	// Separate new database on the disposable cluster, so migration/down tests
	// and the browser fixture can share the same cluster without touching each other.
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer admin.Close()
	name := fmt.Sprintf("recycle_watch_%d", time.Now().UnixNano())
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	db := stdlib.OpenDB(*cfg.ConnConfig)
	defer db.Close()
	require.NoError(t, goose.SetDialect("postgres"))
	require.NoError(t, goose.UpContext(ctx, db, "../data/migrations"))
	lc := fxtest.NewLifecycle(t)
	r := data.NewConfigRepo(lc, data.NewData(pool, nil, zap.NewNop()), zap.NewNop())
	// Seed before starting LISTEN, so the stream has no stale fixture PUT event.
	uc := biz.NewConfigUseCase(r, nil, nil, zap.NewNop())
	e, _, err := uc.PutKey(ctx, biz.PutParams{Namespace: "synthetic", Environment: "dev", Key: "x", Format: biz.FormatYAML, Value: "synthetic: 1", Author: "test"})
	require.NoError(t, err)
	e, _, err = uc.PutKey(ctx, biz.PutParams{Namespace: "synthetic", Environment: "dev", Key: "x", Format: biz.FormatYAML, Value: "synthetic: 2", Author: "test"})
	require.NoError(t, err)
	require.Equal(t, int32(2), e.Version)
	watcher := data.NewWatcher(lc, pool, zap.NewNop())
	lc.RequireStart()
	defer lc.RequireStop()
	require.Eventually(t, func() bool {
		ch, stop := watcher.Subscribe("synthetic", "dev", []string{"x"})
		defer stop()
		select {
		case _, ok := <-ch:
			return ok
		default:
			return true
		}
	}, 2*time.Second, 10*time.Millisecond)
	uc = biz.NewConfigUseCase(r, watcher, nil, zap.NewNop())
	svc := &ConfigService{uc: uc, presence: presence.NewRegistry(), log: zap.NewNop()}
	s := connect.NewServer()
	configv1connect.RegisterConfigServiceHandler(s, svc)
	c := configv1connect.NewConfigServiceClient(connect.NewClient(connectinprocess.New(s)))
	stream, err := c.WatchKeys(ctx, &v1.WatchKeysRequest{Namespace: "synthetic", Environment: "dev", Keys: []string{"x"}})
	require.NoError(t, err)
	defer stream.Close()
	snap, err := stream.Receive()
	require.NoError(t, err)
	require.Equal(t, v1.WatchEventType_WATCH_EVENT_TYPE_SNAPSHOT, snap.Type)
	require.Equal(t, "synthetic: 2", snap.Entry.Value)
	del, err := c.RecycleKey(ctx, &v1.RecycleKeyRequest{Namespace: "synthetic", Environment: "dev", Key: "x", ExpectedEntryId: e.ID, ExpectedVersion: 2})
	require.NoError(t, err)
	require.NotNil(t, del.Recycled)
	deleted, err := stream.Receive()
	require.NoError(t, err)
	require.Equal(t, v1.WatchEventType_WATCH_EVENT_TYPE_DELETE, deleted.Type)
	require.Empty(t, deleted.Entry.Value)
	_, err = c.GetKey(ctx, &v1.GetKeyRequest{Namespace: "synthetic", Environment: "dev", Key: "x"})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	res, err := c.RestoreDeletedKey(ctx, &v1.RestoreDeletedKeyRequest{Namespace: "synthetic", Environment: "dev", Key: "x", DeletionId: del.Recycled.DeletionId})
	require.NoError(t, err)
	require.Equal(t, int32(2), res.Entry.Version)
	require.Empty(t, res.Entry.Value)
	put, err := stream.Receive()
	require.NoError(t, err)
	require.Equal(t, v1.WatchEventType_WATCH_EVENT_TYPE_PUT, put.Type)
	require.Equal(t, int32(2), put.Entry.Version)
	require.Equal(t, "synthetic: 2", put.Entry.Value)
}
