package autopilot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/reforgeapp/reforge/pkg/heartbeat"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/reforgeapp/reforge/pkg/auth"
	"github.com/reforgeapp/reforge/pkg/budget"
	"github.com/reforgeapp/reforge/pkg/connections"
	"github.com/reforgeapp/reforge/pkg/delivery"
	"github.com/reforgeapp/reforge/pkg/deployment"
	"github.com/reforgeapp/reforge/pkg/domain"
	"github.com/reforgeapp/reforge/pkg/forge"
	"github.com/reforgeapp/reforge/pkg/gitops"
	"github.com/reforgeapp/reforge/pkg/inventory"
	"github.com/reforgeapp/reforge/pkg/maintenance/discovery"
	"github.com/reforgeapp/reforge/pkg/maintenance/recipes"
	"github.com/reforgeapp/reforge/pkg/maintenance/repair"
	"github.com/reforgeapp/reforge/pkg/mergecontrol"
	"github.com/reforgeapp/reforge/pkg/policy"
	"github.com/reforgeapp/reforge/pkg/store"
	"github.com/reforgeapp/reforge/pkg/workflow"
)

const (
	escalateAfter   = 4
	maxRuns         = 6
	maxRebases      = 3
	rebaseExhausted = "Branch updates did not clear this pull request; repairing it directly"
	turnCost        = "(coalesce((r.config->>'input_micro_usd_per_million')::numeric,0)*0.04+coalesce((r.config->>'output_micro_usd_per_million')::numeric,0)*0.001+coalesce((r.config->>'request_micro_usd')::numeric,0))"
)

const active = `('queued','reproducing','planning','repairing','validating','publishing','reconciling','cancelling')`
const handoffCapped = `((SELECT count(*) FROM repair_runs rr JOIN workflow_tasks t ON t.org_id=rr.org_id AND t.id=rr.task_id WHERE rr.org_id=f.org_id AND rr.finding_id=f.id AND rr.state='handoff' AND t.state='failed' AND t.created_at>clock_timestamp()-interval '24 hours' AND rr.context#>>'{plan,target_sha}'=f.evidence->>'target_sha' AND coalesce(rr.report->>'reason','') !~ '^(Model call failed|Target environment unavailable|Paused:)')>=2 AND NOT EXISTS(SELECT 1 FROM autopilot_attempts tc WHERE tc.org_id=f.org_id AND tc.finding_id=f.id AND tc.finding_version=f.version AND tc.reason='` + toolsChanged + `'))`
const toolsChanged = "Repair tools or settings changed; one bounded attempt is available"
const modelFailureCooldown = `NOT coalesce((SELECT m.state='failed' AND m.created_at>clock_timestamp()-CASE WHEN m.failure IN ('billing','billing_uncertain') THEN interval '15 minutes' ELSE interval '10 minutes' END FROM model_turns m JOIN budget_reservations b ON b.org_id=m.org_id AND b.id=m.reservation_id WHERE m.org_id=c.org_id AND b.record->>'connection_id'=c.id::text AND m.created_at>clock_timestamp()-interval '15 minutes' AND (m.state='complete' OR m.state='failed' AND m.failure NOT IN ('orphaned','uncertain')) ORDER BY m.created_at DESC LIMIT 1),false)`
const modelFailureCooldownKind = `coalesce((SELECT CASE WHEN m.state='failed' AND m.created_at>clock_timestamp()-CASE WHEN m.failure IN ('billing','billing_uncertain') THEN interval '15 minutes' ELSE interval '10 minutes' END THEN CASE WHEN m.failure IN ('billing','billing_uncertain') THEN 'billing' ELSE 'provider' END ELSE '' END FROM model_turns m JOIN budget_reservations b ON b.org_id=m.org_id AND b.id=m.reservation_id WHERE m.org_id=c.org_id AND b.record->>'connection_id'=c.id::text AND m.created_at>clock_timestamp()-interval '15 minutes' AND (m.state='complete' OR m.state='failed' AND m.failure NOT IN ('orphaned','uncertain')) ORDER BY m.created_at DESC LIMIT 1),'')`

type Settings struct {
	Enabled   bool       `json:"enabled"`
	Status    string     `json:"status"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	Active    int        `json:"active"`
	Queued    int        `json:"queued"`
	Skipped   int        `json:"skipped"`
	Blocked   int        `json:"blocked"`
	Awaiting  int        `json:"awaiting"`
	Version   int64      `json:"version"`
}

type Service struct {
	db          *store.Store
	auth        *auth.Service
	repairs     *repair.Service
	merges      *mergecontrol.Service
	budgets     *budget.Service
	policies    *policy.Service
	Scan        func(context.Context, auth.Session, string, string, string) error
	Tasks       *workflow.Service
	Deployments *deployment.Service
	Promotions  *gitops.Service
	Delivery    *delivery.Service
	Notify      func(context.Context, string) error
	Connections *connections.Service
}

func New(db *store.Store, identity *auth.Service, repairs *repair.Service, merges *mergecontrol.Service, budgets *budget.Service, policies *policy.Service) *Service {
	return &Service{db: db, auth: identity, repairs: repairs, merges: merges, budgets: budgets, policies: policies}
}

func read(ctx context.Context, tx pgx.Tx, org string) (Settings, error) {
	var out Settings
	err := tx.QueryRow(ctx, `SELECT enabled,status,checked_at,version FROM autopilot_settings WHERE org_id=$1`, org).Scan(&out.Enabled, &out.Status, &out.CheckedAt, &out.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{}, nil
	}
	if err != nil {
		return out, err
	}
	err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE t.state IN `+active+`),count(*) FILTER (WHERE a.outcome='queued'),count(*) FILTER (WHERE a.outcome='skipped'),count(*) FILTER (WHERE a.outcome='blocked'),count(*) FILTER (WHERE a.merge_reason LIKE 'Awaiting human%') FROM autopilot_attempts a LEFT JOIN workflow_tasks t ON t.org_id=a.org_id AND t.id=a.task_id WHERE a.org_id=$1`, org).Scan(&out.Active, &out.Queued, &out.Skipped, &out.Blocked, &out.Awaiting)
	return out, err
}

func (s *Service) Get(ctx context.Context, session auth.Session, org string) (Settings, error) {
	var out Settings
	err := s.auth.WithActor(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		var err error
		out, err = read(ctx, tx, org)
		return err
	})
	return out, err
}

func (s *Service) Put(ctx context.Context, session auth.Session, org string, enabled bool, expected int64, request string) (Settings, error) {
	var out Settings
	err := s.auth.WithMutation(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		if a.Role != domain.Owner || !a.AllRepositories {
			return auth.ErrForbidden
		}
		current, err := read(ctx, tx, org)
		if err != nil {
			return err
		}
		if current.Version != expected {
			return auth.ErrConflict
		}
		if _, err = tx.Exec(ctx, `INSERT INTO autopilot_settings(org_id,enabled,enabled_by,status,version) VALUES($1,$2,$3,'',1) ON CONFLICT(org_id) DO UPDATE SET enabled=EXCLUDED.enabled,enabled_by=EXCLUDED.enabled_by,status='',checked_at=NULL,version=autopilot_settings.version+1`, org, enabled, a.UserID); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]bool{"enabled": enabled})
		if _, err = tx.Exec(ctx, `INSERT INTO audit_events(id,org_id,actor_id,action,object_id,request_id,data) VALUES($1,$2,$3,'autopilot.changed',$4,$5,$6)`, domain.NewID(), org, a.UserID, org, request, data); err != nil {
			return err
		}
		out, err = read(ctx, tx, org)
		return err
	})
	return out, err
}

func (s *Service) Request(ctx context.Context, session auth.Session, org, repo, request string) error {
	if !auth.ValidID(repo) {
		return auth.ErrInvalid
	}
	err := s.auth.WithMutation(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		if !auth.CanReadRepository(a, repo) || a.Role != domain.Owner && a.Role != domain.Admin && a.Role != domain.Maintainer {
			return auth.ErrForbidden
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repositories WHERE org_id=$1 AND id=$2 AND accessible AND NOT archived)`, org, repo).Scan(&exists); err != nil || !exists {
			return errors.Join(err, auth.ErrForbidden)
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM inventory_repository_state WHERE org_id=$1 AND repository_id=$2)`, org, repo).Scan(&exists); err != nil {
			return err
		}
		if exists {
			if err := inventory.RequestRefreshTx(ctx, tx, org, repo); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO autopilot_requests(org_id,repository_id,requested_by) VALUES($1,$2,$3) ON CONFLICT(org_id,repository_id) DO UPDATE SET requested_by=EXCLUDED.requested_by,requested_at=clock_timestamp()`, org, repo, a.UserID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO autopilot_settings(org_id) VALUES($1) ON CONFLICT DO NOTHING`, org); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE autopilot_attempts a SET retry_after=clock_timestamp(),outcome='retry',blocker_kind='',updated_at=clock_timestamp() FROM maintenance_findings f WHERE a.org_id=$1 AND f.org_id=a.org_id AND f.id=a.finding_id AND f.version=a.finding_version AND f.repository_id=$2 AND a.runs<a.max_runs AND a.blocker_kind<>'exhausted' AND a.outcome IN ('retry','blocked') AND NOT EXISTS(SELECT 1 FROM workflow_tasks t WHERE t.org_id=a.org_id AND t.id=a.task_id AND t.state IN `+active+`)`, org, repo); err != nil {
			return err
		}
		data, _ := json.Marshal(map[string]string{"repository_id": repo})
		_, err := tx.Exec(ctx, `INSERT INTO audit_events(id,org_id,actor_id,action,object_id,request_id,data) VALUES($1,$2,$3,'autopilot.run_requested',$4,$5,$6)`, domain.NewID(), org, a.UserID, repo, request, data)
		return err
	})
	if err == nil && s.Scan != nil {
		if scanErr := s.Scan(ctx, session, org, repo, request); scanErr != nil {
			slog.WarnContext(ctx, "autopilot run scan not started", "org_id", org, "repository_id", repo, "error", scanErr)
		}
	}
	return err
}

func (s *Service) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		var orgs []string
		err := pgx.BeginFunc(ctx, s.db.Pool, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT org_id::text FROM autopilot_settings WHERE enabled UNION SELECT org_id::text FROM autopilot_requests ORDER BY 1`)
			if err != nil {
				return err
			}
			orgs, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "autopilot listing failed", "error", err)
		}
		for _, org := range orgs {
			step, cancel := context.WithTimeout(ctx, 8*time.Minute)
			if e := s.Step(step, org); e != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "autopilot step failed", "org_id", org, "error", e)
				err = errors.Join(err, e)
			}
			cancel()
		}
		heartbeat.Beat("autopilot", 10*time.Minute, err)
		timer := time.NewTimer(20 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

type candidate struct {
	runLimit                                                                    int
	finding, repository, name, previous, category, ecosystem, requestGeneration string
	version                                                                     int64
	runs                                                                        int
}

func repairIdempotencyKey(c candidate, digest string) string {
	return "autopilot/" + c.finding + "/" + strconv.FormatInt(c.version, 10) + "/" + digest[:16] + "/" + strconv.Itoa(c.runs+1) + "/" + c.requestGeneration
}

const environmentFailing = `SELECT coalesce(count(*)=3 AND bool_and(data->>'reason' ~* '(sandbox unavailable|resource limit|execution boundary|could not be verified|could not be read|runner operation timed out|target environment unavailable)') AND max(occurred_at)>clock_timestamp()-interval '15 minutes',false) FROM (SELECT data,occurred_at FROM workflow_events WHERE org_id=$1 AND type IN ('task.failed','task.completed') AND occurred_at>clock_timestamp()-interval '2 hours' ORDER BY id DESC LIMIT 3) recent`

func (s *Service) capability() string {
	var images map[string]string
	if s.repairs != nil {
		images = s.repairs.Recipes()
	}
	body, _ := json.Marshal([]any{recipes.CurrentVersion, images})
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:8])
}

func (s *Service) status(ctx context.Context, org, message string) error {
	return s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE autopilot_settings SET status=$2,checked_at=clock_timestamp() WHERE org_id=$1`, org, message)
		return err
	})
}

func (s *Service) record(ctx context.Context, org string, c candidate, task, outcome, reason string, retry time.Duration, kinds ...string) error {
	kind := ""
	if outcome == "blocked" {
		kind = "unsupported"
	}
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	return s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		fingerprint, err := s.fingerprintTx(ctx, tx, org, c.finding, c.version)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO autopilot_attempts(org_id,finding_id,finding_version,task_id,outcome,reason,retry_after,runs,capability,blocker_kind) VALUES($1,$2,$3,nullif($4,'')::uuid,$5,$6,CASE WHEN $7::bigint>0 THEN clock_timestamp()+make_interval(secs=>$7::bigint) END,CASE WHEN $5='queued' THEN 1 ELSE 0 END,$8,$9) ON CONFLICT(org_id,finding_id,finding_version) DO UPDATE SET task_id=coalesce(EXCLUDED.task_id,autopilot_attempts.task_id),outcome=EXCLUDED.outcome,reason=EXCLUDED.reason,retry_after=EXCLUDED.retry_after,runs=autopilot_attempts.runs+CASE WHEN EXCLUDED.task_id IS DISTINCT FROM autopilot_attempts.task_id THEN EXCLUDED.runs ELSE 0 END,capability=EXCLUDED.capability,blocker_kind=EXCLUDED.blocker_kind,updated_at=clock_timestamp()`, org, c.finding, c.version, task, outcome, reason, int64(retry.Seconds()), fingerprint, kind)
		return err
	})
}

func (s *Service) recordRebase(ctx context.Context, org string, c candidate, outcome, reason string, retry time.Duration) error {
	return s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		fingerprint, err := s.fingerprintTx(ctx, tx, org, c.finding, c.version)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO autopilot_attempts(org_id,finding_id,finding_version,outcome,reason,retry_after,runs,capability) VALUES($1,$2,$3,$4,$5,clock_timestamp()+make_interval(secs=>$6::bigint),1,$7) ON CONFLICT(org_id,finding_id,finding_version) DO UPDATE SET outcome=EXCLUDED.outcome,reason=EXCLUDED.reason,retry_after=EXCLUDED.retry_after,runs=autopilot_attempts.runs+1,capability=EXCLUDED.capability,updated_at=clock_timestamp()`, org, c.finding, c.version, outcome, reason, int64(retry.Seconds()), fingerprint)
		return err
	})
}

type scope struct {
	enabled      bool
	portfolio    bool
	requested    []string
	repositories []string
}

func (s *Service) session(ctx context.Context, org string) (auth.Session, scope, error) {
	var user string
	var sc scope
	var repos []string
	err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT enabled,coalesce(enabled_by::text,'') FROM autopilot_settings WHERE org_id=$1`, org).Scan(&sc.portfolio, &user)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !sc.portfolio {
			if err = tx.QueryRow(ctx, `SELECT requested_by::text FROM autopilot_requests WHERE org_id=$1 AND (continuous OR requested_at>clock_timestamp()-interval '1 day') ORDER BY served_at,requested_at DESC LIMIT 1`, org).Scan(&user); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT repository_id::text FROM autopilot_requests WHERE org_id=$1 AND (continuous OR requested_at>clock_timestamp()-interval '1 day') AND ($2 OR requested_by=$3::uuid) ORDER BY repository_id`, org, sc.portfolio, user)
		if err != nil {
			return err
		}
		if sc.requested, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		if !sc.portfolio {
			repos = sc.requested
			if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM autopilot_requests WHERE org_id=$1 AND requested_by=$2 AND continuous)`, org, user).Scan(&sc.enabled); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE autopilot_requests SET served_at=clock_timestamp() WHERE org_id=$1 AND requested_by=$2`, org, user)
			return err
		}
		rows, err = tx.Query(ctx, `SELECT id::text FROM repositories WHERE org_id=$1 AND accessible AND NOT archived ORDER BY id LIMIT 2000`, org)
		if err != nil {
			return err
		}
		repos, err = pgx.CollectRows(rows, pgx.RowTo[string])
		sc.enabled = true
		return err
	})
	if err != nil {
		return auth.Session{}, sc, err
	}
	sc.repositories = repos
	session, err := s.automationSession(org, user, repos)
	return session, sc, err
}

func (s *Service) automationSession(org, user string, repos []string) (auth.Session, error) {
	return auth.NewAutomationSession(org, user, org, repos, func(ctx context.Context, tx pgx.Tx) error {
		var allowed bool
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM unnest($3::uuid[]) wanted(id) WHERE NOT (EXISTS(SELECT 1 FROM autopilot_settings WHERE org_id=$1 AND enabled AND enabled_by=$2) OR EXISTS(SELECT 1 FROM autopilot_requests WHERE org_id=$1 AND requested_by=$2 AND repository_id=wanted.id AND (continuous OR requested_at>clock_timestamp()-interval '1 day'))))`, org, user, repos).Scan(&allowed); err != nil || !allowed {
			return auth.ErrForbidden
		}
		return nil
	})
}

func releaseTerminalRepairsTx(ctx context.Context, tx pgx.Tx, org string) error {
	if _, err := tx.Exec(ctx, `UPDATE repair_runs rr SET native_change=jsonb_set(rr.native_change,'{state}',to_jsonb(coalesce((SELECT 'merged'::text FROM merge_operations o WHERE o.org_id=rr.org_id AND o.repository_id=rr.repository_id AND o.change_id=rr.native_change->>'id' AND o.state='merged' LIMIT 1),(SELECT c.snapshot->>'state' FROM inventory_changes c WHERE c.org_id=rr.org_id AND c.repository_id=rr.repository_id AND c.snapshot->>'id'=rr.native_change->>'id' AND c.snapshot->>'state' IN ('closed','merged') LIMIT 1)))),version=rr.version+1,updated_at=clock_timestamp() WHERE rr.org_id=$1 AND rr.state='published' AND rr.native_change IS NOT NULL AND coalesce(rr.native_change->>'state','open')='open' AND (EXISTS(SELECT 1 FROM merge_operations o WHERE o.org_id=rr.org_id AND o.repository_id=rr.repository_id AND o.change_id=rr.native_change->>'id' AND o.state='merged') OR EXISTS(SELECT 1 FROM inventory_changes c WHERE c.org_id=rr.org_id AND c.repository_id=rr.repository_id AND c.snapshot->>'id'=rr.native_change->>'id' AND c.snapshot->>'state' IN ('closed','merged')))`, org); err != nil {
		return err
	}
	if err := verifyMergesTx(ctx, tx, org); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE maintenance_findings f SET state='resolved',reason='Verified fix merged',version=f.version+1 FROM repair_runs rr WHERE rr.org_id=f.org_id AND rr.finding_id=f.id AND f.org_id=$1 AND f.source IN ('repository_review','user_report') AND f.state='open' AND rr.native_change->>'state'='merged' AND rr.report->>'state'='validated' AND rr.post_merge_state<>'regressed' AND (
	 rr.finding_digest=f.evidence_digest OR (
	 nullif(f.evidence->>'head_sha','') IS NOT NULL AND f.evidence->>'head_sha'=rr.context#>>'{finding,evidence,head_sha}'
	 AND f.evidence->>'connection_id'=rr.context#>>'{finding,evidence,connection_id}'
	 AND CASE f.source
	 WHEN 'repository_review' THEN jsonb_typeof(f.evidence->'review')='object' AND ((f.evidence->'review')-'needs_recheck')=((rr.context#>'{finding,evidence,review}')-'needs_recheck')
	 WHEN 'user_report' THEN jsonb_typeof(f.evidence->'report')='object' AND f.evidence->'report'=(rr.context#>'{finding,evidence,report}')
	 ELSE false END
	 ))`, org); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE maintenance_repairs m SET active=false FROM repair_runs rr WHERE rr.org_id=m.org_id AND rr.task_id=m.task_id AND m.org_id=$1 AND m.active AND rr.native_change IS NOT NULL AND (rr.native_change->>'state' IN ('closed','merged') OR EXISTS(SELECT 1 FROM inventory_changes c WHERE c.org_id=rr.org_id AND c.repository_id=rr.repository_id AND c.snapshot->>'id'=rr.native_change->>'id' AND c.snapshot->>'state' IN ('closed','merged')) OR EXISTS(SELECT 1 FROM merge_operations o WHERE o.org_id=rr.org_id AND o.repository_id=rr.repository_id AND o.change_id=rr.native_change->>'id' AND o.state='merged'))`, org)
	return err
}

func verifyMergesTx(ctx context.Context, tx pgx.Tx, org string) error {
	if _, err := tx.Exec(ctx, `UPDATE repair_runs SET post_merge_state='pending',post_merge_since=clock_timestamp() WHERE org_id=$1 AND post_merge_state='' AND native_change->>'state'='merged'`, org); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `WITH regressed AS (UPDATE repair_runs rr SET post_merge_state='regressed' WHERE rr.org_id=$1 AND rr.post_merge_state='pending' AND EXISTS(SELECT 1 FROM maintenance_findings f WHERE f.org_id=rr.org_id AND f.repository_id=rr.repository_id AND f.source='native_ci' AND f.state='open' AND f.first_seen>rr.post_merge_since) RETURNING rr.finding_id) UPDATE maintenance_findings f SET state='open',reason='Regressed after its fix merged: default branch CI failed',version=f.version+1 FROM regressed WHERE f.org_id=$1 AND f.id=regressed.finding_id AND f.source IN ('repository_review','forge_issue','user_report') AND f.state<>'open'`, org); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE repair_runs rr SET post_merge_state='verified' WHERE rr.org_id=$1 AND rr.post_merge_state='pending' AND EXISTS(SELECT 1 FROM maintenance_scans s WHERE s.org_id=rr.org_id AND s.repository_id=rr.repository_id AND s.state='complete' AND s.observed_at>rr.post_merge_since+interval '30 minutes')`, org)
	return err
}

func (s *Service) Step(ctx context.Context, org string) error {
	if s.Notify != nil {
		defer func() {
			if e := s.Notify(context.WithoutCancel(ctx), org); e != nil {
				slog.WarnContext(ctx, "alert delivery failed", "org_id", org, "error", e)
			}
		}()
	}
	session, sc, err := s.session(ctx, org)
	if err != nil {
		return s.status(ctx, org, "Import a repository to start")
	}
	if err = s.reverify(ctx, session, org); err != nil {
		slog.WarnContext(ctx, "autopilot connection reverify failed", "org_id", org, "error", err)
	}
	if sc.enabled {
		if err = s.closeReplaced(ctx, session, org); err != nil {
			slog.WarnContext(ctx, "autopilot could not close replaced fixes", "org_id", org, "error", err)
		}
		if err = s.repairs.CloseObsolete(ctx, session, org); err != nil {
			slog.WarnContext(ctx, "autopilot could not close obsolete fixes", "org_id", org, "error", err)
		}
		if err = s.merge(ctx, session, org); err != nil {
			return err
		}
		if err = s.unblock(ctx, session, org); err != nil {
			slog.WarnContext(ctx, "autopilot unblock failed", "org_id", org, "error", err)
		}
		if err = s.rebase(ctx, org, session); err != nil {
			slog.WarnContext(ctx, "autopilot rebase failed", "org_id", org, "error", err)
		}
		if err = s.mergeBot(ctx, session, org); err != nil {
			slog.WarnContext(ctx, "autopilot bot merge failed", "org_id", org, "error", err)
		}
	}
	if sc.enabled {
		if err = s.deliver(ctx, session, org); err != nil {
			slog.WarnContext(ctx, "autopilot delivery failed", "org_id", org, "error", err)
		}
		if err = s.promote(ctx, session, org); err != nil {
			slog.WarnContext(ctx, "autopilot promotion failed", "org_id", org, "error", err)
		}
	}
	if err = s.observeDeployments(ctx, session, org); err != nil {
		slog.WarnContext(ctx, "autopilot deployment observation failed", "org_id", org, "error", err)
	}
	if err = s.reconcile(ctx, session, org); err != nil {
		slog.WarnContext(ctx, "autopilot reconcile failed", "org_id", org, "error", err)
	}
	if err = s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		if err := releaseTerminalRepairsTx(ctx, tx, org); err != nil {
			return err
		}
		if err := s.updatePlatformFailuresTx(ctx, tx, org); err != nil {
			return err
		}
		if err := s.updateRepairFailuresTx(ctx, tx, org); err != nil {
			return err
		}
		if err := s.releaseChangedAttemptsTx(ctx, tx, org); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE autopilot_attempts a SET outcome='blocked',blocker_kind='exhausted',reason='No verified fix yet; waiting for new evidence or repair tools',updated_at=clock_timestamp() FROM workflow_tasks t WHERE t.org_id=a.org_id AND t.id=a.task_id AND a.org_id=$1 AND a.outcome='queued' AND t.state IN ('failed','cancelled','completed') AND NOT EXISTS(SELECT 1 FROM repair_runs rr WHERE rr.org_id=a.org_id AND rr.task_id=a.task_id AND rr.native_change IS NOT NULL) AND a.runs>=a.max_runs`, org)
		return err
	}); err != nil {
		return err
	}
	filter := sc.repositories
	var busy, recovering, working, unhealthy bool
	var model, route, headroom, blocked string
	var next *candidate
	err = s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM autopilot_attempts a JOIN workflow_tasks t ON t.org_id=a.org_id AND t.id=a.task_id WHERE a.org_id=$1 AND t.state IN `+active+`)>=coalesce((SELECT (caps->>'concurrency')::bigint FROM budget_limits WHERE org_id=$1 AND scope_kind='organisation'),2),EXISTS(SELECT 1 FROM workflow_tasks WHERE org_id=$1 AND state='reconciling'),EXISTS(SELECT 1 FROM workflow_jobs WHERE org_id=$1 AND state='running' AND lease_expires_at>clock_timestamp())`, org).Scan(&busy, &recovering, &working); err != nil || busy {
			return err
		}
		if err := tx.QueryRow(ctx, environmentFailing, org).Scan(&unhealthy); err != nil || unhealthy {
			return err
		}
		var err error
		model, route, headroom, err = s.pickModel(ctx, tx, org, false, "")
		if err != nil {
			return err
		}
		switch err := s.budgets.ModelHeadroomTx(ctx, tx, org, model); {
		case errors.Is(err, budget.ErrUnknown):
			headroom = "Set a spend limit in Usage → Budgets"
			return nil
		case errors.Is(err, budget.ErrRevoked):
			headroom = "Budget is paused"
			return nil
		case errors.Is(err, budget.ErrCapacity):
			headroom = "Budget used up for this period"
			return nil
		case err != nil:
			return err
		}
		if model == "" {
			return nil
		}
		var c candidate
		err = tx.QueryRow(ctx, `SELECT f.id::text,f.version,f.repository_id::text,r.name,coalesce((SELECT a.task_id::text FROM autopilot_attempts a WHERE a.org_id=f.org_id AND a.finding_id=f.id AND a.finding_version=f.version),''),coalesce((SELECT a.runs FROM autopilot_attempts a WHERE a.org_id=f.org_id AND a.finding_id=f.id AND a.finding_version=f.version),0),coalesce((SELECT a.max_runs FROM autopilot_attempts a WHERE a.org_id=f.org_id AND a.finding_id=f.id AND a.finding_version=f.version),$4::integer),f.category,coalesce(f.evidence->'dependencies'->0->>'ecosystem',''),coalesce((SELECT to_char(q.requested_at AT TIME ZONE 'UTC','YYYYMMDDHH24MISSUS') FROM autopilot_requests q WHERE q.org_id=f.org_id AND q.repository_id=f.repository_id),'') FROM maintenance_findings f JOIN repositories r ON r.org_id=f.org_id AND r.id=f.repository_id WHERE f.org_id=$1 AND f.state='open' AND f.last_seen>clock_timestamp()-interval '1 hour' AND coalesce((f.evidence->>'complete')::boolean,false) AND (jsonb_array_length(coalesce(f.evidence->'blockers','[]'))=0 OR f.evidence->'blockers'=jsonb_build_array('`+discovery.WaitingForRebase+`'::text) AND EXISTS(SELECT 1 FROM autopilot_attempts x WHERE x.org_id=f.org_id AND x.finding_id=f.id AND x.finding_version=f.version AND x.reason='`+rebaseExhausted+`')) AND r.accessible AND NOT r.archived AND NOT r.paused AND NOT `+handoffCapped+` AND NOT EXISTS(SELECT 1 FROM autopilot_attempts a LEFT JOIN workflow_tasks t ON t.org_id=a.org_id AND t.id=a.task_id WHERE a.org_id=f.org_id AND a.finding_id=f.id AND a.finding_version=f.version AND NOT (a.runs<a.max_runs AND (a.outcome='retry' AND a.retry_after<=clock_timestamp() OR a.outcome='blocked' AND a.blocker_kind='platform' AND a.retry_after<=clock_timestamp() OR a.outcome='queued' AND t.state IN ('failed','cancelled') AND a.updated_at<clock_timestamp()-interval '10 minutes' AND NOT EXISTS(SELECT 1 FROM repair_runs rr WHERE rr.org_id=a.org_id AND rr.task_id=a.task_id AND rr.report->>'reason' LIKE 'Skipped:%' AND rr.updated_at>clock_timestamp()-interval '6 hours') OR a.outcome='queued' AND t.state='completed' AND EXISTS(SELECT 1 FROM maintenance_repairs m WHERE m.org_id=a.org_id AND m.task_id=a.task_id AND NOT m.active)))) AND NOT EXISTS(SELECT 1 FROM maintenance_repairs m WHERE m.org_id=f.org_id AND m.finding_id=f.id AND m.evidence_digest=f.evidence_digest AND m.supersession IS NOT NULL) AND NOT EXISTS(SELECT 1 FROM maintenance_repairs m JOIN workflow_tasks t ON t.org_id=m.org_id AND t.id=m.task_id WHERE m.org_id=f.org_id AND m.finding_id=f.id AND m.active AND t.state NOT IN ('failed','cancelled') AND NOT (m.evidence_digest<>f.evidence_digest AND EXISTS(SELECT 1 FROM repair_runs fr WHERE fr.org_id=m.org_id AND fr.task_id=m.task_id AND fr.state='published' AND fr.branch<>'' AND fr.branch=fr.context->>'follow_up_branch' AND fr.candidate_sha=f.evidence->>'head_sha'))) AND ($2::text[] IS NULL OR f.repository_id::text=ANY($2)) ORDER BY f.repository_id::text=ANY($3) DESC,f.source='user_report' DESC,f.category='missing_validation' DESC,f.source='native_ci' DESC,coalesce(f.evidence->>'ownership','')='reforge' DESC,coalesce((SELECT max(a2.updated_at) FROM autopilot_attempts a2 JOIN maintenance_findings f2 ON f2.org_id=a2.org_id AND f2.id=a2.finding_id WHERE a2.org_id=f.org_id AND f2.repository_id=f.repository_id),'-infinity'),f.first_seen,f.id LIMIT 1`, org, filter, sc.requested, maxRuns).Scan(&c.finding, &c.version, &c.repository, &c.name, &c.previous, &c.runs, &c.runLimit, &c.category, &c.ecosystem, &c.requestGeneration)
		if errors.Is(err, pgx.ErrNoRows) {
			var count, stale, incomplete, held, waiting int
			err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE blocked),coalesce(min(reason) FILTER (WHERE blocked),''),count(*) FILTER (WHERE NOT blocked AND stale),count(*) FILTER (WHERE NOT blocked AND NOT stale AND incomplete),count(*) FILTER (WHERE NOT blocked AND held),count(*) FILTER (WHERE NOT blocked AND NOT stale AND NOT incomplete AND NOT held) FROM (SELECT jsonb_array_length(coalesce(f.evidence->'blockers','[]'))>0 OR a.outcome='blocked' OR `+handoffCapped+` AS blocked,coalesce(f.evidence->'blockers'->>0,CASE WHEN `+handoffCapped+` THEN 'No fix after two attempts on this commit; retrying within a day' END,a.reason) AS reason,f.last_seen<=clock_timestamp()-interval '1 hour' AS stale,NOT coalesce((f.evidence->>'complete')::boolean,false) AS incomplete,NOT r.accessible OR r.archived OR r.paused AS held FROM maintenance_findings f JOIN repositories r ON r.org_id=f.org_id AND r.id=f.repository_id LEFT JOIN autopilot_attempts a ON a.org_id=f.org_id AND a.finding_id=f.id AND a.finding_version=f.version WHERE f.org_id=$1 AND f.state='open') open`, org).Scan(&count, &blocked, &stale, &incomplete, &held, &waiting)
			parts := []string{}
			if count > 0 {
				parts = append(parts, strconv.Itoa(count)+" blocked: "+blocked)
			}
			for _, part := range []struct {
				n     int
				label string
			}{{stale, "waiting for a fresh scan"}, {incomplete, "with incomplete evidence"}, {held, "in paused, archived or inaccessible repositories"}, {waiting, "cooling down between attempts or in progress"}} {
				if part.n > 0 {
					parts = append(parts, strconv.Itoa(part.n)+" "+part.label)
				}
			}
			blocked = strings.Join(parts, "; ")
			return err
		}
		if err == nil {
			next = &c
		}
		if next != nil && c.runs >= escalateAfter {
			previousModel := ""
			if c.previous != "" {
				err = tx.QueryRow(ctx, `SELECT coalesce(model_connection_id::text,'') FROM workflow_tasks WHERE org_id=$1 AND id=$2`, org, c.previous).Scan(&previousModel)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			model, route, headroom, err = s.pickModel(ctx, tx, org, true, previousModel)
		}
		return err
	})
	if err != nil {
		return err
	}
	switch {
	case busy && recovering:
		return s.status(ctx, org, "Checking interrupted work before continuing")
	case busy && !working:
		return s.status(ctx, org, "Maintenance work is queued")
	case busy:
		return s.status(ctx, org, "Fixing a finding")
	case unhealthy:
		return s.status(ctx, org, "Workspaces could not run checks; trying again shortly")
	case headroom != "":
		return s.status(ctx, org, headroom)
	case model == "":
		return s.status(ctx, org, "Add an AI model with pricing")
	case next == nil:
		message := "No findings to fix"
		if blocked != "" {
			message = blocked
		}
		return errors.Join(s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM autopilot_requests q WHERE q.org_id=$1 AND NOT q.continuous AND q.repository_id::text=ANY($2) AND EXISTS(SELECT 1 FROM maintenance_scans s WHERE s.org_id=q.org_id AND s.repository_id=q.repository_id AND s.state='complete' AND s.observed_at>q.requested_at) AND NOT EXISTS(SELECT 1 FROM workflow_tasks t WHERE t.org_id=q.org_id AND t.repository_id=q.repository_id AND t.state IN `+active+`) AND NOT EXISTS(SELECT 1 FROM autopilot_attempts a JOIN maintenance_findings f ON f.org_id=a.org_id AND f.id=a.finding_id AND f.version=a.finding_version LEFT JOIN workflow_tasks t ON t.org_id=a.org_id AND t.id=a.task_id WHERE a.org_id=q.org_id AND f.repository_id=q.repository_id AND f.state='open' AND (a.outcome='retry' OR a.outcome='queued' AND t.state IN ('failed','cancelled') AND a.runs<a.max_runs))`, org, sc.requested)
			return err
		}), s.status(ctx, org, message))
	}
	return s.queue(ctx, session, org, *next, model, route)
}

func (s *Service) pickModel(ctx context.Context, tx pgx.Tx, org string, largest bool, avoid string) (string, string, string, error) {
	order := "(" + turnCost + "+1)*(1+(SELECT count(*) FROM workflow_tasks t WHERE t.org_id=c.org_id AND t.model_connection_id=c.id AND t.state IN " + active + "))"
	if largest {
		order = turnCost + " DESC"
	}
	rows, err := tx.Query(ctx, `SELECT c.id::text,r.name FROM connections c JOIN budget_routes r ON r.org_id=c.org_id AND r.connection_id=c.id AND r.model=c.settings->>'model' WHERE c.org_id=$1 AND c.kind IN ('model','agent') AND c.state='healthy' AND `+budget.AutomaticConnectionSQL("c", "r")+` AND `+modelFailureCooldown+` ORDER BY `+order+`,c.created_at,r.name`, org)
	if err != nil {
		return "", "", "", err
	}
	candidates, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Connection, Route string }])
	if err != nil {
		return "", "", "", err
	}
	var fallback struct{ Connection, Route string }
	for _, c := range candidates {
		switch err := s.budgets.ConnectionHeadroomTx(ctx, tx, org, c.Connection); {
		case err == nil:
			if c.Connection != avoid {
				return c.Connection, c.Route, "", nil
			}
			if fallback.Connection == "" {
				fallback = c
			}
		case !errors.Is(err, budget.ErrCapacity) && !errors.Is(err, budget.ErrRevoked):
			return "", "", "", err
		}
	}
	if fallback.Connection != "" {
		return fallback.Connection, fallback.Route, "", nil
	}
	if len(candidates) > 0 {
		return "", "", "Model connection budgets used up", nil
	}
	var configured int
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM connections c JOIN budget_routes r ON r.org_id=c.org_id AND r.connection_id=c.id AND r.model=c.settings->>'model' WHERE c.org_id=$1 AND c.kind IN ('model','agent') AND r.config->>'mode'='priced'`, org).Scan(&configured); err != nil {
		return "", "", "", err
	}
	if configured > 0 {
		return "", "", "Waiting for a model connection: all are degraded or cooling down after failed calls", nil
	}
	return "", "", "", nil
}

func (s *Service) queue(ctx context.Context, session auth.Session, org string, c candidate, model, route string) error {
	var pool string
	var resolved policy.Resolved
	err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT p.id::text FROM runner_pools p JOIN runner_pool_repositories rp ON rp.org_id=p.org_id AND rp.pool_id=p.id WHERE p.org_id=$1 AND rp.repository_id=$2 AND p.state='active' ORDER BY `+repair.PoolOrder+` LIMIT 1`, org, c.repository).Scan(&pool)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		resolved, err = s.policies.ResolveTx(ctx, tx, org, c.repository)
		return err
	})
	if err != nil {
		return err
	}
	if resolved.Hash == "" || len(resolved.Problems) > 0 || resolved.Paused || slices.Contains(resolved.Policy.Deny, policy.Repair) {
		return errors.Join(s.record(ctx, org, c, "", "retry", "Mode does not allow fixes", 10*time.Minute), s.status(ctx, org, "Set Mode to Propose fixes or higher"))
	}
	if pool == "" {
		return errors.Join(s.record(ctx, org, c, "", "retry", "No active runner pool includes "+c.name, 10*time.Minute, "restore_runner"), s.status(ctx, org, "No runner for "+c.name))
	}
	if resolved.Policy.Defaults.Model != "" {
		err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT c.id::text,r.name FROM connections c JOIN budget_routes r ON r.org_id=c.org_id AND r.connection_id=c.id AND r.model=c.settings->>'model' WHERE c.org_id=$1 AND c.kind IN ('model','agent') AND c.state='healthy' AND c.settings->>'model'=$2 AND r.name=$3 AND ($4='' OR c.id::text=$4) AND `+budget.AutomaticConnectionSQL("c", "r")+` AND `+modelFailureCooldown+` ORDER BY c.created_at LIMIT 1`, org, resolved.Policy.Defaults.Model, resolved.Policy.Defaults.Route, resolved.Policy.Defaults.ConnectionID).Scan(&model, &route)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			var cooldownKind string
			if cooldownErr := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT `+modelFailureCooldownKind+` FROM connections c JOIN budget_routes r ON r.org_id=c.org_id AND r.connection_id=c.id AND r.model=c.settings->>'model' WHERE c.org_id=$1 AND c.kind IN ('model','agent') AND c.state='healthy' AND c.settings->>'model'=$2 AND r.name=$3 AND ($4='' OR c.id::text=$4) AND `+budget.AutomaticConnectionSQL("c", "r")+` LIMIT 1`, org, resolved.Policy.Defaults.Model, resolved.Policy.Defaults.Route, resolved.Policy.Defaults.ConnectionID).Scan(&cooldownKind)
			}); cooldownErr != nil && !errors.Is(cooldownErr, pgx.ErrNoRows) {
				return cooldownErr
			}
			if cooldownKind != "" {
				wait, reason, status := 10*time.Minute, "Waiting for model provider recovery; retry scheduled", "Waiting for model provider recovery; retries automatically"
				if cooldownKind == "billing" {
					wait, reason, status = 15*time.Minute, "Waiting for model provider allowance; retry scheduled", "Waiting for model provider allowance; retries automatically"
				}
				return errors.Join(s.record(ctx, org, c, "", "retry", reason, wait, "platform"), s.status(ctx, org, status))
			}
			return s.record(ctx, org, c, "", "retry", "Approved model unavailable; reconnect it or choose a new default", 10*time.Minute, "reconnect")
		}
		if err != nil {
			return err
		}
	}
	if change, err := s.mergeWaiting(ctx, org, c.repository); err != nil {
		return err
	} else if change != "" {
		return s.record(ctx, org, c, "", "retry", "Waiting for pull request #"+change+" to merge", 2*time.Minute)
	}
	if slices.Equal(recipes.ForFinding(c.category, c.ecosystem), []string{"bootstrap"}) {
		var open string
		if err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT coalesce(max(rr.native_change->>'id'),'') FROM repair_runs rr WHERE rr.org_id=$1 AND rr.repository_id=$2 AND rr.finding_id<>$3 AND rr.state='published' AND rr.context#>>'{plan,recipe,name}'='bootstrap' AND coalesce(rr.native_change->>'state','open')='open'`, org, c.repository, c.finding).Scan(&open)
		}); err != nil {
			return err
		}
		if open != "" {
			return s.record(ctx, org, c, "", "retry", "Waiting for open validation pull request #"+open, time.Hour)
		}
	}
	if c.category == "deploy_failure" {
		reason, err := s.rollback(ctx, session, org, c)
		if err != nil || reason == "" {
			return err
		}
		slog.InfoContext(ctx, "autopilot rollback unavailable; fixing forward", "org_id", org, "finding_id", c.finding, "reason", reason)
	}
	for _, recipe := range recipes.ForFinding(c.category, c.ecosystem) {
		in := repair.Input{FindingID: c.finding, FindingVersion: c.version, Recipe: recipe, ModelConnectionID: model, ModelRoute: route, RunnerPoolID: pool, Owner: true}
		preview, err := s.repairs.Preview(ctx, session, org, in)
		if errors.Is(err, recipes.ErrUnsupported) {
			continue
		}
		if err != nil {
			wait, message := 15*time.Minute, "Could not prepare a fix for "+c.name
			if errors.Is(err, discovery.ErrStale) || errors.Is(err, inventory.ErrStale) {
				wait, message = time.Minute, "Waiting for fresh data from "+c.name
			}
			kind := ""
			if errors.Is(err, budget.ErrRevoked) || errors.Is(err, budget.ErrCapacity) || errors.Is(err, budget.ErrUnknown) {
				kind = "raise_limit"
			}
			return errors.Join(s.record(ctx, org, c, "", "retry", err.Error(), wait, kind), s.status(ctx, org, message))
		}
		if len(preview.Blockers) > 0 {
			closable := []error{repair.ErrDuplicateFix, repair.ErrFollowUpsExhausted, repair.ErrOrphanFix}
			if i := slices.IndexFunc(closable, func(e error) bool { return e.Error() == preview.Blockers[0] }); i >= 0 {
				if err = s.repairs.CloseFix(ctx, session, org, preview.Context.Finding, closable[i]); err != nil {
					var p *domain.ProviderError
					if errors.As(err, &p) && p.Kind == "conflict" {
						return s.record(ctx, org, c, "", "blocked", "Pull request was opened by another GitHub account or an earlier installation; close it on the forge", 0)
					}
					return errors.Join(s.record(ctx, org, c, "", "retry", err.Error(), 15*time.Minute), s.status(ctx, org, "Could not close a fix on "+c.name))
				}
				return s.record(ctx, org, c, "", "skipped", "Closed: "+preview.Blockers[0], 0)
			}
			return s.record(ctx, org, c, "", "blocked", preview.Blockers[0], 0)
		}
		in.PlanDigest = preview.Context.Plan.Digest
		in.IdempotencyKey = repairIdempotencyKey(c, preview.Context.Plan.Digest)
		run, err := s.repairs.Enqueue(ctx, session, org, in, "autopilot")
		if err != nil {
			return errors.Join(s.record(ctx, org, c, "", "retry", err.Error(), 15*time.Minute), s.status(ctx, org, "Could not queue a fix for "+c.name))
		}
		return errors.Join(s.record(ctx, org, c, run.Task.ID, "queued", "", 0), s.status(ctx, org, "Fixing a finding in "+c.name))
	}
	return s.record(ctx, org, c, "", "blocked", "No supported recipe for this repository", 0)
}

func (s *Service) reconcile(ctx context.Context, session auth.Session, org string) error {
	var tasks []string
	err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT t.id::text FROM workflow_tasks t JOIN repair_runs rr ON rr.org_id=t.org_id AND rr.task_id=t.id WHERE t.org_id=$1 AND ($2::uuid[] IS NULL OR t.repository_id=ANY($2)) AND (t.state='reconciling' OR t.state IN ('failed','cancelled') AND (EXISTS(SELECT 1 FROM model_turns m WHERE m.org_id=t.org_id AND m.task_id=t.id AND m.state IN ('unknown','dispatched')) OR EXISTS(SELECT 1 FROM maintenance_repairs r WHERE r.org_id=t.org_id AND r.task_id=t.id AND r.active))) ORDER BY t.created_at,t.id`, org, session.AutomationRepositories())
		if err != nil {
			return err
		}
		tasks, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	for _, task := range tasks {
		run, e := s.repairs.Get(ctx, session, org, task)
		if e == nil {
			_, e = s.repairs.Reconcile(ctx, session, org, task, run.Version, "autopilot")
		}
		if e != nil {
			err = errors.Join(err, e)
		}
	}
	return err
}

func (s *Service) unblock(ctx context.Context, session auth.Session, org string) error {
	if s.Tasks == nil {
		return nil
	}
	type blockedTask struct {
		id          string
		version     int64
		attempts    int
		reconciling bool
		paused      bool
	}
	var tasks []blockedTask
	err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT t.id::text,t.version,(SELECT count(*) FROM workflow_attempts w WHERE w.org_id=t.org_id AND w.task_id=t.id),t.state='reconciling' FROM workflow_tasks t WHERE t.org_id=$1 AND ($2::uuid[] IS NULL OR t.repository_id=ANY($2)) AND t.state IN ('blocked','reconciling') ORDER BY t.created_at LIMIT 10`, org, session.AutomationRepositories())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t blockedTask
			if err = rows.Scan(&t.id, &t.version, &t.attempts, &t.reconciling); err != nil {
				return err
			}
			tasks = append(tasks, t)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		rows.Close()
		for i := range tasks {
			if tasks[i].paused, err = s.Tasks.PausedTx(ctx, tx, org, tasks[i].id); err != nil {
				return err
			}
		}
		return nil
	})
	for _, t := range tasks {
		if t.paused {
			continue
		}
		if t.reconciling {
			run, e := s.repairs.Get(ctx, session, org, t.id)
			if e == nil {
				_, e = s.repairs.Reconcile(ctx, session, org, t.id, run.Version, "autopilot")
			}
			if e == nil {
				run, e = s.repairs.Get(ctx, session, org, t.id)
			}
			if e != nil {
				err = errors.Join(err, e)
				continue
			}
			t.version = run.Task.Version
		}
		if t.attempts < 3 {
			_, e := s.Tasks.Resume(ctx, session, org, t.id, t.version, "autopilot")
			if !errors.Is(e, workflow.ErrPolicy) {
				err = errors.Join(err, e)
				continue
			}
		}
		if _, e := s.Tasks.Cancel(ctx, session, org, t.id, t.version, "autopilot"); e != nil {
			err = errors.Join(err, e)
		}
	}
	return err
}

type rebaseCandidate struct {
	finding discovery.Finding
	runs    int
}

func loadRebaseCandidates(ctx context.Context, tx pgx.Tx, org string, repositories ...[]string) ([]rebaseCandidate, error) {
	rows, err := tx.Query(ctx, `SELECT f.id::text,f.version,f.repository_id::text,f.evidence,coalesce(a.runs,0) FROM maintenance_findings f JOIN repositories r ON r.org_id=f.org_id AND r.id=f.repository_id LEFT JOIN autopilot_attempts a ON a.org_id=f.org_id AND a.finding_id=f.id AND a.finding_version=f.version WHERE f.org_id=$1 AND ($3::uuid[] IS NULL OR f.repository_id=ANY($3)) AND f.state='open' AND f.last_seen>clock_timestamp()-interval '1 hour' AND f.evidence->>'bot'='dependabot' AND f.evidence->'blockers' ? $2 AND r.accessible AND NOT r.archived AND NOT r.paused AND (a.finding_id IS NULL OR a.outcome IN ('retry','rebase') AND (a.retry_after IS NULL OR a.retry_after<=clock_timestamp()) AND a.reason<>'`+rebaseExhausted+`') AND NOT EXISTS(SELECT 1 FROM autopilot_attempts pending JOIN maintenance_findings active ON active.org_id=pending.org_id AND active.id=pending.finding_id AND active.version=pending.finding_version WHERE pending.org_id=f.org_id AND active.repository_id=f.repository_id AND active.id<>f.id AND active.state='open' AND pending.outcome IN ('retry','rebase') AND pending.retry_after>clock_timestamp()) ORDER BY coalesce(a.retry_after,'-infinity'::timestamptz),f.first_seen,f.id LIMIT 1`, org, discovery.WaitingForRebase, firstScope(repositories))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	waiting := []rebaseCandidate{}
	for rows.Next() {
		var entry rebaseCandidate
		var raw []byte
		if err = rows.Scan(&entry.finding.ID, &entry.finding.Version, &entry.finding.RepositoryID, &raw, &entry.runs); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &entry.finding.Evidence); err != nil {
			return nil, err
		}
		waiting = append(waiting, entry)
	}
	return waiting, rows.Err()
}

func (s *Service) rebase(ctx context.Context, org string, sessions ...auth.Session) error {
	var waiting []rebaseCandidate
	err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		var err error
		var repositories []string
		if len(sessions) > 0 {
			a, e := s.auth.ActorTx(ctx, tx, sessions[0], org)
			if e != nil {
				return e
			}
			if !a.AllRepositories {
				repositories = a.RepositoryIDs
			}
		}
		waiting, err = loadRebaseCandidates(ctx, tx, org, repositories)
		return err
	})
	if err != nil {
		return err
	}
	for _, entry := range waiting {
		f := entry.finding
		c := candidate{finding: f.ID, version: f.Version}
		if entry.runs >= maxRebases {
			err = errors.Join(err, s.record(ctx, org, c, "", "retry", rebaseExhausted, time.Second))
			continue
		}
		if f.Evidence.Change == nil {
			continue
		}
		refresh := func() error { return s.repairs.RefreshBotChange(ctx, org, f.Evidence.ConnectionID, *f.Evidence.Change) }
		if len(sessions) > 0 {
			refresh = func() error {
				return s.auth.WithActor(ctx, sessions[0], org, func(tx pgx.Tx, a domain.Actor) error {
					if !auth.CanReadRepository(a, f.RepositoryID) {
						return auth.ErrForbidden
					}
					resolved, err := s.policies.ResolveTx(ctx, tx, org, f.RepositoryID)
					if err != nil {
						return err
					}
					if resolved.Paused || len(resolved.Problems) > 0 || slices.Contains(resolved.Policy.Deny, policy.Repair) {
						return workflow.ErrPolicy
					}
					return s.repairs.RefreshBotChange(ctx, org, f.Evidence.ConnectionID, *f.Evidence.Change)
				})
			}
		}
		if e := refresh(); e != nil {
			err = errors.Join(err, e, s.recordRebase(ctx, org, c, "retry", "Branch update: "+e.Error(), 15*time.Minute))
			continue
		}
		err = errors.Join(err, s.recordRebase(ctx, org, c, "rebase", "Branch update: requested", 15*time.Minute))
	}
	return err
}

func (s *Service) merge(ctx context.Context, session auth.Session, org string) error {
	var finding, repo, change, task, head, proof string
	var adopted bool
	var version int64
	var resolved policy.Resolved
	err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		candidate, err := selectMergeCandidate(ctx, tx, org, session.AutomationRepositories())
		finding, version, repo, change, task, head, adopted, proof = candidate.finding, candidate.version, candidate.repository, candidate.change, candidate.task, candidate.head, candidate.adopted, candidate.proof
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = refreshRepairProofTx(ctx, tx, org, task); err != nil {
			return err
		}
		resolved, err = s.policies.ResolveTx(ctx, tx, org, repo)
		return err
	})
	if err != nil || change == "" {
		return err
	}
	later := func(reason string, after time.Duration, human ...bool) error {
		needsHuman := len(human) > 0 && human[0]
		return s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
			if adopted {
				_, err := tx.Exec(ctx, `INSERT INTO autopilot_bot_merges(org_id,repository_id,change_id,head_sha,reason,merge_after,needs_human) VALUES($1,$2,$3,$4,'Adopted existing Reforge repair: '||$5,clock_timestamp()+make_interval(secs=>$6::bigint),$7) ON CONFLICT(org_id,repository_id,change_id) DO UPDATE SET head_sha=EXCLUDED.head_sha,reason=EXCLUDED.reason,merge_after=EXCLUDED.merge_after,needs_human=EXCLUDED.needs_human,updated_at=clock_timestamp()`, org, repo, change, head, reason, int64(after.Seconds()), needsHuman)
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE autopilot_attempts SET merge_reason=$4,merge_needs_human=$6,merge_after=clock_timestamp()+make_interval(secs=>$5::bigint),updated_at=clock_timestamp() WHERE org_id=$1 AND finding_id=$2 AND finding_version=$3`, org, finding, version, reason, int64(after.Seconds()), needsHuman)
			return err
		})
	}
	if slices.Contains(resolved.Policy.Deny, policy.Merge) {
		return later("Mode does not allow merging", 10*time.Minute)
	}
	if slices.Contains(resolved.Policy.ReviewProofs, proof) {
		return later("Awaiting human review: policy requires review for "+proof+" proof", 30*time.Minute, true)
	}
	if waiting, err := s.repairs.RefreshFix(ctx, session, org, task); err != nil {
		if errors.Is(err, repair.ErrBranchConflict) {
			return later("Repair branch conflicts; waiting for owner repair", 30*time.Minute)
		}
		return later("Branch refresh: "+err.Error(), 5*time.Minute)
	} else if waiting {
		return later("Waiting for repair branch refresh and fresh CI", 2*time.Minute)
	}
	if reason, err := s.repairs.CISuperset(ctx, org, task); err != nil || reason != "" {
		if err != nil {
			reason = err.Error()
		}
		return later(reason, 5*time.Minute)
	}
	if reason, err := s.repairs.RevalidateFix(ctx, session, org, task); err != nil {
		return later("Repair recheck: "+err.Error(), 5*time.Minute)
	} else if reason != "" {
		return later(reason, time.Minute)
	}
	gate, err := s.merges.Inspect(ctx, session, org, repo, change, "merge", "autopilot")
	if err == nil && !slices.Contains(gate.Snapshot.Rules.AllowedMergeMethods, "merge") && len(gate.Snapshot.Rules.AllowedMergeMethods) > 0 {
		gate, err = s.merges.Inspect(ctx, session, org, repo, change, gate.Snapshot.Rules.AllowedMergeMethods[0], "autopilot")
	}
	if err != nil {
		return later(err.Error(), 5*time.Minute)
	}
	if gate.Decision.Outcome != "allow" {
		reason := "Waiting for merge checks"
		if len(gate.Decision.Blockers) > 0 {
			reason = gate.Decision.Blockers[0]
		}
		if human := humanMergeReason(gate.Decision.Blockers); human != "" {
			return later(human, 5*time.Minute, true)
		}
		return later(reason, 5*time.Minute)
	}
	waiting, err := s.ownerRepairPinsTarget(ctx, org, repo, gate.Snapshot.Change.TargetBranch)
	if err != nil {
		return err
	}
	if waiting {
		return later(pinnedByOwner, time.Minute)
	}
	if _, err = s.merges.Request(ctx, session, org, gate.ID, domain.StableID("autopilot-merge", finding, change, gate.ID), "autopilot"); err != nil {
		return later(err.Error(), 5*time.Minute)
	}
	return later("Merge requested", 24*time.Hour)
}

func humanMergeReason(blockers []string) string {
	for _, blocker := range blockers {
		switch {
		case strings.Contains(blocker, "execution_authority"):
			return "Awaiting human merge: branch protection needs approvals or bypass Reforge does not have"
		case strings.Contains(blocker, "native_reviews"):
			return "Awaiting human merge: required reviews are missing"
		case strings.Contains(blocker, "merge_authority"):
			return "Awaiting human merge: this repository keeps merge authority with people"
		}
	}
	return ""
}

type mergeCandidate struct {
	finding, repository, change, task, head, proof string
	version                                        int64
	adopted                                        bool
}

func selectMergeCandidate(ctx context.Context, tx pgx.Tx, org string, repositories ...[]string) (mergeCandidate, error) {
	var candidate mergeCandidate
	err := tx.QueryRow(ctx, `SELECT rr.finding_id::text,rr.finding_version,rr.repository_id::text,rr.native_change->>'id',rr.task_id::text,coalesce(rr.native_change->>'head_sha',''),a.task_id IS NULL,coalesce(nullif(rr.context#>>'{plan,recipe,min_proof}',''),'tests') FROM repair_runs rr JOIN repositories r ON r.org_id=rr.org_id AND r.id=rr.repository_id LEFT JOIN autopilot_attempts a ON a.org_id=rr.org_id AND a.finding_id=rr.finding_id AND a.finding_version=rr.finding_version AND a.task_id=rr.task_id LEFT JOIN autopilot_bot_merges d ON d.org_id=rr.org_id AND d.repository_id=rr.repository_id AND d.change_id=rr.native_change->>'id' WHERE rr.org_id=$1 AND ($2::uuid[] IS NULL OR rr.repository_id=ANY($2)) AND rr.state='published' AND coalesce(rr.native_change->>'state','open')='open' AND r.accessible AND NOT r.archived AND NOT r.paused AND (CASE WHEN a.task_id IS NOT NULL THEN a.merge_after ELSE d.merge_after END IS NULL OR CASE WHEN a.task_id IS NOT NULL THEN a.merge_after ELSE d.merge_after END<=clock_timestamp() OR CASE WHEN a.task_id IS NOT NULL THEN a.merge_needs_human ELSE d.needs_human END AND CASE WHEN a.task_id IS NOT NULL THEN a.updated_at ELSE d.updated_at END<=clock_timestamp()-interval '5 minutes') AND NOT EXISTS(SELECT 1 FROM merge_operations m WHERE m.org_id=rr.org_id AND m.repository_id=rr.repository_id AND m.change_id=rr.native_change->>'id' AND m.state<>'blocked') AND NOT EXISTS(SELECT 1 FROM maintenance_repairs m WHERE m.org_id=rr.org_id AND m.task_id=rr.task_id AND m.supersession IS NOT NULL) ORDER BY coalesce(a.updated_at,d.updated_at,rr.created_at),rr.created_at,rr.task_id LIMIT 1`, org, firstScope(repositories)).Scan(&candidate.finding, &candidate.version, &candidate.repository, &candidate.change, &candidate.task, &candidate.head, &candidate.adopted, &candidate.proof)
	return candidate, err
}

func (s *Service) mergeBot(ctx context.Context, session auth.Session, org string) error {
	var repo, change, head, bot string
	var resolved policy.Resolved
	err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT c.repository_id::text,c.snapshot->>'id',c.snapshot->>'head_sha',b->>'kind' FROM inventory_changes c LEFT JOIN maintenance_configs m ON m.org_id=c.org_id AND m.repository_id=c.repository_id CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN coalesce(jsonb_array_length(m.trusted_bots),0)>0 THEN m.trusted_bots WHEN c.snapshot->>'author_type'='Bot' AND c.snapshot->>'author_login' IN ('dependabot[bot]','renovate[bot]') THEN '[{"kind":"dependabot","actor_id":"49699333"},{"kind":"renovate","actor_id":"29139614"}]'::jsonb ELSE '[]'::jsonb END) b JOIN repositories r ON r.org_id=c.org_id AND r.id=c.repository_id LEFT JOIN autopilot_bot_merges d ON d.org_id=c.org_id AND d.repository_id=c.repository_id AND d.change_id=c.snapshot->>'id' WHERE c.org_id=$1 AND ($2::uuid[] IS NULL OR c.repository_id=ANY($2)) AND c.snapshot->>'state'='open' AND b->>'actor_id'=c.snapshot->>'author_id' AND r.accessible AND NOT r.archived AND NOT r.paused AND NOT coalesce(d.head_sha=c.snapshot->>'head_sha' AND d.merge_after>clock_timestamp() AND NOT (d.needs_human AND d.updated_at<=clock_timestamp()-interval '5 minutes'),false) AND NOT EXISTS(SELECT 1 FROM merge_operations o WHERE o.org_id=c.org_id AND o.repository_id=c.repository_id AND o.change_id=c.snapshot->>'id' AND o.state<>'blocked') AND NOT EXISTS(SELECT 1 FROM maintenance_findings f WHERE f.org_id=c.org_id AND f.repository_id=c.repository_id AND f.source='forge_change' AND f.source_id=c.snapshot->>'id' AND f.state='open') ORDER BY d.updated_at NULLS FIRST,c.native_id LIMIT 1`, org, session.AutomationRepositories()).Scan(&repo, &change, &head, &bot)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		resolved, err = s.policies.ResolveTx(ctx, tx, org, repo)
		return err
	})
	if err != nil || change == "" {
		return err
	}
	later := func(reason string, after time.Duration, human ...bool) error {
		needsHuman := len(human) > 0 && human[0]
		return s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO autopilot_bot_merges(org_id,repository_id,change_id,head_sha,reason,merge_after,needs_human) VALUES($1,$2,$3,$4,$5,clock_timestamp()+make_interval(secs=>$6::bigint),$7) ON CONFLICT(org_id,repository_id,change_id) DO UPDATE SET head_sha=EXCLUDED.head_sha,reason=EXCLUDED.reason,merge_after=EXCLUDED.merge_after,needs_human=EXCLUDED.needs_human,updated_at=clock_timestamp()`, org, repo, change, head, reason, int64(after.Seconds()), needsHuman)
			return err
		})
	}
	if slices.Contains(resolved.Policy.Deny, policy.Merge) {
		return later("Mode does not allow merging", 10*time.Minute)
	}
	gate, err := s.merges.Inspect(ctx, session, org, repo, change, "merge", "autopilot")
	if err == nil && !slices.Contains(gate.Snapshot.Rules.AllowedMergeMethods, "merge") && len(gate.Snapshot.Rules.AllowedMergeMethods) > 0 {
		gate, err = s.merges.Inspect(ctx, session, org, repo, change, gate.Snapshot.Rules.AllowedMergeMethods[0], "autopilot")
	}
	if err != nil {
		return later(err.Error(), 10*time.Minute)
	}
	if gate.Decision.Outcome == "allow" {
		waiting, err := s.ownerRepairPinsTarget(ctx, org, repo, gate.Snapshot.Change.TargetBranch)
		if err != nil {
			return err
		}
		if waiting {
			return later(pinnedByOwner, time.Minute)
		}
		if _, err = s.merges.Request(ctx, session, org, gate.ID, domain.StableID("autopilot-bot-merge", repo, change, head, gate.ID), "autopilot"); err != nil {
			return later(err.Error(), 10*time.Minute)
		}
		return later("Merge requested", 24*time.Hour)
	}
	if bot == "dependabot" && gate.ReforgeEnforced && !gate.Snapshot.UpToDate {
		if err = s.repairs.RefreshBotChange(ctx, org, gate.ConnectionID, gate.Snapshot.Change); err != nil {
			return later("Branch update failed; retrying ("+err.Error()+")", 6*time.Hour)
		}
		return later("Updated branch from target; waiting for checks", 10*time.Minute)
	}
	if human := humanMergeReason(gate.Decision.Blockers); human != "" {
		return later(human, 5*time.Minute, true)
	}
	reason, delay := botMergeRetry(gate)
	return later(reason, delay)
}

func botMergeRetry(gate mergecontrol.Gate) (string, time.Duration) {
	if _, pending := forge.MissingChecks(gate.Snapshot.TargetChecks, gate.Snapshot.Checks, discovery.BotUpdateJob); pending {
		return "Waiting for merge checks", time.Minute
	}
	reason := "Waiting for merge checks"
	if len(gate.Decision.Blockers) > 0 {
		reason = gate.Decision.Blockers[0]
	}
	return reason, 10 * time.Minute
}

func firstScope(scopes [][]string) []string {
	if len(scopes) == 0 {
		return nil
	}
	return scopes[0]
}
