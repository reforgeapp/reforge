package repair

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/reforgeapp/reforge/pkg/auth"
	"github.com/reforgeapp/reforge/pkg/budget"
	"github.com/reforgeapp/reforge/pkg/connections"
	"github.com/reforgeapp/reforge/pkg/customcmd"
	"github.com/reforgeapp/reforge/pkg/domain"
	"github.com/reforgeapp/reforge/pkg/forge"
	"github.com/reforgeapp/reforge/pkg/maintenance/discovery"
	"github.com/reforgeapp/reforge/pkg/maintenance/recipes"
	"github.com/reforgeapp/reforge/pkg/model"
	"github.com/reforgeapp/reforge/pkg/policy"
	"github.com/reforgeapp/reforge/pkg/privateconnector"
	"github.com/reforgeapp/reforge/pkg/runner"
	"github.com/reforgeapp/reforge/pkg/sandbox"
	"github.com/reforgeapp/reforge/pkg/source"
	"github.com/reforgeapp/reforge/pkg/store"
	"github.com/reforgeapp/reforge/pkg/workflow"
)

var ErrRunNotFound = errors.New("repair context not found for this task")

type Service struct {
	db          *store.Store
	auth        *auth.Service
	findings    *discovery.Service
	workflow    *workflow.Service
	runners     *runner.Service
	policies    *policy.Service
	budgets     *budget.Service
	connections *connections.Service
	profiles    *customcmd.Service
	reader      discovery.Reader
	images      map[string]string
}

func New(db *store.Store, identity *auth.Service, findings *discovery.Service, jobs *workflow.Service, runners *runner.Service, policies *policy.Service, budgets *budget.Service, connections *connections.Service, profiles *customcmd.Service, reader discovery.Reader, images map[string]string) *Service {
	approved := map[string]string{}
	for name, digest := range images {
		if slices.Contains(recipes.Toolchains, name) && strings.HasPrefix(digest, "sha256:") && source.ValidSHA(strings.TrimPrefix(digest, "sha256:"), "sha256") {
			approved[name] = digest
		}
	}
	return &Service{db, identity, findings, jobs, runners, policies, budgets, connections, profiles, reader, recipes.Images(approved)}
}
func (s *Service) Recipes() map[string]string {
	out := map[string]string{}
	for k, v := range s.images {
		out[k] = v
	}
	return out
}
func manage(a domain.Actor, repo string) bool {
	return auth.CanReadRepository(a, repo) && (a.Role == domain.Owner || a.Role == domain.Admin || a.Role == domain.Maintainer)
}

func priorAttemptFeedbackTx(ctx context.Context, tx pgx.Tx, org string, finding discovery.Finding) (string, error) {
	var taskState, taskReason string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT t.state,t.reason,coalesce(rr.report,'{}'::jsonb) FROM repair_runs rr JOIN workflow_tasks t ON t.org_id=rr.org_id AND t.id=rr.task_id WHERE rr.org_id=$1 AND rr.finding_id=$2 AND rr.finding_version=$3 AND rr.finding_digest=$4 AND t.state IN ('completed','failed','cancelled') ORDER BY t.created_at DESC,rr.created_at DESC,t.id DESC LIMIT 1`, org, finding.ID, finding.Version, finding.EvidenceDigest).Scan(&taskState, &taskReason, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var report Report
	_ = json.Unmarshal(raw, &report)
	lines := []string{"Previous attempt task state: " + taskState}
	if report.State != "" {
		lines = append(lines, "Previous repair state: "+feedbackText(report.State, 80))
	}
	count := 0
	for _, group := range []struct {
		name   string
		checks []CheckResult
	}{{"baseline", report.Baseline}, {"candidate", report.Candidate}, {"target", report.Target}, {"reproduction", report.Reproduction}} {
		for _, check := range group.checks {
			failed := make([]string, 0)
			caseNames := make([]string, 0, len(check.Cases))
			for name := range check.Cases {
				caseNames = append(caseNames, name)
			}
			sort.Strings(caseNames)
			for _, name := range caseNames {
				if check.Cases[name] == "fail" && len(failed) < 8 {
					failed = append(failed, feedbackText(name, 100))
				}
			}
			if check.ExitCode == 0 && check.Complete && len(failed) == 0 {
				continue
			}
			line := fmt.Sprintf("%s check %s: exit %d, complete %t", group.name, feedbackText(check.CommandID, 100), check.ExitCode, check.Complete)
			if len(failed) > 0 {
				line += "; failed cases: " + strings.Join(failed, ", ")
			}
			if check.Reason != "" {
				line += "; result: " + feedbackText(check.Reason, 160)
			}
			lines = append(lines, line)
			count++
			if count == 8 {
				break
			}
		}
		if count == 8 {
			break
		}
	}
	if report.Reason != "" {
		lines = append(lines, "Previous result reason: "+feedbackText(report.Reason, 320))
	} else if taskReason != "" {
		lines = append(lines, "Previous task reason: "+feedbackText(taskReason, 320))
	}
	if count == 0 {
		lines = append(lines, "No failed-check details were recorded.")
	}
	feedback := strings.Join(lines, "\n")
	if len(feedback) > 2048 {
		feedback = clip(feedback, 2045)
	}
	return feedback, nil
}

func feedbackText(value string, limit int) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	return strings.TrimSpace(clip(value, limit))
}

func (s *Service) Preview(ctx context.Context, session auth.Session, org string, in Input) (Preview, error) {
	out := Preview{Blockers: []string{}, ExpiresAt: time.Now().UTC().Add(5 * time.Minute)}
	if !auth.ValidID(in.FindingID) || in.FindingVersion < 1 || !auth.ValidID(in.ModelConnectionID) || !auth.ValidID(in.RunnerPoolID) || len(in.ModelRoute) == 0 || len(in.ModelRoute) > 100 {
		return out, auth.ErrInvalid
	}
	if utf8.RuneCountInString(in.Instructions) > 2000 {
		return out, auth.ErrInvalid
	}
	if in.CustomProfileID != "" && (!auth.ValidID(in.CustomProfileID) || in.CustomProfileVersion < 1) {
		return out, auth.ErrInvalid
	}
	if in.CustomProfileID == "" && in.CustomProfileVersion != 0 {
		return out, auth.ErrInvalid
	}
	f, err := s.findings.Get(ctx, session, org, in.FindingID)
	if err != nil {
		return out, err
	}
	if in.Recipe == "" {
		ecosystem := ""
		if len(f.Evidence.Dependencies) > 0 {
			ecosystem = f.Evidence.Dependencies[0].Ecosystem
		}
		for _, name := range recipes.ForFinding(f.Category, ecosystem) {
			in.Recipe = name
			preview, err := s.Preview(ctx, session, org, in)
			if !errors.Is(err, recipes.ErrUnsupported) {
				return preview, err
			}
		}
		return out, recipes.ErrUnsupported
	}
	followUp, rounds := "", 0
	if f.Evidence.Change != nil && strings.HasPrefix(f.Evidence.Change.HeadBranch, "reforge/repair/") {
		followUp = f.Evidence.Change.HeadBranch
	}
	replacement := in.Owner && f.Evidence.Change != nil && discovery.RepairConflict(*f.Evidence.Change)
	if !in.Owner && f.Evidence.Change != nil && discovery.RepairConflict(*f.Evidence.Change) {
		out.Blockers = append(out.Blockers, "Only owner autopilot can replace a conflicting Reforge repair branch")
		return out, nil
	}
	image := s.images[in.Recipe]
	if image == "" {
		out.Blockers = append(out.Blockers, "Administrator must register a verified runner image for this recipe")
		return out, nil
	}
	var resolved policy.Resolved
	var modelConnection connections.Connection
	var route budget.Route
	var ref forge.RepoRef
	var spec *customcmd.ProfileSpec
	var poolVersion int64
	var forgeProvider string
	var priorFeedback string
	var frozenFailed bool
	attempts := 3
	check := func(ctx context.Context, tx pgx.Tx, c connections.Connection) error {
		actor, err := s.auth.ActorTx(ctx, tx, session, org)
		if err != nil {
			return err
		}
		if !manage(actor, f.RepositoryID) {
			return auth.ErrForbidden
		}
		if c.ID != f.Evidence.ConnectionID || c.Version != f.Evidence.ConnectionVersion {
			return discovery.ErrStale
		}
		current, err := discovery.PrepareRepairTx(ctx, tx, org, f.ID, in.FindingVersion)
		if err != nil {
			return err
		}
		if current.EvidenceDigest != f.EvidenceDigest {
			return discovery.ErrStale
		}
		return nil
	}
	err = s.auth.WithActor(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		if !manage(a, f.RepositoryID) {
			return auth.ErrForbidden
		}
		forgeConnection, err := s.connections.MetadataTx(ctx, tx, org, f.Evidence.ConnectionID)
		if err != nil {
			return err
		}
		forgeProvider = forgeConnection.Provider
		current, err := discovery.PrepareRepairTx(ctx, tx, org, f.ID, in.FindingVersion)
		if err != nil {
			return err
		}
		priorFeedback, err = priorAttemptFeedbackTx(ctx, tx, org, current)
		if err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repair_runs WHERE org_id=$1 AND finding_id=$2 AND state='handoff' AND report->>'reason' LIKE 'Skipped:%' AND NOT coalesce((context#>>'{plan,owner}')::boolean,false))`, org, f.ID).Scan(&frozenFailed); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT native_id,name FROM repositories WHERE org_id=$1 AND id=$2`, org, f.RepositoryID).Scan(&ref.NativeID, &ref.FullName); err != nil {
			return err
		}
		if followUp != "" {
			var owned bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repair_runs WHERE org_id=$1 AND repository_id=$2 AND branch=$3 AND state='published'),(SELECT count(*) FROM repair_runs WHERE org_id=$1 AND repository_id=$2 AND context->>'follow_up_branch'=$3 AND candidate_sha<>'')`, org, f.RepositoryID, followUp).Scan(&owned, &rounds); err != nil {
				return err
			}
			if !owned {
				out.Blockers = append(out.Blockers, ErrOrphanFix.Error())
			}
			if !replacement && rounds >= MaxFollowUps {
				out.Blockers = append(out.Blockers, ErrFollowUpsExhausted.Error())
			}
			own := []byte("[]")
			if err := tx.QueryRow(ctx, `SELECT coalesce(report->'patches','[]') FROM repair_runs WHERE org_id=$1 AND repository_id=$2 AND branch=$3 ORDER BY created_at LIMIT 1`, org, f.RepositoryID, followUp).Scan(&own); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			rows, err := tx.Query(ctx, `SELECT coalesce(report->'patches','[]') FROM repair_runs WHERE org_id=$1 AND repository_id=$2 AND state='published' AND bot_revalidation_state NOT IN ('merged','closed') AND branch<>$3 AND created_at<(SELECT min(created_at) FROM repair_runs WHERE org_id=$1 AND branch=$3)`, org, f.RepositoryID, followUp)
			if err != nil {
				return err
			}
			older, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
			if err != nil {
				return err
			}
			var ownPatches []sandbox.Patch
			if json.Unmarshal(own, &ownPatches) == nil && len(ownPatches) > 0 {
				fixes := []map[string]string{}
				for _, raw := range older {
					var patches []sandbox.Patch
					if json.Unmarshal(raw, &patches) == nil {
						fixes = append(fixes, patchHashes(patches))
					}
				}
				if !replacement && duplicates(patchHashes(ownPatches), fixes) {
					out.Blockers = append([]string{ErrDuplicateFix.Error()}, out.Blockers...)
				}
			}
		}
		resolved, err = s.policies.ResolveTx(ctx, tx, org, f.RepositoryID)
		if err != nil {
			return err
		}
		modelConnection, err = s.connections.MetadataTx(ctx, tx, org, in.ModelConnectionID)
		if err != nil {
			return err
		}
		if modelConnection.State != "healthy" {
			return auth.ErrConflict
		}
		if in.CustomProfileID != "" {
			if modelConnection.Kind != "agent" || modelConnection.Provider != "custom_command" {
				return auth.ErrConflict
			}
			profile, err := s.profiles.Bind(ctx, tx, org, in.CustomProfileID, in.CustomProfileVersion)
			if err != nil {
				return err
			}
			bound := customcmd.SpecFromProfile(profile)
			spec = &bound
		} else if !modelConnection.NativeAgent() && (modelConnection.Kind != "model" || modelConnection.Settings.BillingRoute != "direct_api") {
			return auth.ErrConflict
		}
		route, err = s.budgets.RouteTx(ctx, tx, org, in.ModelConnectionID, modelConnection.Settings.Model, in.ModelRoute)
		if err != nil {
			return err
		}
		if spec != nil {
			if route.Mode != "quota" || route.Paused || !route.Qualified || route.QualificationRef == "" {
				return budget.ErrUnknown
			}
		} else if modelConnection.NativeAgent() && !budget.NativeEligible(route) || !modelConnection.NativeAgent() && !budget.AutomaticEligible(route) {
			return budget.ErrUnknown
		}
		if err = tx.QueryRow(ctx, `SELECT p.version FROM runner_pool_repositories rp JOIN runner_pools p ON p.org_id=rp.org_id AND p.id=rp.pool_id WHERE rp.org_id=$1 AND rp.pool_id=$2 AND rp.repository_id=$3 AND p.state='active'`, org, in.RunnerPoolID, f.RepositoryID).Scan(&poolVersion); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return auth.ErrForbidden
			}
			return err
		}
		if resolved.Policy.Limits.Attempts != nil {
			attempts = int(min(3, *resolved.Policy.Limits.Attempts))
		}
		if attempts < 1 {
			return workflow.ErrPolicy
		}
		if in.Owner && spec != nil {
			return auth.ErrForbidden
		}
		_, err = s.workflow.CheckProposalTx(ctx, tx, workflow.Task{OrgID: org, RepositoryID: f.RepositoryID, Recipe: in.Recipe, ModelConnectionID: in.ModelConnectionID, ModelRoute: in.ModelRoute, RunnerPoolID: in.RunnerPoolID, MaxAttempts: attempts, State: domain.TaskQueued})
		if err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	baselineRef := ref
	if f.Evidence.Change != nil && f.Evidence.Change.HeadRepository.NativeID != "" {
		baselineRef = f.Evidence.Change.HeadRepository
	}
	snapshot, err := source.Fetch(ctx, s.reader.SourceReader(org, f.Evidence.ConnectionID, check), baselineRef, f.Evidence.HeadSHA)
	if err != nil {
		return out, err
	}
	files, err := Files(snapshot)
	if err != nil {
		return out, err
	}
	targetSHA := f.Evidence.TargetSHA
	if followUp != "" && !replacement {
		targetSHA = f.Evidence.HeadSHA
	}
	owner := in.Owner && !(f.Source == "forge_change" && f.Evidence.Change != nil && f.Evidence.Ownership == "bot" && slices.Contains([]string{"renovate", "dependabot"}, f.Evidence.Bot) && !discovery.Conflicting(*f.Evidence.Change) && !frozenFailed)
	plan, err := freeze(in.Recipe, image, f.Evidence.HeadSHA, targetSHA, files, resolved.Policy.ForbiddenPaths, owner)
	if err != nil {
		return out, err
	}
	if owner {
		a, _ := recipes.Lookup(plan.Recipe.Name)
		b := a.Budget.Clamp()
		plan.Owner, plan.MaxChangedLines, plan.Recipe.MaxFiles, plan.Recipe.MaxPatchBytes, plan.Recipe.MaxGenerated, plan.Recipe.MaxTurns = true, b.Lines, b.Files, b.Bytes, b.GeneratedBytes, b.Turns
	} else if in.Owner {
		a, _ := recipes.Lookup(plan.Recipe.Name)
		plan.Recipe.MaxGenerated = a.Budget.Clamp().GeneratedBytes
	}
	if plan.Recipe.Name == "config" {
		plan.Recipe.AllowedPaths = botConfigPaths(forgeProvider)
	}
	if resolved.Policy.Limits.ChangedFiles != nil {
		plan.Recipe.MaxFiles = min(plan.Recipe.MaxFiles, int(min(int64(plan.Recipe.MaxFiles), *resolved.Policy.Limits.ChangedFiles)))
	}
	if resolved.Policy.Limits.ChangedLines != nil {
		plan.MaxChangedLines = int(min(int64(plan.MaxChangedLines), *resolved.Policy.Limits.ChangedLines))
	}
	authority, _ := json.Marshal([]any{resolved.Hash, modelConnection.ID, modelConnection.Version, route, spec, poolVersion, in.RunnerPoolID, f.ID, f.Version, f.EvidenceDigest, attempts})
	plan.AuthorityHash = hashBytes(authority)
	plan.Digest = planDigest(plan)
	context := ExecutionContext{MaxAttempts: attempts, Plan: plan, Repository: ref, BaselineRepository: baselineRef, ConnectionID: f.Evidence.ConnectionID, ConnectionVersion: f.Evidence.ConnectionVersion, Model: modelConnection.Settings.Model, MaxOutputTokens: int(min(route.MaxOutputTokens, 131072)), TurnTimeoutMS: min(route.MaxMilliseconds, model.MaxTurnTimeout.Milliseconds()), CustomProfile: spec, Finding: f, PolicyHash: resolved.Hash, PriorFeedback: priorFeedback}
	if spec != nil {
		context.MaxOutputTokens = 0
		context.TurnTimeoutMS = int64(spec.MaxWallSeconds) * 1000
	}
	if replacement {
		context.ReplacesBranch = followUp
	} else {
		context.FollowUpBranch = followUp
	}
	context.CILogs = s.ciLogs(ctx, org, f, check)
	if len(context.CILogs) > 0 || plan.Owner {
		context.OpenFixes, context.OpenFixFiles = s.openFixes(ctx, org, f.RepositoryID, followUp)
		context.RecentMerges = s.recentMerges(ctx, org, f.RepositoryID)
	}
	out.Context = context
	if !plan.Valid() {
		out.Blockers = append(out.Blockers, "Effective policy permits no source changes")
	}
	return out, nil
}
func (s *Service) Enqueue(ctx context.Context, session auth.Session, org string, in Input, request string) (Run, error) {
	return s.enqueue(ctx, session, org, in, request, "", nil)
}
func (s *Service) EnqueueCampaign(ctx context.Context, session auth.Session, org string, in Input, request, campaign string, admit func(context.Context, pgx.Tx, workflow.Task) error) (Run, error) {
	if !auth.ValidID(campaign) || admit == nil {
		return Run{}, auth.ErrInvalid
	}
	return s.enqueue(ctx, session, org, in, request, campaign, admit)
}
func (s *Service) enqueue(ctx context.Context, session auth.Session, org string, in Input, request, campaign string, admit func(context.Context, pgx.Tx, workflow.Task) error) (Run, error) {
	var out Run
	if len(in.IdempotencyKey) < 1 || len(in.IdempotencyKey) > 150 || len(in.PlanDigest) != 64 {
		return out, auth.ErrInvalid
	}
	var existing string
	err := s.auth.WithActor(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		var repo string
		err := tx.QueryRow(ctx, `SELECT t.id::text,t.repository_id::text FROM workflow_tasks t JOIN repair_runs r ON r.org_id=t.org_id AND r.task_id=t.id WHERE t.org_id=$1 AND t.idempotency_key=$2`, org, "repair/"+in.IdempotencyKey).Scan(&existing, &repo)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !manage(a, repo) {
			return auth.ErrForbidden
		}
		previous, err := loadRun(ctx, tx, org, existing)
		if err != nil {
			return err
		}
		if previous.Context.Request != in {
			return auth.ErrConflict
		}
		return nil
	})
	if err != nil {
		return out, err
	}
	if existing != "" {
		return s.Get(ctx, session, org, existing)
	}
	preview, err := s.Preview(ctx, session, org, in)
	if err != nil {
		return out, err
	}
	if len(preview.Blockers) > 0 || preview.Context.Plan.Digest != in.PlanDigest {
		return out, auth.ErrConflict
	}
	c := preview.Context
	c.Request = in
	task, err := s.workflow.EnqueuePrepared(ctx, session, org, workflow.EnqueueInput{CampaignID: campaign, RepositoryID: c.Finding.RepositoryID, Recipe: c.Plan.Recipe.Name, RecipeVersion: c.Plan.Recipe.Version, TargetBranch: c.Finding.Evidence.TargetBranch, ModelConnectionID: in.ModelConnectionID, ModelRoute: in.ModelRoute, RunnerPoolID: in.RunnerPoolID, PolicyHash: c.PolicyHash, IdempotencyKey: "repair/" + in.IdempotencyKey, MaxAttempts: c.MaxAttempts}, request, func(ctx context.Context, tx pgx.Tx, t workflow.Task) error {
		if admit != nil {
			if err := admit(ctx, tx, t); err != nil {
				return err
			}
		}
		f, err := discovery.PrepareRepairTx(ctx, tx, org, in.FindingID, in.FindingVersion)
		if err != nil {
			return err
		}
		if f.EvidenceDigest != c.Finding.EvidenceDigest {
			return discovery.ErrStale
		}
		checkpoint, err := priorCheckpointTx(ctx, tx, org, c)
		if err != nil {
			return err
		}
		var progress []byte
		if checkpoint != nil {
			c.StartingProgressDigest = checkpoint.ProgressDigest()
			progress, err = json.Marshal(checkpoint)
			if err != nil {
				return err
			}
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO repair_runs(org_id,task_id,repository_id,finding_id,requested_by,finding_version,finding_digest,context,checkpoint) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, org, t.ID, t.RepositoryID, f.ID, session.User.ID, f.Version, f.EvidenceDigest, raw, progress); err != nil {
			return err
		}
		return discovery.BindRepairTx(ctx, tx, f, t.ID)
	})
	if err != nil {
		return out, err
	}
	out, err = s.Get(ctx, session, org, task.ID)
	if err == nil && out.Context.Request != in {
		return Run{}, auth.ErrConflict
	}
	return out, err
}
func (s *Service) ciLogs(ctx context.Context, org string, f discovery.Finding, check func(context.Context, pgx.Tx, connections.Connection) error) []CILog {
	logs := []CILog{}
	for _, c := range f.Evidence.Checks {
		if c.Conclusion == "missing" && len(logs) < 3 {
			logs = append(logs, CILog{Name: c.Name, Log: "This check passes on the target branch but did not run or pass on this pull request. Restore it; the change must keep every existing CI check."})
			continue
		}
		name := strings.ToLower(c.Name)
		if len(logs) == 3 || c.Conclusion != "failure" && c.Conclusion != "failed" && c.Conclusion != "timed_out" || name == "dependabot" || name == "renovate" {
			continue
		}
		repo := f.Evidence.Change
		ref := forge.RepoRef{}
		if repo != nil {
			ref = repo.Repository
		}
		if ref.NativeID == "" {
			if err := s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
				return tx.QueryRow(ctx, `SELECT native_id,name FROM repositories WHERE org_id=$1 AND id=$2`, org, f.RepositoryID).Scan(&ref.NativeID, &ref.FullName)
			}); err != nil {
				continue
			}
		}
		result, err := s.reader.Read(ctx, org, f.Evidence.ConnectionID, privateconnector.Operation{ID: domain.NewID(), Kind: privateconnector.ForgeCheckLog, CheckLog: &privateconnector.CheckLogArgs{Repository: ref, CheckID: c.ID}}, check)
		if err != nil || result.Log == "" {
			continue
		}
		logs = append(logs, CILog{Name: c.Name, URL: c.URL, Log: result.Log})
	}
	return logs
}

func (s *Service) recentMerges(ctx context.Context, org, repository string) []string {
	merges := []string{}
	_ = s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT coalesce(native_change->>'id',''),branch,coalesce(report->>'reason','') FROM repair_runs WHERE org_id=$1 AND repository_id=$2 AND native_change->>'state'='merged' AND post_merge_since>clock_timestamp()-interval '48 hours' ORDER BY post_merge_since DESC LIMIT 10`, org, repository)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, branch, reason string
			if rows.Scan(&id, &branch, &reason) == nil {
				merges = append(merges, bounded("#"+id+" "+branch+": "+reason))
			}
		}
		return rows.Err()
	})
	return merges
}

func (s *Service) openFixes(ctx context.Context, org, repository, exclude string) ([]string, []map[string]string) {
	fixes, files := []string{}, []map[string]string{}
	_ = s.db.Tenant(ctx, org, "", func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.branch,coalesce(r.report->>'reason',''),coalesce(r.report->'dependencies','[]')::text,coalesce(r.report->'patches','[]'),EXISTS(SELECT 1 FROM maintenance_findings f WHERE f.org_id=r.org_id AND f.repository_id=r.repository_id AND f.source='forge_change' AND f.source_id=r.native_change->>'id' AND f.state='open') FROM repair_runs r WHERE r.org_id=$1 AND r.repository_id=$2 AND r.state='published' AND r.bot_revalidation_state NOT IN ('merged','closed') AND r.branch<>$3 AND NOT EXISTS(SELECT 1 FROM inventory_changes c WHERE c.org_id=r.org_id AND c.repository_id=r.repository_id AND c.snapshot->>'id'=r.native_change->>'id' AND c.snapshot->>'state'<>'open') ORDER BY r.created_at DESC LIMIT 20`, org, repository, exclude)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var branch, reason, deps string
			var raw []byte
			var failing bool
			var patches []sandbox.Patch
			if rows.Scan(&branch, &reason, &deps, &raw, &failing) != nil || json.Unmarshal(raw, &patches) != nil {
				continue
			}
			if failing {
				fixes = append(fixes, bounded(branch+" (CI failing): "+reason+" "+deps))
				continue
			}
			fixes = append(fixes, bounded(branch+": "+reason+" "+deps))
			files = append(files, patchHashes(patches))
		}
		return rows.Err()
	})
	return fixes, files
}

func loadRun(ctx context.Context, tx pgx.Tx, org, id string) (Run, error) {
	var out Run
	var body, report, checks, change, artifactIDs, checkpoint []byte
	err := tx.QueryRow(ctx, `SELECT context,report,state,version,updated_at,branch,candidate_sha,candidate_checks,native_change,candidate_artifacts,checkpoint FROM repair_runs WHERE org_id=$1 AND task_id=$2`, org, id).Scan(&body, &report, &out.State, &out.Version, &out.UpdatedAt, &out.Branch, &out.CandidateSHA, &checks, &change, &artifactIDs, &checkpoint)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrRunNotFound
	}
	if err != nil {
		return out, err
	}
	if err = json.Unmarshal(body, &out.Context); err != nil {
		return out, err
	}
	if len(report) > 0 {
		err = json.Unmarshal(report, &out.Report)
	}
	if len(checks) > 0 {
		if e := json.Unmarshal(checks, &out.CandidateChecks); e != nil {
			return out, e
		}
	}
	if len(change) > 0 {
		if e := json.Unmarshal(change, &out.Change); e != nil {
			return out, e
		}
	}
	if e := json.Unmarshal(artifactIDs, &out.CandidateArtifacts); e != nil {
		return out, e
	}
	if len(checkpoint) > 0 {
		if e := json.Unmarshal(checkpoint, &out.Checkpoint); e != nil {
			return out, e
		}
	}
	out.Context.NativeHeadSHA = out.CandidateSHA
	return out, err
}
func (s *Service) Get(ctx context.Context, session auth.Session, org, id string) (Run, error) {
	var out Run
	t, err := s.workflow.Get(ctx, session, org, id)
	if err != nil {
		return out, err
	}
	err = s.auth.WithActor(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		if !auth.CanReadRepository(a, t.RepositoryID) {
			return auth.ErrForbidden
		}
		var err error
		out, err = loadRun(ctx, tx, org, id)
		return err
	})
	out.Task = t
	return out, err
}
func (s *Service) Baseline(ctx context.Context, session auth.Session, org, repo string) (*Run, error) {
	if !auth.ValidID(repo) {
		return nil, auth.ErrInvalid
	}
	var id string
	err := s.auth.WithActor(ctx, session, org, func(tx pgx.Tx, a domain.Actor) error {
		if !auth.CanReadRepository(a, repo) {
			return auth.ErrForbidden
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM repositories WHERE org_id=$1 AND id=$2 AND accessible)`, org, repo).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return auth.ErrForbidden
		}
		err := tx.QueryRow(ctx, `SELECT r.task_id::text FROM repair_runs r JOIN workflow_tasks t ON t.org_id=r.org_id AND t.id=r.task_id WHERE r.org_id=$1 AND t.repository_id=$2 ORDER BY t.created_at DESC,t.id DESC LIMIT 1`, org, repo).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil || id == "" {
		return nil, err
	}
	out, err := s.Get(ctx, session, org, id)
	return &out, err
}
func (s *Service) Context(ctx context.Context, credential string) (ExecutionContext, error) {
	var out ExecutionContext
	err := s.runners.WithJob(ctx, credential, "repair.source", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
		r, err := loadRun(ctx, tx, l.OrgID, l.TaskID)
		if err != nil {
			return err
		}
		if r.Context.PolicyHash != t.PolicyHash {
			return workflow.ErrPolicy
		}
		out = r.Context
		return nil
	})
	return out, err
}
func (s *Service) Snapshot(ctx context.Context, credential, sha string) (sandbox.Snapshot, error) {
	var out sandbox.Snapshot
	c, err := s.Context(ctx, credential)
	if err != nil {
		return out, err
	}
	if sha != c.Plan.BaselineSHA && sha != c.Plan.TargetSHA && sha != c.NativeHeadSHA {
		return out, auth.ErrForbidden
	}
	ref := c.Repository
	if sha == c.Plan.BaselineSHA {
		ref = c.BaselineRepository
	}
	authorize := func(ctx context.Context, tx pgx.Tx, connection connections.Connection) error {
		if connection.ID != c.ConnectionID || connection.Version != c.ConnectionVersion {
			return auth.ErrConflict
		}
		return s.runners.WithJobTx(ctx, tx, credential, "repair.source", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
			if t.RepositoryID != c.Finding.RepositoryID || t.OrgID != c.Finding.OrgID || t.PolicyHash != c.PolicyHash {
				return auth.ErrForbidden
			}
			return nil
		})
	}
	return source.Fetch(ctx, s.reader.SourceReader(c.Finding.OrgID, c.ConnectionID, authorize), ref, sha)
}
func (s *Service) SaveReport(ctx context.Context, credential string, in Report) (Run, error) {
	var out Run
	in.Diff = ""
	in.BehaviourArtifacts = slices.DeleteFunc(in.BehaviourArtifacts, func(e BehaviourArtifact) bool {
		checks := map[string][]CheckResult{"baseline": in.Baseline, "candidate": in.Candidate, "target": in.Target, "reproduction": in.Reproduction}[e.Stage]
		return !slices.ContainsFunc(checks, func(check CheckResult) bool { return check.OutputSHA256 == e.CheckSHA256 })
	})
	raw, err := json.Marshal(in)
	if err != nil || len(raw) > MaxReportBytes || len(in.Reason) > 64<<10 {
		return out, auth.ErrInvalid
	}
	if len(in.Reason) > 2000 {
		in.Reason = clip(in.Reason, 1997)
	}
	raw, err = json.Marshal(in)
	if err != nil {
		return out, auth.ErrInvalid
	}
	ci, owner := in.Mode == "ci", in.Mode == "owner"
	if in.Mode != "" && !ci && !owner || len(in.Dependencies) > maxCheckpointDependencies || !owner && len(in.Dependencies) > 10 {
		return out, auth.ErrInvalid
	}
	for _, u := range in.Dependencies {
		if !u.Valid() {
			return out, auth.ErrInvalid
		}
	}
	var original map[string][]byte
	if in.State == "validated" || in.State == "unverified" {
		c, err := s.Context(ctx, credential)
		if err != nil {
			return out, err
		}
		sha := c.Plan.BaselineSHA
		if ci {
			if len(c.CILogs) == 0 {
				return out, ErrValidation
			}
			sha = c.Plan.TargetSHA
		}
		if owner != c.Plan.Owner {
			return out, ErrValidation
		}
		if owner {
			sha = c.Plan.TargetSHA
		}
		snapshot, err := s.Snapshot(ctx, credential, sha)
		if err != nil {
			return out, err
		}
		original, err = Files(snapshot)
		if err != nil {
			return out, err
		}
		if owner && CheckOwnerPatch(c.Plan, original, in.Patches) != nil || ci && CheckCIPatch(c.Plan, original, in.Patches, in.Dependencies) != nil || !ci && !owner && CheckPatch(c.Plan, original, in.Patches) != nil {
			return out, ErrPatch
		}
		in.Diff = SourceDiff(original, in.Patches)
		in.ChangedLines = PatchLines(original, sourcePatches(c.Plan, in.Patches))
		raw, err = json.Marshal(in)
		if err != nil || len(raw) > MaxReportBytes {
			return out, auth.ErrInvalid
		}
	}
	err = s.runners.WithJob(ctx, credential, "repair.report", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
		current, err := loadRun(ctx, tx, l.OrgID, l.TaskID)
		if err != nil {
			return err
		}
		if current.Report != nil {
			previous, _ := json.Marshal(current.Report)
			if string(previous) == string(raw) {
				current.Task = t
				out = current
				return nil
			}
		}
		p := current.Context.Plan
		if in.PlanDigest != p.Digest || in.Turns < 0 || in.Turns > p.Recipe.MaxTurns || len(in.Reason) > 2000 || len(in.Artifacts) > 100 || len(in.BehaviourArtifacts) > 32 {
			return auth.ErrInvalid
		}
		superseded, reviewed := in.Disposition == "superseded", in.Disposition == "reviewed"
		if reviewed && (in.State != "handoff" || !owner || !p.Recipe.ReadOnly || len(in.Patches) != 0 || len(in.Dependencies) != 0 || len(in.Findings) > maxReviewFindings || slices.ContainsFunc(in.Findings, func(f ReviewFinding) bool { return !f.Valid() })) {
			return auth.ErrInvalid
		}
		if in.Disposition != "" && !superseded && !reviewed || superseded && (in.State != "handoff" || !owner || !current.Context.Request.Owner || !p.Owner || !(ConflictFinding(current.Context.Finding) && strings.HasPrefix(in.Reason, "Obsolete:") || current.Context.Finding.Source == "repository_review" && Healthy(in.Baseline) && strings.HasPrefix(in.Reason, "Not reproducible:")) || len(in.Patches) != 0 || len(in.Dependencies) != 0) {
			return auth.ErrInvalid
		}
		if in.State == "validated" {
			if RequiresReproduction(current.Context.Finding) && (!BehaviourFixed(p, in.Reproduction, in.Candidate) || !BehaviourFixed(p, in.Reproduction, in.Target)) {
				return ErrValidation
			}
			if t.State != domain.TaskValidating || !ci && !owner && !Reproduced(in.Baseline) || !Verified(p, in.Baseline, in.Candidate) || !Verified(p, in.Baseline, in.Target) || len(in.Patches) == 0 {
				return ErrValidation
			}
		} else if in.State == "unverified" {
			if !owner || t.State != domain.TaskValidating || len(in.Patches) == 0 || !ProposalReady(p, in.Baseline, in.Candidate) || !ProposalReady(p, in.Baseline, in.Target) {
				return ErrValidation
			}
		} else if in.State != "handoff" {
			return auth.ErrInvalid
		}
		for _, id := range in.Artifacts {
			if !auth.ValidID(id) {
				return auth.ErrInvalid
			}
			var exists bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE org_id=$1 AND id=$2 AND task_id=$3 AND repository_id=$4 AND attempt_id=$5 AND expires_at>clock_timestamp())`, l.OrgID, id, l.TaskID, l.RepositoryID, l.AttemptID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return auth.ErrForbidden
			}
		}

		for _, evidence := range in.BehaviourArtifacts {
			if !slices.Contains(in.Artifacts, evidence.ID) || !slices.Contains([]string{"baseline", "candidate", "target", "reproduction"}, evidence.Stage) || !slices.Contains([]string{"image/png", "image/jpeg", "application/zip"}, evidence.MediaType) {
				return ErrValidation
			}
			var bound bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE org_id=$1 AND task_id=$2 AND attempt_id=$3 AND id=$4 AND name=$5 AND media_type=$6 AND sha256=$7 AND expires_at>clock_timestamp())`, l.OrgID, l.TaskID, l.AttemptID, evidence.ID, evidence.Name, evidence.MediaType, evidence.SHA256).Scan(&bound); err != nil {
				return err
			}
			if !bound {
				return ErrValidation
			}
		}
		for _, group := range [][]CheckResult{in.Baseline, in.Candidate, in.Target, in.Reproduction} {
			for _, check := range group {
				var bound bool
				if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE org_id=$1 AND task_id=$2 AND attempt_id=$3 AND id=ANY($4::uuid[]) AND sha256=$5 AND expires_at>clock_timestamp())`, l.OrgID, l.TaskID, l.AttemptID, in.Artifacts, check.OutputSHA256).Scan(&bound); err != nil {
					return err
				}
				if !bound {
					return ErrValidation
				}
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE repair_runs SET state=$3,report=$4,checkpoint=CASE WHEN $3 IN ('validated','unverified') THEN NULL ELSE checkpoint END,version=version+1,updated_at=clock_timestamp() WHERE org_id=$1 AND task_id=$2 AND state IN ('queued','handoff')`, l.OrgID, l.TaskID, in.State, raw)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return auth.ErrConflict
		}
		if reviewed {
			if err = s.recordReview(ctx, tx, l, current, in); err != nil {
				return err
			}
		} else if superseded {
			var version int64
			if err = tx.QueryRow(ctx, `UPDATE maintenance_findings SET state='resolved',reason=$4,version=version+1 WHERE org_id=$1 AND id=$2 AND state='open' AND evidence_digest=$3 RETURNING version`, l.OrgID, current.Context.Finding.ID, current.Context.Finding.EvidenceDigest, in.Reason).Scan(&version); errors.Is(err, pgx.ErrNoRows) {
				return auth.ErrConflict
			} else if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE maintenance_repairs SET active=false WHERE org_id=$1 AND task_id=$2`, l.OrgID, l.TaskID); err != nil {
				return err
			}
			var actor string
			if err = tx.QueryRow(ctx, `SELECT requested_by::text FROM repair_runs WHERE org_id=$1 AND task_id=$2`, l.OrgID, l.TaskID).Scan(&actor); err != nil {
				return err
			}
			event, _ := json.Marshal(map[string]any{"version": version, "evidence_digest": current.Context.Finding.EvidenceDigest, "disposition": "superseded"})
			if _, err = tx.Exec(ctx, `INSERT INTO audit_events(id,org_id,actor_id,action,object_id,request_id,data,repository_id) VALUES($1,$2,$3,'finding.resolved',$4,$5,$6,$7)`, domain.NewID(), l.OrgID, actor, current.Context.Finding.ID, l.TaskID, event, l.RepositoryID); err != nil {
				return err
			}
			if err = workflow.EmitTx(ctx, tx, domain.Event{OrgID: l.OrgID, RepositoryID: l.RepositoryID, Type: "finding.resolved", AggregateType: "finding", AggregateID: current.Context.Finding.ID, AggregateVersion: version, RequestID: l.TaskID, DataVersion: 1, Data: event}); err != nil {
				return err
			}
		} else if in.State == "handoff" {
			resumable := in.Mode == "owner" && current.Context.Request.Owner && p.Owner && (current.Checkpoint == nil || current.Checkpoint.ValidFor(p)) && current.Branch == "" && current.CandidateSHA == "" && len(current.CandidateChecks) == 0 && current.Change == nil && len(current.CandidateArtifacts) == 0
			if !resumable {
				if _, err = tx.Exec(ctx, `UPDATE maintenance_repairs SET active=false WHERE org_id=$1 AND task_id=$2 AND NOT EXISTS(SELECT 1 FROM workflow_outbox WHERE org_id=$1 AND task_id=$2 AND state IN ('dispatching','unknown')) AND NOT EXISTS(SELECT 1 FROM model_turns WHERE org_id=$1 AND task_id=$2 AND state IN ('dispatched','unknown'))`, l.OrgID, l.TaskID); err != nil {
					return err
				}
			}
		}
		out, err = loadRun(ctx, tx, l.OrgID, l.TaskID)
		out.Task = t
		return err
	})
	return out, err
}

func (s *Service) JobRun(ctx context.Context, credential string) (Run, error) {
	var out Run
	err := s.runners.WithJob(ctx, credential, "repair.source", func(tx pgx.Tx, l workflow.Lease, t workflow.Task) error {
		var err error
		out, err = loadRun(ctx, tx, l.OrgID, l.TaskID)
		out.Task = t
		return err
	})
	if err == nil && out.Context.ValidationTaskID == "" {
		err = s.checkNative(ctx, credential, out, false)
	}
	return out, err
}
