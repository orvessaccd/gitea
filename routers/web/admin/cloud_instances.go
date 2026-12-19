// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	actions_model "gitea.dev/models/actions"
	"gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	cloudrunner_service "gitea.dev/services/cloudrunner"
	"gitea.dev/services/context"

	"xorm.io/builder"
)

var cloudInstanceStates = []string{
	"active", "history", cloudrunner.StateCreating, cloudrunner.StateBooting, cloudrunner.StateReady,
	cloudrunner.StateRunning, cloudrunner.StateReleasing, cloudrunner.StateReleased, cloudrunner.StateFailed,
}

type cloudInstanceOption struct {
	ID   int64
	Name string
}

type cloudInstanceView struct {
	Filter          cloudrunner.LeaseFilter
	State           string
	States          []string
	Filtered        bool
	Accounts, Pools []cloudInstanceOption
	PricingPoolID   int64
	Counts          map[string]int64
	Total           int64
	Rows            []cloudInstanceRow
}

// Keep cloud credentials, provisioning tokens and registration data out of the template.
type cloudInstanceRow struct {
	ID, JobID, TaskID, RunnerID                                  int64
	InstanceID, InstanceType, Region, Provider, Label            string
	Account, Pool, State, StateColor, Outcome, Reason, LastError string
	JobLink, RepoName                                            string
	Extended                                                     bool
	Created, Released, Deadline, NextTry                         int64
	Duration, BillingGroup                                       string
	TaskSeconds                                                  int64
	Charge, Procurement                                          cloudInstanceFees
	Egress, Limit, ReportState                                   string
	EgressLimited, EgressDenied                                  bool
	ReportedAt, FinalAt, MonitorAt                               int64
	MonitorState, ProviderEgress                                 string
}

type cloudInstanceFees struct {
	Total, Compute, Egress, HourlyRate, GBRate string
}

func (r cloudInstanceRow) ErrorKey() string {
	return "cloud_runner.instances.error." + strings.ReplaceAll(r.LastError, " ", "_")
}

func cloudInstanceFilters(ctx *context.Context) (*cloudInstanceView, error) {
	v := &cloudInstanceView{States: cloudInstanceStates, State: ctx.FormTrim("state")}
	f := &v.Filter
	f.Page, f.PageSize = max(ctx.FormInt("page"), 1), 20
	f.InstanceID = ctx.FormTrim("instance_id")
	if len(f.InstanceID) > 255 {
		return nil, util.ErrInvalidArgument
	}
	for key, dest := range map[string]*int64{"account": &f.AccountID, "pool": &f.PoolID, "job_id": &f.JobID} {
		if raw := ctx.FormTrim(key); raw != "" {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id <= 0 {
				return nil, util.ErrInvalidArgument
			}
			*dest = id
		}
	}
	switch v.State {
	case "active":
		f.Active = true
	case "history":
		f.History = true
	case "":
	default:
		if !slices.Contains(cloudInstanceStates, v.State) {
			return nil, util.ErrInvalidArgument
		}
		f.State = v.State
	}
	v.Filtered = v.State != "" || f.InstanceID != "" || f.AccountID != 0 || f.PoolID != 0 || f.JobID != 0
	return v, nil
}

func cloudInstanceCounts(ctx *context.Context) (map[string]int64, error) {
	var totals []struct {
		State string
		Total int64
	}
	err := db.GetEngine(ctx).Table(new(cloudrunner.Lease)).Select("state, COUNT(*) AS total").GroupBy("state").Find(&totals)
	if err != nil {
		return nil, err
	}
	counts := map[string]int64{"all": 0, "active": 0, "history": 0, "running": 0, "failed": 0}
	for _, t := range totals {
		counts[t.State] = t.Total
		counts["all"] += t.Total
		if t.State == cloudrunner.StateReleased || t.State == cloudrunner.StateFailed {
			counts["history"] += t.Total
		} else {
			counts["active"] += t.Total
		}
	}
	return counts, nil
}

func cloudInstanceGB(bytes int64) string {
	value := fmt.Sprintf("%d.%09d", bytes/quota.BillingGB, bytes%quota.BillingGB)
	return strings.TrimRight(strings.TrimRight(value, "0"), ".") + " GB"
}

func (r *cloudInstanceRow) loadEgress(l *cloudrunner.Lease, now int64) {
	r.EgressLimited, r.EgressDenied = l.EgressLimited, l.EgressDenied
	r.ReportedAt, r.FinalAt, r.MonitorAt = l.EgressReportedUnix, l.EgressFinalUnix, l.EgressMonitorUnix
	switch l.EgressMonitorState {
	case "complete", "partial":
		r.MonitorState = l.EgressMonitorState
		r.ProviderEgress = cloudInstanceGB(l.ProviderEgressBytes)
	case "denied", "missing", "unavailable":
		r.MonitorState = l.EgressMonitorState
	default:
		r.MonitorState = "none"
	}
	if l.EgressLimitBytes <= 0 {
		return
	}
	r.Limit = cloudInstanceGB(l.EgressLimitBytes)
	if r.ReportedAt > 0 || r.FinalAt > 0 || l.EgressBytes > 0 {
		r.Egress = cloudInstanceGB(l.EgressBytes)
	}
	switch {
	case r.FinalAt > 0:
		r.ReportState = "final"
	case cloudrunner_service.WaitingForEgressFinal(l, now):
		r.ReportState = "pending_final"
	case l.StoppedUnix > 0 || l.ReleasedUnix > 0 || l.State == cloudrunner.StateReleasing:
		r.ReportState = "no_final"
	case r.ReportedAt > 0:
		r.ReportState = "reported"
	default:
		r.ReportState = "pending"
	}
}

func (r *cloudInstanceRow) loadFees(l *cloudrunner.Lease, instanceSeconds int64) {
	// HourlyMicros already contains the purchase rate selected for this lease.
	price, err := cloudrunner.CloudEstimate(&cloudrunner.Pool{Currency: l.Currency, HourlyMicros: l.HourlyMicros}, false, cloudrunner.EstimateInput{
		InstanceSeconds: instanceSeconds, TaskSeconds: r.TaskSeconds, RetailHourlyMicros: l.BilledHourlyMicros,
		EgressBytes: l.EgressBytes, EgressCostPerGBMicros: l.EgressCostMicros, EgressPricePerGBMicros: l.EgressGBMicros,
	})
	if err != nil {
		return
	}
	yuan := func(micros int64) string { return "¥" + cloudrunner.FormatMicros(micros) }
	r.Procurement = cloudInstanceFees{
		Total: yuan(price.CloudCostMicros), Compute: yuan(price.ComputeCostMicros), HourlyRate: yuan(l.HourlyMicros),
	}
	if l.EgressCostMicros > 0 {
		r.Procurement.GBRate = yuan(l.EgressCostMicros)
		r.Procurement.Egress = yuan(price.EgressCostMicros)
	}
	if l.EgressLimitBytes > 0 || l.BilledHourlyMicros > 0 {
		r.Charge = cloudInstanceFees{
			Total: yuan(price.TargetMicros), Compute: yuan(price.ComputeChargeMicros), HourlyRate: yuan(l.BilledHourlyMicros),
			GBRate: yuan(l.EgressGBMicros), Egress: yuan(price.EgressChargeMicros),
		}
	}
}

func cloudInstanceRecord(l *cloudrunner.Lease, now int64) cloudInstanceRow {
	r := cloudInstanceRow{
		ID: l.ID, JobID: l.JobID, TaskID: l.TaskID, RunnerID: l.RunnerID,
		InstanceID: l.InstanceID, InstanceType: l.InstanceType, Region: l.Region, Provider: l.Provider, Label: l.Label,
		Extended: l.Extended, State: l.State, Reason: l.ReleaseReason, Outcome: l.Outcome, LastError: l.LastError,
		Created: l.CreatedUnix, Released: l.ReleasedUnix, Deadline: l.DeadlineUnix, NextTry: l.NextTryUnix,
		BillingGroup: l.BillingGroup,
	}
	switch l.State {
	case cloudrunner.StateReady, cloudrunner.StateRunning:
		r.StateColor = "green"
	case cloudrunner.StateFailed:
		r.StateColor = "red"
	case cloudrunner.StateCreating, cloudrunner.StateBooting:
		r.StateColor = "blue"
	case cloudrunner.StateReleasing:
		r.StateColor = "orange"
	}
	end := l.ReleasedUnix
	if end == 0 {
		end = now
	}
	seconds := max(end-l.CreatedUnix, 0)
	r.Duration = fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
	if l.StartedUnix > 0 {
		if l.StoppedUnix > 0 {
			end = min(end, l.StoppedUnix)
		}
		r.TaskSeconds = max(end-l.StartedUnix, 0)
	}
	r.loadEgress(l, now)
	r.loadFees(l, seconds)
	return r
}

// A lease may outlive its job or repository. Resolve only existing jobs and
// respect tenant access restrictions even when browsing the site dashboard.
func loadCloudInstanceJobs(ctx *context.Context, leases []*cloudrunner.Lease, rows []cloudInstanceRow) error {
	if len(leases) == 0 || !setting.Actions.Enabled || unit.TypeActions.UnitGlobalDisabled() {
		return nil
	}
	jobIDs, repoIDs := make([]int64, 0, len(rows)), make([]int64, 0, len(rows))
	for _, l := range leases {
		jobIDs = append(jobIDs, l.JobID)
		repoIDs = append(repoIDs, l.RepoID)
	}
	jobs := make(map[int64]*actions_model.ActionRunJob)
	if err := db.GetEngine(ctx).Join("INNER", "action_run", "action_run.id = action_run_job.run_id AND action_run.repo_id = action_run_job.repo_id").
		In("action_run_job.id", jobIDs).Select("action_run_job.id, action_run_job.run_id, action_run_job.repo_id, action_run_job.task_id").Find(&jobs); err != nil {
		return err
	}
	var repos repo_model.RepositoryList
	actionsRepos := builder.Select("repo_id").From("repo_unit").Where(builder.Eq{"repo_unit.type": unit.TypeActions})
	if err := db.GetEngine(ctx).Where(repo_model.AllowedOwnerRequestCond(ctx, ctx.Doer)).In("id", repoIDs).In("id", actionsRepos).
		Cols("id", "name", "owner_id", "owner_name").Find(&repos); err != nil {
		return err
	}
	if err := repos.LoadOwners(ctx); err != nil {
		return err
	}
	if err := ctx.LoadRepoWebPaths(repos); err != nil {
		return err
	}
	byID := make(map[int64]*repo_model.Repository, len(repos))
	for _, repo := range repos {
		byID[repo.ID] = repo
	}
	for i, l := range leases {
		job, repo := jobs[l.JobID], byID[l.RepoID]
		if job == nil || repo == nil || job.RepoID != l.RepoID || (l.TaskID != 0 && job.TaskID != l.TaskID) {
			continue
		}
		job.Run = &actions_model.ActionRun{ID: job.RunID, Repo: repo}
		task := actions_model.ActionTask{Job: job}
		rows[i].JobLink = task.GetRunJobLink()
		rows[i].RepoName = repo.FullName()
	}
	return nil
}

func cloudInstancesPage(ctx *context.Context) error {
	if !cloudAdmin(ctx) {
		return util.ErrPermissionDenied
	}
	v, err := cloudInstanceFilters(ctx)
	if err != nil {
		ctx.HTTPError(http.StatusBadRequest, ctx.Locale.TrString("cloud_runner.instances.invalid_filter"))
		return nil
	}
	v.Counts, err = cloudInstanceCounts(ctx)
	if err != nil {
		return err
	}
	accounts, _, err := cloudrunner.ListAccounts(ctx, 1, -1)
	if err != nil {
		return err
	}
	pools, _, err := cloudrunner.ListPools(ctx, 1, -1)
	if err != nil {
		return err
	}
	accountNames, poolNames := make(map[int64]string), make(map[int64]string)
	for _, a := range accounts {
		v.Accounts = append(v.Accounts, cloudInstanceOption{ID: a.ID, Name: a.Name})
		accountNames[a.ID] = a.Name
	}
	for _, p := range pools {
		v.Pools = append(v.Pools, cloudInstanceOption{ID: p.ID, Name: p.Name + " · " + p.Label})
		poolNames[p.ID] = p.Name
		if p.ID == v.Filter.PoolID {
			v.PricingPoolID = p.ID
		}
	}
	// Released leases survive deletion of their account or pool.
	if id := v.Filter.AccountID; id != 0 && accountNames[id] == "" {
		v.Accounts = append(v.Accounts, cloudInstanceOption{ID: id, Name: fmt.Sprintf("#%d", id)})
	}
	if id := v.Filter.PoolID; id != 0 && poolNames[id] == "" {
		v.Pools = append(v.Pools, cloudInstanceOption{ID: id, Name: fmt.Sprintf("#%d", id)})
	}
	leases, total, err := cloudrunner.ListLeases(ctx, v.Filter)
	if err != nil {
		return err
	}
	v.Total = total
	now := int64(timeutil.TimeStampNow())
	for _, l := range leases {
		row := cloudInstanceRecord(l, now)
		row.Account, row.Pool = accountNames[l.AccountID], poolNames[l.PoolID]
		if row.Account == "" {
			row.Account = fmt.Sprintf("#%d", l.AccountID)
		}
		if row.Pool == "" {
			row.Pool = fmt.Sprintf("#%d", l.PoolID)
		}
		v.Rows = append(v.Rows, row)
	}
	if err := loadCloudInstanceJobs(ctx, leases, v.Rows); err != nil {
		return err
	}
	ctx.Data["CloudInstances"] = v
	ctx.Data["Page"] = context.NewPagerBuilder(ctx).PerPageLimit(v.Filter.PageSize).CurPage(v.Filter.Page).TotalCount(total).Build()
	return nil
}
