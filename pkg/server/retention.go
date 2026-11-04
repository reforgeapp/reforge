package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/reforgeapp/reforge/pkg/heartbeat"
	"github.com/reforgeapp/reforge/pkg/store"
	"github.com/reforgeapp/reforge/pkg/workflow"
)

const retentionLockID int64 = 718327

func runRetention(ctx context.Context, db *store.Store, workflows *workflow.Service) {
	for ctx.Err() == nil {
		err := pruneRetentionOnce(ctx, db, workflows)
		heartbeat.Beat("retention", time.Hour, err)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "database retention failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

func pruneRetentionOnce(ctx context.Context, db *store.Store, workflows *workflow.Service) error {
	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, retentionLockID).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1)`, retentionLockID)
	}()

	var orgs []string
	err = pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT org_id::text FROM inventory_tenants ORDER BY 1`)
		if err != nil {
			return err
		}
		orgs, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = errors.Join(err, pruneOrgRetention(ctx, db, workflows, org))
	}
	return err
}

func pruneOrgRetention(ctx context.Context, db *store.Store, workflows *workflow.Service, org string) error {
	var err error
	err = errors.Join(err, pruneBatched(ctx, db, org, func(tx pgx.Tx) (int64, error) {
		tag, e := tx.Exec(ctx, `UPDATE model_turns SET result_envelope=NULL WHERE (org_id,id) IN (
			SELECT m.org_id,m.id FROM model_turns m
			JOIN workflow_tasks t ON t.org_id=m.org_id AND t.id=m.task_id
			WHERE m.org_id=$1 AND m.result_envelope IS NOT NULL
			AND t.state IN ('completed','failed','cancelled')
			AND coalesce(m.completed_at,m.created_at)<clock_timestamp()-interval '24 hours'
			LIMIT 500
		)`, org)
		return tag.RowsAffected(), e
	}))
	err = errors.Join(err, pruneBatched(ctx, db, org, func(tx pgx.Tx) (int64, error) {
		tag, e := tx.Exec(ctx, `DELETE FROM merge_gates WHERE (org_id,id) IN (
			SELECT g.org_id,g.id FROM merge_gates g
			WHERE g.org_id=$1 AND g.created_at<clock_timestamp()-interval '7 days'
			AND NOT EXISTS(SELECT 1 FROM merge_operations o WHERE o.org_id=g.org_id AND (o.gate_id=g.id OR o.requested_gate_id=g.id))
			AND NOT EXISTS(SELECT 1 FROM merge_execution_checks c WHERE c.org_id=g.org_id AND c.gate_id=g.id)
			AND NOT EXISTS(SELECT 1 FROM repair_runs r WHERE r.org_id=g.org_id AND r.bot_gate_id=g.id)
			AND NOT EXISTS(SELECT 1 FROM campaign_members cm WHERE cm.org_id=g.org_id AND cm.gate_id=g.id)
			LIMIT 500
		)`, org)
		return tag.RowsAffected(), e
	}))
	err = errors.Join(err, pruneBatched(ctx, db, org, func(tx pgx.Tx) (int64, error) {
		tag, e := tx.Exec(ctx, `DELETE FROM run_logs WHERE (org_id,task_id,seq) IN (
			SELECT l.org_id,l.task_id,l.seq FROM run_logs l
			JOIN workflow_tasks t ON t.org_id=l.org_id AND t.id=l.task_id
			WHERE l.org_id=$1 AND t.state IN ('completed','failed','cancelled')
			AND l.created_at<clock_timestamp()-interval '14 days'
			LIMIT 500
		)`, org)
		return tag.RowsAffected(), e
	}))
	err = errors.Join(err, pruneBatched(ctx, db, org, func(tx pgx.Tx) (int64, error) {
		tag, e := tx.Exec(ctx, `DELETE FROM maintenance_observations WHERE (org_id,id) IN (
			SELECT o.org_id,o.id FROM maintenance_observations o
			WHERE o.org_id=$1 AND o.observed_at<clock_timestamp()-interval '30 days'
			LIMIT 500
		)`, org)
		return tag.RowsAffected(), e
	}))
	if workflows != nil && ctx.Err() == nil {
		var through int64
		if qErr := db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT coalesce(max(id),0) FROM workflow_events WHERE org_id=$1 AND occurred_at<clock_timestamp()-interval '30 days'`, org).Scan(&through)
		}); qErr != nil {
			err = errors.Join(err, qErr)
		} else if through > 0 {
			err = errors.Join(err, workflows.PruneEvents(ctx, org, through))
		}
	}
	return err
}

func pruneBatched(ctx context.Context, db *store.Store, org string, step func(pgx.Tx) (int64, error)) error {
	for ctx.Err() == nil {
		var affected int64
		err := db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
			var e error
			affected, e = step(tx)
			return e
		})
		if err != nil {
			return err
		}
		if affected < 500 {
			return nil
		}
	}
	return ctx.Err()
}
