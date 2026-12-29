package data

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lens077/control-tower/services/config/internal/biz"
	"github.com/lens077/control-tower/services/config/internal/data/models"
	"github.com/stretchr/testify/require"
)

type configTxBeginner struct{ tx pgx.Tx }

func (b configTxBeginner) Begin(context.Context) (pgx.Tx, error) { return b.tx, nil }

type configTestRow struct {
	values []any
	err    error
}

func (r configTestRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for i, v := range r.values {
		reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(v))
	}
	return nil
}

type configTestTx struct {
	pgx.Tx
	existing                       models.ConfigEntry
	writes, notifications, commits int
	queries                        []string
}

func configEntryRow(e models.ConfigEntry) configTestRow {
	return configTestRow{values: []any{e.ID, e.Namespace, e.Environment, e.Key, e.Format, e.Value, e.Version, e.IsSecret, e.Description, e.UpdatedBy, e.CreatedAt, e.UpdatedAt}}
}

func (tx *configTestTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	tx.queries = append(tx.queries, sql)
	switch sql {
	case models.GetEntryForUpdate:
		if tx.existing.ID == 0 {
			return configTestRow{err: pgx.ErrNoRows}
		}
		return configEntryRow(tx.existing)
	case models.UpdateEntry:
		tx.writes++
		e := tx.existing
		e.Value, e.Format, e.Version = args[0].(string), args[1].(string), args[2].(int32)
		e.IsSecret, e.Description, e.UpdatedBy = args[3].(bool), args[4].(string), args[5].(string)
		return configEntryRow(e)
	case models.InsertEntry:
		tx.writes++
		return configEntryRow(models.ConfigEntry{ID: 43, Namespace: args[0].(string), Environment: args[1].(string), Key: args[2].(string), Format: args[3].(string), Value: args[4].(string), Version: 1, IsSecret: args[5].(bool), Description: args[6].(string), UpdatedBy: args[7].(string)})
	case models.InsertRevision:
		tx.writes++
		return configTestRow{values: []any{int64(1), args[0], args[1], args[2], args[3], args[4], args[5], time.Time{}}}
	default:
		tx.writes++
		return configTestRow{err: fmt.Errorf("unexpected write: %s", sql)}
	}
}
func (tx *configTestTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	tx.notifications++
	return pgconn.CommandTag{}, nil
}
func (tx *configTestTx) Commit(context.Context) error   { tx.commits++; return nil }
func (tx *configTestTx) Rollback(context.Context) error { return nil }

func TestPutEntryUnchangedSkipsAllWrites(t *testing.T) {
	existing := models.ConfigEntry{
		ID: 42, Namespace: "product", Environment: "prod", Key: "bootstrap.yaml",
		Format: "yaml", Value: "db_name: ecommerce\n", Version: 3,
		Description: "original", IsSecret: true, UpdatedBy: "original-author",
		CreatedAt: time.Unix(100, 0), UpdatedAt: time.Unix(200, 0),
	}
	tx := &configTestTx{existing: existing}
	repo := &configRepo{db: configTxBeginner{tx: tx}}
	got, unchanged, err := repo.PutEntry(context.Background(), biz.PutParams{
		Namespace: existing.Namespace, Environment: existing.Environment, Key: existing.Key,
		Format: biz.ConfigFormat(existing.Format), Value: existing.Value, Description: existing.Description,
		IsSecret: existing.IsSecret, Comment: "new comment only", Author: "another-author",
	})
	require.NoError(t, err)
	require.True(t, unchanged)
	require.Equal(t, toEntry(existing), got)
	require.Zero(t, tx.writes)
	require.Zero(t, tx.notifications)
	require.Equal(t, 1, tx.commits)
}

func TestPutEntryActualChangesStillCreateRevision(t *testing.T) {
	existing := models.ConfigEntry{
		ID: 42, Namespace: "product", Environment: "prod", Key: "bootstrap.yaml",
		Format: "yaml", Value: "db_name: ecommerce\n", Version: 3,
		Description: "original", IsSecret: true, UpdatedBy: "original-author",
	}
	for _, tc := range []struct {
		name   string
		change func(*biz.PutParams)
	}{
		{"value", func(p *biz.PutParams) { p.Value += "# new content\n" }},
		{"format", func(p *biz.PutParams) { p.Format = biz.FormatPlaintext }},
		{"secret flag", func(p *biz.PutParams) { p.IsSecret = false }},
		{"description", func(p *biz.PutParams) { p.Description = "new description" }},
		{"explicit rollback", func(p *biz.PutParams) { p.ForceRevision = true; p.RollbackEntryID = existing.ID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &configTestTx{existing: existing}
			repo := &configRepo{db: configTxBeginner{tx: tx}}
			in := biz.PutParams{Namespace: existing.Namespace, Environment: existing.Environment, Key: existing.Key, Format: biz.ConfigFormat(existing.Format), Value: existing.Value, Description: existing.Description, IsSecret: existing.IsSecret, Author: "new-author"}
			tc.change(&in)
			entry, unchanged, err := repo.PutEntry(context.Background(), in)
			require.NoError(t, err)
			require.False(t, unchanged)
			require.Equal(t, int32(4), entry.Version)
			require.Equal(t, in.Value, entry.Value)
			require.Equal(t, in.Format, entry.Format)
			require.Equal(t, in.IsSecret, entry.IsSecret)
			require.Equal(t, in.Description, entry.Description)
			require.Equal(t, 2, tx.writes)
			require.Equal(t, 1, tx.notifications)
			require.Equal(t, 1, tx.commits)
		})
	}
}

func TestPutEntryNewEmptyConfigCreatesFirstRevision(t *testing.T) {
	tx := &configTestTx{}
	repo := &configRepo{db: configTxBeginner{tx: tx}}
	entry, unchanged, err := repo.PutEntry(context.Background(), biz.PutParams{Namespace: "test", Environment: "dev", Key: "empty.txt", Format: biz.FormatPlaintext})
	require.NoError(t, err)
	require.False(t, unchanged)
	require.Equal(t, int32(1), entry.Version)
	require.Equal(t, 2, tx.writes)
	require.Equal(t, 1, tx.notifications)
}

// A rollback carries historical value/format, not a request to edit current metadata.
// The transaction's locked row is authoritative even if metadata changed since the revision was read.
func TestPutEntryRollbackPreservesLockedMetadata(t *testing.T) {
	existing := models.ConfigEntry{
		ID: 42, Namespace: "fixture", Environment: "dev", Key: "example.yaml",
		Format: "yaml", Value: "current: true\n", Version: 3,
		Description: "current description", IsSecret: true, UpdatedBy: "original-author",
	}
	tx := &configTestTx{existing: existing}
	repo := &configRepo{db: configTxBeginner{tx: tx}}
	entry, unchanged, err := repo.PutEntry(context.Background(), biz.PutParams{
		Namespace: existing.Namespace, Environment: existing.Environment, Key: existing.Key,
		Format: biz.FormatJSON, Value: "{\"historical\":true}", Comment: "rollback to v1",
		Author: "reviewer", ForceRevision: true, RollbackEntryID: existing.ID,
	})
	require.NoError(t, err)
	require.False(t, unchanged)
	require.Equal(t, int32(4), entry.Version)
	require.Equal(t, biz.FormatJSON, entry.Format)
	require.Equal(t, "{\"historical\":true}", entry.Value)
	require.True(t, entry.IsSecret)
	require.Equal(t, existing.Description, entry.Description)
	require.Equal(t, "reviewer", entry.UpdatedBy)
	require.Contains(t, models.GetEntryForUpdate, "FOR UPDATE")
	require.Equal(t, []string{models.GetEntryForUpdate, models.UpdateEntry, models.InsertRevision}, tx.queries)
	require.Equal(t, 2, tx.writes)
	require.Equal(t, 1, tx.notifications)
	require.Equal(t, 1, tx.commits)
}

func TestPutEntryRollbackMissingTargetDoesNotCreateEntry(t *testing.T) {
	tx := &configTestTx{}
	repo := &configRepo{db: configTxBeginner{tx: tx}}
	_, unchanged, err := repo.PutEntry(context.Background(), biz.PutParams{
		Namespace: "fixture", Environment: "dev", Key: "gone.yaml",
		Format: biz.FormatYAML, Value: "historical: true\n", ForceRevision: true, RollbackEntryID: 42,
	})
	require.ErrorIs(t, err, biz.ErrKeyNotFound)
	require.False(t, unchanged)
	require.Zero(t, tx.writes)
	require.Zero(t, tx.notifications)
	require.Zero(t, tx.commits)
}

func TestPutEntryRollbackRejectsRecreatedTarget(t *testing.T) {
	existing := models.ConfigEntry{
		ID: 43, Namespace: "fixture", Environment: "dev", Key: "example.yaml",
		Format: "yaml", Value: "replacement: true\n", Version: 1,
		Description: "replacement description", IsSecret: true,
	}
	tx := &configTestTx{existing: existing}
	repo := &configRepo{db: configTxBeginner{tx: tx}}
	_, unchanged, err := repo.PutEntry(context.Background(), biz.PutParams{
		Namespace: existing.Namespace, Environment: existing.Environment, Key: existing.Key,
		Format: biz.FormatYAML, Value: "historical: true\n", ForceRevision: true, RollbackEntryID: 42,
	})
	require.ErrorIs(t, err, biz.ErrKeyNotFound)
	require.False(t, unchanged)
	require.Zero(t, tx.writes)
	require.Zero(t, tx.notifications)
	require.Zero(t, tx.commits)
}

func TestPutEntryRollbackPreservesLockedNonSecretMetadata(t *testing.T) {
	existing := models.ConfigEntry{ID: 42, Namespace: "fixture", Environment: "dev", Key: "example.yaml",
		Format: "yaml", Value: "new: true\n", Version: 3, Description: "current explicit metadata", IsSecret: false}
	tx := &configTestTx{existing: existing}
	repo := &configRepo{db: configTxBeginner{tx: tx}}
	entry, _, err := repo.PutEntry(context.Background(), biz.PutParams{
		Namespace: existing.Namespace, Environment: existing.Environment, Key: existing.Key,
		Format: biz.FormatYAML, Value: "old: true\n", ForceRevision: true, RollbackEntryID: existing.ID,
		IsSecret: true, Description: "stale metadata",
	})
	require.NoError(t, err)
	require.False(t, entry.IsSecret)
	require.Equal(t, existing.Description, entry.Description)
}
