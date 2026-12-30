package data

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lens077/control-tower/services/config/internal/biz"
	"github.com/lens077/control-tower/services/config/internal/data/models"
)

// mapActiveConflict restricts error details; PostgreSQL unique index is the final arbiter.
func mapActiveConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "entry_active_key_unique" {
		return biz.ErrConfigConflict
	}
	return err
}

// DeleteEntry retains the original entry/revisions; the deletion UUID fences stale undo/purge actions.
func (r *configRepo) DeleteEntry(ctx context.Context, in biz.DeleteParams) (*biz.DeletedEntry, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := models.New(tx)
	e, err := q.GetEntryForUpdate(ctx, models.GetEntryForUpdateParams{Namespace: in.Namespace, Environment: in.Environment, Key: in.Key})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if (in.ExpectedEntryID != 0 && e.ID != in.ExpectedEntryID) || (in.ExpectedVersion != 0 && e.Version != in.ExpectedVersion) {
		return nil, biz.ErrConfigConflict
	}
	if in.Actor == "" {
		in.Actor = "unknown"
	}
	id := uuid.NewString()
	saved, err := q.SoftDeleteEntry(ctx, models.SoftDeleteEntryParams{ID: e.ID, DeletionID: &id, DeletedBy: in.Actor})
	if err != nil {
		return nil, err
	}
	if err = notify(ctx, tx, changePayload{Namespace: e.Namespace, Environment: e.Environment, Key: e.Key, Deleted: true}); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &biz.DeletedEntry{ID: e.ID, DeletionID: id, Namespace: e.Namespace, Environment: e.Environment, Key: e.Key, Version: e.Version, HistoryCount: e.Version, IsSecret: e.IsSecret, Description: e.Description, DeletedBy: in.Actor, DeletedAt: saved.DeletedAt.Time, ExpiresAt: saved.ExpiresAt.Time}, nil
}
func (r *configRepo) ListDeletedEntries(ctx context.Context) ([]*biz.DeletedEntry, error) {
	rows, err := r.queries.ListDeletedEntries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*biz.DeletedEntry, 0, len(rows))
	for _, e := range rows {
		out = append(out, &biz.DeletedEntry{ID: e.ID, DeletionID: *e.DeletionID, Namespace: e.Namespace, Environment: e.Environment, Key: e.Key, Version: e.Version, HistoryCount: e.HistoryCount, IsSecret: e.IsSecret, Description: e.Description, DeletedBy: e.DeletedBy, DeletedAt: e.DeletedAt.Time, ExpiresAt: e.ExpiresAt.Time, Conflicts: e.Conflicts})
	}
	return out, nil
}

// Restore locks the exact deletion generation. Constraint violation is a conflict, never replacement.
// Validation executes before restoration in the same transaction; a failed validate cannot emit PUT.
func (r *configRepo) RestoreDeletedEntry(ctx context.Context, target biz.RecycleTarget, validate func(*biz.ConfigEntry) error) (*biz.ConfigEntry, error) {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := models.New(tx)
	id := target.DeletionID
	e, err := q.GetDeletedEntryForUpdate(ctx, models.GetDeletedEntryForUpdateParams{DeletionID: &id, Namespace: target.Namespace, Environment: target.Environment, Key: target.Key})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, biz.ErrRecycleNotFound
	}
	if err != nil {
		return nil, err
	}
	if validate != nil {
		if err = validate(toEntry(e)); err != nil {
			return nil, err
		}
	}
	saved, err := q.RestoreDeletedEntry(ctx, models.RestoreDeletedEntryParams{ID: e.ID, DeletionID: &id})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, biz.ErrRecycleNotFound
	}
	if err != nil {
		return nil, mapActiveConflict(err)
	}
	if err = notify(ctx, tx, changePayload{Namespace: saved.Namespace, Environment: saved.Environment, Key: saved.Key, Version: saved.Version}); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return toEntry(saved), nil
}

// Purge targets only one still-deleted generation; no notification because deletion already notified.
func (r *configRepo) PurgeDeletedEntry(ctx context.Context, target biz.RecycleTarget) error {
	id := target.DeletionID
	n, err := r.queries.PurgeDeletedEntry(ctx, models.PurgeDeletedEntryParams{DeletionID: &id, Namespace: target.Namespace, Environment: target.Environment, Key: target.Key})
	if err != nil {
		return err
	}
	if n == 0 {
		return biz.ErrRecycleNotFound
	}
	return nil
}

// purgeExpiredEntries is deliberately bounded; it cannot touch active or newly restored rows.
func (r *configRepo) purgeExpiredEntries(ctx context.Context) (int64, error) {
	return r.queries.PurgeExpiredEntries(ctx)
}

// Opt-in worker: explicitly disabled by default. DB time is authoritative; physical cleanup
// is not enabled in production automatically by this change.
func (r *configRepo) runPurge(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		n, err := r.purgeExpiredEntries(bounded)
		cancel()
		if err != nil && ctx.Err() == nil {
			r.log.Warn(fmt.Sprintf("recycle purge failed: %T", err))
		}
		if n > 0 {
			r.log.Info(fmt.Sprintf("recycle purge removed %d expired entries", n))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
