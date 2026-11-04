package repair

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/reforgeapp/reforge/pkg/auth"
	"github.com/reforgeapp/reforge/pkg/connections"
	"github.com/reforgeapp/reforge/pkg/domain"
	"github.com/reforgeapp/reforge/pkg/forge"
	"github.com/reforgeapp/reforge/pkg/maintenance/discovery"
	"github.com/reforgeapp/reforge/pkg/policy"
	"github.com/reforgeapp/reforge/pkg/privateconnector"
	"github.com/reforgeapp/reforge/pkg/source"
	"github.com/reforgeapp/reforge/pkg/workflow"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

type writer interface {
	Write(context.Context, string, string, privateconnector.Operation, func(context.Context, pgx.Tx, connections.Connection) (string, error), func(context.Context, pgx.Tx, connections.Connection) error) (privateconnector.Result, error)
}

func publicationReady(r Run, checks []CheckResult) bool {
	if r.Report == nil {
		return false
	}
	if r.Report.State == "unverified" {
		return ProposalReady(r.Context.Plan, r.Report.Baseline, checks)
	}
	return r.Report.State == "validated" && Verified(r.Context.Plan, r.Report.Baseline, checks)
}

func (s *Service) CheckStage(ctx context.Context, tx pgx.Tx, t workflow.Task, p policy.Resolved) error {
	if t.State != domain.TaskValidating {
		return workflow.ErrPolicy
	}
	for _, deny := range p.Policy.Deny {
		if deny == policy.Publish {
			return workflow.ErrPolicy
		}
	}
	r, err := loadRun(ctx, tx, t.OrgID, t.ID)
	if err != nil {
		return err
	}
	if r.Context.ValidationTaskID != "" {
		return workflow.ErrPolicy
	}
	if r.Report == nil || r.Report.State != "validated" && r.Report.State != "unverified" || r.Context.PolicyHash != p.Hash || (r.State != "validated" && r.State != "unverified" && r.State != "publishing") {
		return workflow.ErrPolicy
	}
	return nil
}
func (s *Service) CheckPublish(ctx context.Context, tx pgx.Tx, t workflow.Task, p policy.Resolved) error {
	r, err := loadRun(ctx, tx, t.OrgID, t.ID)
	if err != nil {
		return err
	}
	if r.Context.ValidationTaskID != "" {
		return workflow.ErrPolicy
	}
	if t.State != domain.TaskPublishing || r.CandidateSHA == "" || !publicationReady(r, r.CandidateChecks) {
		return workflow.ErrPolicy
	}
	binding := policy.Binding{Head: r.CandidateSHA, Target: r.Context.Plan.TargetSHA, Tested: r.CandidateSHA, PolicyHash: p.Hash}
	now := time.Now().UTC()
	facts := []policy.Evidence{}
	proof, stage := "validation", ""
	if r.Report.State == "unverified" {
		proof, stage = "proposal_bounds", "proposal_publication"
	}
	for _, id := range []string{"execution_authority", proof, "branch_ownership", "exact_head_guard"} {
		facts = append(facts, policy.Evidence{ID: id, State: "satisfied", Binding: binding, ObservedAt: now, Reference: "repair-run:" + t.ID + "/" + id})
	}
	var money, concurrency, attempts, open int64
	if err = tx.QueryRow(ctx, `SELECT coalesce(sum(coalesce((record->'actual'->>'micro_usd')::bigint,(record->'maximum'->>'micro_usd')::bigint,0)),0) FROM budget_reservations WHERE org_id=$1 AND task_id=$2 AND state<>'cancelled'`, t.OrgID, t.ID).Scan(&money); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM workflow_jobs WHERE org_id=$1 AND state='running' AND lease_expires_at>clock_timestamp()`, t.OrgID).Scan(&concurrency); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM workflow_attempts WHERE org_id=$1 AND task_id=$2`, t.OrgID, t.ID).Scan(&attempts); err != nil {
		return err
	}
	if err = tx.QueryRow(ctx, `SELECT count(*) FROM maintenance_repairs WHERE org_id=$1 AND active`, t.OrgID).Scan(&open); err != nil {
		return err
	}
	files, lines := int64(len(sourcePatches(r.Context.Plan, r.Report.Patches))), int64(r.Report.ChangedLines)
	paths := []string{}
	for _, patch := range r.Report.Patches {
		paths = append(paths, patch.Path)
	}
	decision := policy.Evaluate(p, policy.Input{Stage: stage, Action: policy.Publish, Recipe: t.Recipe, Model: r.Context.Model, Route: t.ModelConnectionID + "/" + t.ModelRoute, Current: binding, StartingPolicyHash: t.StartingPolicyHash, Paths: paths, Now: now, Evidence: facts, Usage: policy.Limits{Budget: &money, Concurrency: &concurrency, Attempts: &attempts, OpenChanges: &open, ChangedFiles: &files, ChangedLines: &lines}})
	if decision.Outcome != "allow" {
		return workflow.ErrPolicy
	}
	return nil
}
func (s *Service) checkNative(ctx context.Context, credential string, r Run, staged bool) error {
	c := r.Context
	authorize := func(ctx context.Context, tx pgx.Tx, connection connections.Connection) error {
		if c.ConnectionID != connection.ID || c.ConnectionVersion != connection.Version {
			return auth.ErrConflict
		}
		return s.runners.WithJobTx(ctx, tx, credential, "repair.source", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
			if t.RepositoryID != c.Finding.RepositoryID {
				return auth.ErrForbidden
			}
			return nil
		})
	}
	if c.FollowUpBranch != "" {
		current, err := s.reader.Read(ctx, c.Finding.OrgID, c.ConnectionID, privateconnector.Operation{ID: domain.NewID(), Kind: privateconnector.ForgeResolveRef, Ref: &privateconnector.RefArgs{Repository: c.Repository, Ref: c.FollowUpBranch}}, authorize)
		if err != nil {
			return err
		}
		if current.SHA != c.Plan.TargetSHA && (r.CandidateSHA == "" || current.SHA != r.CandidateSHA) {
			return discoveryStale()
		}
		return nil
	}
	current, err := s.reader.Read(ctx, c.Finding.OrgID, c.ConnectionID, privateconnector.Operation{ID: domain.NewID(), Kind: privateconnector.ForgeResolveRef, Ref: &privateconnector.RefArgs{Repository: c.Repository, Ref: c.Finding.Evidence.TargetBranch}}, authorize)
	if err != nil {
		return err
	}
	if current.SHA != c.Plan.TargetSHA && (!staged || c.Finding.Evidence.Change != nil) {
		return discoveryStale()
	}
	if c.Finding.Evidence.Change != nil {
		current, err = s.reader.Read(ctx, c.Finding.OrgID, c.ConnectionID, privateconnector.Operation{ID: domain.NewID(), Kind: privateconnector.ForgeReadChange, Change: &privateconnector.ChangeArgs{Repository: c.Repository, ChangeID: c.Finding.Evidence.Change.ID}}, authorize)
		if err != nil {
			return err
		}
		if current.Change == nil || current.Change.State != "open" || current.Change.HeadSHA != c.Plan.BaselineSHA || current.Change.TargetSHA != c.Plan.TargetSHA {
			return discoveryStale()
		}
	}
	return nil
}
func discoveryStale() error {
	return ErrSourceMoved
}

var ErrSourceMoved = errors.New("native source or target moved; refresh discovery before publication")

func (s *Service) Stage(ctx context.Context, credential string) (Run, error) {
	var r Run
	var lease workflow.Lease
	err := s.runners.WithJob(ctx, credential, "repair.stage", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
		lease = l
		var err error
		r, err = loadRun(ctx, tx, l.OrgID, l.TaskID)
		r.Task = t
		return err
	})
	if err != nil {
		return r, err
	}
	if r.CandidateSHA != "" {
		return r, nil
	}
	if err = s.checkNative(ctx, credential, r, true); err != nil {
		return r, err
	}
	branch, expected := stageBranch(r, lease.TaskID), ""
	if r.Context.FollowUpBranch != "" {
		expected = r.Context.Plan.TargetSHA
	}
	patchBody, _ := json.Marshal(r.Report.Patches)
	payload, _ := json.Marshal(map[string]string{"branch": branch, "base": r.Context.Plan.TargetSHA, "patch_sha256": hashBytes(patchBody)})
	var intent workflow.Intent
	err = s.runners.WithJob(ctx, credential, "repair.stage", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
		var err error
		intent, err = s.workflow.PrepareIntentTx(ctx, tx, l, "stage", "candidate", payload)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE repair_runs SET branch=$3,state='publishing',version=version+1,updated_at=clock_timestamp() WHERE org_id=$1 AND task_id=$2 AND state IN ('validated','unverified','publishing')`, l.OrgID, l.TaskID, branch)
		return err
	})
	if err != nil {
		return r, err
	}
	edits := make([]forge.FileEdit, 0, len(r.Report.Patches))
	for _, patch := range r.Report.Patches {
		edits = append(edits, forge.FileEdit{Path: patch.Path, Content: patch.Content, Delete: patch.Delete})
	}
	op := privateconnector.Operation{ID: intent.OperationID, Kind: privateconnector.ForgeUpdateBranch, Branch: &forge.UpdateBranchRequest{Repository: r.Context.Repository, Branch: branch, BaseSHA: r.Context.Plan.TargetSHA, ExpectedOldSHA: expected, Message: changeTitle(r), Edits: edits, OperationID: intent.OperationID}}
	result, err := s.dispatch(ctx, credential, r, lease, intent, op)
	if err != nil {
		return r, err
	}
	if !source.ValidSHA(result.SHA, "sha1") {
		return r, workflow.ErrReconciliation
	}
	err = s.db.Tenant(ctx, lease.OrgID, "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE repair_runs SET candidate_sha=$3,version=version+1,updated_at=clock_timestamp() WHERE org_id=$1 AND task_id=$2 AND (candidate_sha='' OR candidate_sha=$3)`, lease.OrgID, lease.TaskID, result.SHA)
		return err
	})
	if err != nil {
		return r, err
	}
	r.CandidateSHA = result.SHA
	r.Branch = branch
	r.Context.NativeHeadSHA = result.SHA
	return r, nil
}
func stageBranch(r Run, task string) string {
	if r.Context.FollowUpBranch != "" {
		return r.Context.FollowUpBranch
	}
	return "reforge/repair/" + task
}
func changeTitle(r Run) string {
	if r.Report == nil || r.Report.Mode == "" || strings.TrimSpace(r.Report.Reason) == "" {
		return "Repair: " + r.Context.Finding.Title
	}
	title := []rune(strings.TrimSpace(strings.SplitN(strings.TrimSpace(r.Report.Reason), "\n", 2)[0]))
	if len(title) > 100 {
		title = append(title[:99], '…')
	}
	return string(title)
}
func (s *Service) dispatch(ctx context.Context, credential string, r Run, l workflow.Lease, intent workflow.Intent, op privateconnector.Operation) (privateconnector.Result, error) {
	var out privateconnector.Result
	w, ok := s.reader.(writer)
	if !ok {
		return out, privateconnector.ErrUnsupported
	}
	if intent.State == "succeeded" {
		if op.Kind == privateconnector.ForgeUpdateBranch && source.ValidSHA(intent.Evidence, "sha1") {
			out.SHA = intent.Evidence
			return out, nil
		}
		return out, workflow.ErrReconciliation
	}
	if intent.State != "pending" && intent.State != "absent" {
		return out, workflow.ErrReconciliation
	}
	dispatched := false
	out, err := w.Write(ctx, l.OrgID, r.Context.ConnectionID, op, func(ctx context.Context, tx pgx.Tx, c connections.Connection) (string, error) {
		if c.Version != r.Context.ConnectionVersion {
			return "", auth.ErrConflict
		}
		err := s.runners.WithJobTx(ctx, tx, credential, intent.Kind, func(tx pgx.Tx, lease workflow.Lease, t workflow.Task) error {
			if lease.TaskID != l.TaskID || lease.AttemptID != l.AttemptID {
				return workflow.ErrFence
			}
			_, err := s.workflow.BeginIntentTx(ctx, tx, lease, intent.ID)
			return err
		})
		if err != nil {
			return "", err
		}
		dispatched = true
		return intent.ID, nil
	}, func(ctx context.Context, tx pgx.Tx, c connections.Connection) error {
		return s.runners.WithJobTx(ctx, tx, credential, intent.Kind, func(tx pgx.Tx, current workflow.Lease, t workflow.Task) error {
			if current.TaskID != l.TaskID || current.AttemptID != l.AttemptID {
				return workflow.ErrFence
			}
			var active bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workflow_outbox WHERE org_id=$1 AND id=$2 AND task_id=$3 AND state='dispatching')`, l.OrgID, intent.ID, l.TaskID).Scan(&active); err != nil {
				return err
			}
			if !active {
				return workflow.ErrReconciliation
			}
			return nil
		})
	})
	if !dispatched {
		return out, err
	}
	finalctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	outcome, evidence := "unknown", "Native outcome requires authoritative reconciliation"
	if err != nil {
		slog.WarnContext(ctx, "native write failed", "org_id", l.OrgID, "task_id", l.TaskID, "kind", op.Kind, "error", err)
	}
	if err == nil {
		if op.Kind == privateconnector.ForgeUpdateBranch && source.ValidSHA(out.SHA, "sha1") {
			outcome, evidence = "succeeded", out.SHA
		}
		if op.Kind == privateconnector.ForgeCreateChange && out.Change != nil && out.Change.OperationID == op.ID && out.Change.HeadSHA == op.Create.ExpectedHeadSHA && out.Change.HeadBranch == op.Create.HeadBranch && out.Change.TargetBranch == op.Create.TargetBranch {
			outcome, evidence = "succeeded", out.Change.ID
		}
	}
	if _, e := s.workflow.ReconcileIntent(finalctx, l.OrgID, intent.ID, outcome, evidence); e != nil {
		return privateconnector.Result{}, workflow.ErrReconciliation
	}
	if outcome != "succeeded" {
		return privateconnector.Result{}, workflow.ErrReconciliation
	}
	return out, nil
}
func (s *Service) RecordNative(ctx context.Context, credential string, in Publication) (Run, error) {
	var r Run
	err := s.runners.WithJob(ctx, credential, "repair.report", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
		var err error
		r, err = loadRun(ctx, tx, l.OrgID, l.TaskID)
		if err != nil {
			return err
		}
		r.Task = t
		if in.HeadSHA != r.CandidateSHA || !source.ValidSHA(in.HeadSHA, "sha1") || in.PlanDigest != r.Context.Plan.Digest || r.Report == nil || len(in.Checks) == 0 || len(in.Checks) > len(r.Context.Plan.Recipe.Commands) || len(in.ArtifactIDs) != len(in.Checks) {
			return ErrValidation
		}
		body, _ := json.Marshal(in.Checks)
		artifactIDs, _ := json.Marshal(in.ArtifactIDs)
		if t.State != domain.TaskValidating || (r.State != "validated" && r.State != "unverified" && r.State != "publishing") {
			previous, _ := json.Marshal(r.CandidateChecks)
			previousIDs, _ := json.Marshal(r.CandidateArtifacts)
			if string(body) == string(previous) && string(artifactIDs) == string(previousIDs) {
				return nil
			}
			return auth.ErrConflict
		}
		for i, id := range in.ArtifactIDs {
			if !auth.ValidID(id) {
				return auth.ErrInvalid
			}
			var valid bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE org_id=$1 AND id=$2 AND task_id=$3 AND attempt_id=$4 AND sha256=$5 AND expires_at>clock_timestamp())`, l.OrgID, id, l.TaskID, l.AttemptID, in.Checks[i].OutputSHA256).Scan(&valid); err != nil {
				return err
			}
			if !valid {
				return ErrValidation
			}
		}
		if r.Context.ValidationTaskID != "" && !VerifiedReport(r.Context, *r.Report, in.Checks) {
			return ErrValidation
		}
		_, err = tx.Exec(ctx, `UPDATE repair_runs SET candidate_checks=$3,candidate_artifacts=$5,version=version+1,updated_at=clock_timestamp() WHERE org_id=$1 AND task_id=$2 AND candidate_sha=$4`, l.OrgID, l.TaskID, body, in.HeadSHA, artifactIDs)
		if err != nil {
			return err
		}
		r, err = loadRun(ctx, tx, l.OrgID, l.TaskID)
		r.Task = t
		return err
	})
	return r, err
}
func (s *Service) Publish(ctx context.Context, credential string, in Publication) (Run, error) {
	r, err := s.RecordNative(ctx, credential, in)
	if err != nil {
		return r, err
	}
	if !publicationReady(r, in.Checks) {
		return r, ErrValidation
	}
	var lease workflow.Lease
	if err = s.checkNative(ctx, credential, r, true); err != nil {
		return r, err
	}
	var intent workflow.Intent
	err = s.runners.WithJob(ctx, credential, "repair.report", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
		lease = l
		if t.State == domain.TaskValidating {
			if _, err := s.workflow.AdvanceTx(ctx, tx, l, domain.TaskPublishing); err != nil {
				return err
			}
		}
		if r.Context.FollowUpBranch != "" {
			return nil
		}
		payload, _ := json.Marshal(map[string]string{"head": r.CandidateSHA, "branch": r.Branch, "target": r.Context.Finding.Evidence.TargetBranch})
		var err error
		intent, err = s.workflow.PrepareIntentTx(ctx, tx, l, "publish", "companion", payload)
		return err
	})
	if err != nil {
		return r, err
	}
	if r.Context.FollowUpBranch != "" {
		return s.adoptChange(ctx, credential, r, lease, in.HeadSHA)
	}
	body := "Compatibility repair validated against pinned upgrade and target source."
	if r.Report != nil && r.Report.Mode != "" && r.Report.Reason != "" {
		body = r.Report.Reason + "\n\nFound on: " + r.Context.Finding.Title
	}
	if r.Report.State == "unverified" {
		body = "UNVERIFIED PROPOSAL. Behaviour has not been verified. Independent CI build and named behavioural tests are required before Reforge can merge this change.\n\n" + body
	}
	request := forge.CreateChangeRequest{Repository: r.Context.Repository, Title: changeTitle(r), Body: body + "\n\nBaseline: " + r.Context.Plan.BaselineSHA + "\nTarget: " + r.Context.Plan.TargetSHA + "\nValidation plan: " + r.Context.Plan.Digest, HeadBranch: r.Branch, TargetBranch: r.Context.Finding.Evidence.TargetBranch, ExpectedHeadSHA: r.CandidateSHA, OperationID: intent.OperationID, Draft: false}
	if len(request.Title) > 250 {
		request.Title = request.Title[:250]
	}
	result, err := s.dispatch(ctx, credential, r, lease, intent, privateconnector.Operation{ID: intent.OperationID, Kind: privateconnector.ForgeCreateChange, Create: &request})
	if err != nil {
		return r, err
	}
	raw, _ := json.Marshal(result.Change)
	err = s.db.Tenant(ctx, lease.OrgID, "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE repair_runs SET state='published',native_change=$3,version=version+1,updated_at=clock_timestamp() WHERE org_id=$1 AND task_id=$2 AND candidate_sha=$4`, lease.OrgID, lease.TaskID, raw, in.HeadSHA)
		return err
	})
	if err != nil {
		return r, err
	}
	r.Change = result.Change
	r.State = "published"
	return r, nil
}
func (s *Service) adoptChange(ctx context.Context, credential string, r Run, lease workflow.Lease, head string) (Run, error) {
	c := r.Context
	current, err := s.reader.Read(ctx, c.Finding.OrgID, c.ConnectionID, privateconnector.Operation{ID: domain.NewID(), Kind: privateconnector.ForgeReadChange, Change: &privateconnector.ChangeArgs{Repository: c.Repository, ChangeID: c.Finding.Evidence.Change.ID}}, func(ctx context.Context, tx pgx.Tx, connection connections.Connection) error {
		if c.ConnectionID != connection.ID || c.ConnectionVersion != connection.Version {
			return auth.ErrConflict
		}
		return s.runners.WithJobTx(ctx, tx, credential, "repair.report", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
			if l.TaskID != lease.TaskID {
				return workflow.ErrFence
			}
			return nil
		})
	})
	if err != nil {
		return r, err
	}
	if current.Change == nil || current.Change.State != "open" || current.Change.HeadBranch != c.FollowUpBranch || current.Change.HeadSHA != head {
		return r, workflow.ErrReconciliation
	}
	raw, _ := json.Marshal(current.Change)
	err = s.db.Tenant(ctx, lease.OrgID, "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE repair_runs SET state='published',native_change=$3,version=version+1,updated_at=clock_timestamp() WHERE org_id=$1 AND task_id=$2 AND candidate_sha=$4`, lease.OrgID, lease.TaskID, raw, head)
		return err
	})
	if err != nil {
		return r, err
	}
	r.Change = current.Change
	r.State = "published"
	return r, nil
}
func (s *Service) CheckCompletion(ctx context.Context, tx pgx.Tx, l workflow.Lease, t workflow.Task, in workflow.Completion) error {
	if in.Outcome != "completed" {
		return nil
	}
	r, err := loadRun(ctx, tx, l.OrgID, l.TaskID)
	if err != nil {
		return err
	}
	if r.State == "handoff" && r.Report != nil && (r.Report.Disposition == "superseded" || r.Report.Disposition == "reviewed") {
		return nil
	}
	if r.Context.ValidationTaskID != "" {
		if r.State != "validated" || r.Report == nil || !VerifiedReport(r.Context, *r.Report, r.CandidateChecks) {
			return ErrValidation
		}
		return nil
	}
	if r.State != "published" || r.Change == nil || r.Change.HeadSHA != r.CandidateSHA || !publicationReady(r, r.CandidateChecks) || !strings.HasPrefix(r.Branch, "reforge/repair/") {
		return ErrValidation
	}
	return nil
}

const MaxFollowUps = 5

var ErrFollowUpsExhausted = errors.New("Reforge fix still failing CI after 5 follow-ups")
var ErrDuplicateFix = errors.New("Duplicate of an older open Reforge fix")
var ErrOrphanFix = errors.New("Branch is not a published Reforge fix")

func (s *Service) CloseFix(ctx context.Context, session auth.Session, org string, f discovery.Finding, reason error) error {
	w, ok := s.reader.(writer)
	change := f.Evidence.Change
	if !ok || change == nil || !strings.HasPrefix(change.HeadBranch, "reforge/repair/") {
		return privateconnector.ErrUnsupported
	}
	failing := []string{}
	for _, check := range f.Evidence.Checks {
		if check.Conclusion == "failure" || check.Conclusion == "failed" || check.Conclusion == "timed_out" {
			failing = append(failing, check.Name)
		}
	}
	comment := fmt.Sprintf("Reforge could not get CI passing after %d follow-ups and is closing this pull request. Still failing: %s.", MaxFollowUps, strings.Join(failing, ", "))
	switch reason {
	case ErrDuplicateFix:
		comment = "Reforge is closing this pull request because an older open Reforge pull request makes the same change."
	case ErrOrphanFix:
		comment = "Reforge is closing this pull request because it has no record of the repair that produced it. If the problem still exists, Reforge will find and fix it again."
	}
	return s.closeChange(ctx, session, w, org, f.RepositoryID, f.Evidence.ConnectionID, *change, comment)
}

func (s *Service) closeChange(ctx context.Context, session auth.Session, w writer, org, repo, connection string, change forge.Change, comment string) error {
	op := privateconnector.Operation{ID: domain.NewID(), Kind: privateconnector.ForgeCloseChange, Close: &forge.CloseChangeRequest{Repository: change.Repository, ChangeID: change.ID, HeadBranch: change.HeadBranch, Comment: comment}}
	if _, err := w.Write(ctx, org, connection, op, func(ctx context.Context, tx pgx.Tx, c connections.Connection) (string, error) {
		if c.ID != connection {
			return "", auth.ErrConflict
		}
		return op.ID, nil
	}, func(context.Context, pgx.Tx, connections.Connection) error { return nil }); err != nil {
		return err
	}
	return s.auth.WithMutation(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		if !manage(a, repo) {
			return auth.ErrForbidden
		}
		if _, err := tx.Exec(ctx, `UPDATE maintenance_repairs m SET active=false FROM repair_runs r WHERE r.org_id=m.org_id AND r.task_id=m.task_id AND r.org_id=$1 AND r.repository_id=$2 AND r.branch=$3`, org, repo, change.HeadBranch); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE repair_runs SET bot_revalidation_state='closed',bot_revalidation_reason=$4,native_change=jsonb_set(native_change,'{state}','"closed"'),version=version+1,updated_at=clock_timestamp() WHERE org_id=$1 AND repository_id=$2 AND branch=$3 AND state='published' AND native_change IS NOT NULL`, org, repo, change.HeadBranch, comment)
		return err
	})
}

func (s *Service) CloseReplaced(ctx context.Context, session auth.Session, org string) error {
	w, ok := s.reader.(writer)
	if !ok {
		return nil
	}
	type pair struct {
		Repository, Connection, Replacement string
		Original                            []byte
	}
	var pairs []pair
	if err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT o.repository_id::text,coalesce(n.context#>>'{finding,evidence,connection_id}',''),n.native_change->>'id',o.native_change FROM repair_runs n JOIN repair_runs o ON o.org_id=n.org_id AND o.repository_id=n.repository_id AND o.branch=n.context->>'replaces_branch' AND o.state='published' AND o.native_change IS NOT NULL AND coalesce(o.native_change->>'state','open')='open' WHERE n.org_id=$1 AND ($2::uuid[] IS NULL OR n.repository_id=ANY($2)) AND n.state='published' AND n.native_change->>'id'<>'' ORDER BY n.created_at LIMIT 5`, org, session.AutomationRepositories())
		if err != nil {
			return err
		}
		pairs, err = pgx.CollectRows(rows, pgx.RowToStructByPos[pair])
		return err
	}); err != nil {
		return err
	}
	for _, p := range pairs {
		var change forge.Change
		if json.Unmarshal(p.Original, &change) != nil || !strings.HasPrefix(change.HeadBranch, "reforge/repair/") {
			continue
		}
		if err := s.closeChange(ctx, session, w, org, p.Repository, p.Connection, change, "Reforge is closing this pull request: it conflicted with the target branch and #"+p.Replacement+" carries its still-needed changes."); err != nil {
			return err
		}
	}
	return nil
}

const StuckFixDays = 7

func (s *Service) CloseObsolete(ctx context.Context, session auth.Session, org string) error {
	w, ok := s.reader.(writer)
	if !ok {
		return nil
	}
	type obsolete struct {
		Repository, Connection string
		Change                 []byte
		Resolved               bool
	}
	var items []obsolete
	if err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT DISTINCT ON (rr.native_change->>'id') rr.repository_id::text,coalesce(rr.context#>>'{finding,evidence,connection_id}',''),rr.native_change,f.state='resolved' AND coalesce(f.evidence#>>'{change,head_branch}','') NOT LIKE 'reforge/repair/%' AS resolved FROM repair_runs rr JOIN maintenance_findings f ON f.org_id=rr.org_id AND f.id=rr.finding_id WHERE rr.org_id=$1 AND ($2::uuid[] IS NULL OR rr.repository_id=ANY($2)) AND rr.state='published' AND coalesce(rr.native_change->>'state','open')='open' AND (f.state='resolved' AND coalesce(f.evidence#>>'{change,head_branch}','') NOT LIKE 'reforge/repair/%' OR NOT EXISTS(SELECT 1 FROM repair_runs x WHERE x.org_id=rr.org_id AND x.repository_id=rr.repository_id AND x.branch=rr.branch AND x.updated_at>clock_timestamp()-make_interval(days=>$3)) AND NOT EXISTS(SELECT 1 FROM merge_operations o WHERE o.org_id=rr.org_id AND o.repository_id=rr.repository_id AND o.change_id=rr.native_change->>'id' AND o.state<>'blocked')) ORDER BY rr.native_change->>'id',resolved DESC`, org, session.AutomationRepositories(), StuckFixDays)
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[obsolete])
		return err
	}); err != nil {
		return err
	}
	for _, item := range items {
		var change forge.Change
		if json.Unmarshal(item.Change, &change) != nil || !strings.HasPrefix(change.HeadBranch, "reforge/repair/") {
			continue
		}
		comment := "Reforge is closing this pull request: the problem it fixed is no longer present on " + change.TargetBranch + "."
		if !item.Resolved {
			comment = "Reforge is closing this pull request: it has not been able to merge for " + strconv.Itoa(StuckFixDays) + " days; the finding will be repaired again against the current " + change.TargetBranch + "."
		}
		if err := s.closeChange(ctx, session, w, org, item.Repository, item.Connection, change, comment); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) RefreshBotChange(ctx context.Context, org, connection string, change forge.Change) error {
	w, ok := s.reader.(writer)
	if !ok {
		return privateconnector.ErrUnsupported
	}
	opID := domain.NewID()
	request := forge.RefreshBranchRequest{Repository: change.Repository, ChangeID: change.ID, HeadBranch: change.HeadBranch, TargetBranch: change.TargetBranch, ExpectedHeadSHA: change.HeadSHA, ExpectedTargetSHA: change.TargetSHA, OperationID: opID}
	if !forge.BotBranch(change.HeadBranch) || !request.Valid() {
		return auth.ErrInvalid
	}
	_, err := w.Write(ctx, org, connection, privateconnector.Operation{ID: opID, Kind: privateconnector.ForgeRefreshBranch, Refresh: &request}, func(ctx context.Context, tx pgx.Tx, c connections.Connection) (string, error) {
		if c.ID != connection {
			return "", auth.ErrConflict
		}
		return opID, nil
	}, func(context.Context, pgx.Tx, connections.Connection) error { return nil })
	return err
}

func (s *Service) RecreateBotChange(ctx context.Context, org, connection string, change forge.Change) error {
	w, ok := s.reader.(writer)
	if !ok {
		return privateconnector.ErrUnsupported
	}
	if !forge.BotBranch(change.HeadBranch) {
		return auth.ErrInvalid
	}
	op := privateconnector.Operation{ID: domain.NewID(), Kind: privateconnector.ForgeCommentChange, Comment: &forge.CommentChangeRequest{Repository: change.Repository, ChangeID: change.ID, HeadSHA: change.HeadSHA, Comment: "@dependabot recreate"}}
	_, err := w.Write(ctx, org, connection, op, func(ctx context.Context, tx pgx.Tx, c connections.Connection) (string, error) {
		if c.ID != connection {
			return "", auth.ErrConflict
		}
		return op.ID, nil
	}, func(context.Context, pgx.Tx, connections.Connection) error { return nil })
	return err
}

func (s *Service) CISuperset(ctx context.Context, org, task string) (string, error) {
	var r Run
	if err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		var err error
		r, err = loadRun(ctx, tx, org, task)
		return err
	}); err != nil {
		return "", err
	}
	if r.Change == nil {
		return "Pull request not recorded", nil
	}
	c := r.Context
	authorize := func(ctx context.Context, tx pgx.Tx, connection connections.Connection) error {
		if connection.ID != c.ConnectionID {
			return auth.ErrConflict
		}
		return nil
	}
	read := func(op privateconnector.Operation) (privateconnector.Result, error) {
		op.ID = domain.NewID()
		return s.reader.Read(ctx, org, c.ConnectionID, op, authorize)
	}
	change, err := read(privateconnector.Operation{Kind: privateconnector.ForgeReadChange, Change: &privateconnector.ChangeArgs{Repository: c.Repository, ChangeID: r.Change.ID}})
	if err != nil || change.Change == nil {
		return "", errors.Join(err, privateconnector.ErrUnsupported)
	}
	target, err := read(privateconnector.Operation{Kind: privateconnector.ForgeResolveRef, Ref: &privateconnector.RefArgs{Repository: c.Repository, Ref: change.Change.TargetBranch}})
	if err != nil {
		return "", err
	}
	want, err := read(privateconnector.Operation{Kind: privateconnector.ForgeChecks, Checks: &privateconnector.ChecksArgs{Repository: c.Repository, CommitSHA: target.SHA}})
	if err != nil {
		return "", err
	}
	have, err := read(privateconnector.Operation{Kind: privateconnector.ForgeChecks, Checks: &privateconnector.ChecksArgs{Repository: change.Change.HeadRepository, CommitSHA: change.Change.HeadSHA}})
	if err != nil {
		return "", err
	}
	failing := []string{}
	for _, check := range have.Checks {
		switch check.Conclusion {
		case "", "success", "neutral", "skipped":
		default:
			if !discovery.BotUpdateJob(check.Name) {
				failing = append(failing, check.Name)
			}
		}
	}
	missing, pending := forge.MissingChecks(want.Checks, have.Checks, discovery.BotUpdateJob)
	switch {
	case len(failing) > 0:
		return "CI failing: " + strings.Join(failing, ", "), nil
	case pending:
		return "Waiting for CI", nil
	case len(missing) > 0:
		return "Checks missing from the pull request: " + strings.Join(missing, ", "), nil
	}
	return "", nil
}
