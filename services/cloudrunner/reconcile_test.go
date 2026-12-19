// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	runnerv1 "gitea.dev/actionslib/runner/v1"
	actions_model "gitea.dev/models/actions"
	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/quota"
	repo_model "gitea.dev/models/repo"
	"gitea.dev/models/unit"
	"gitea.dev/models/unittest"
	actions_module "gitea.dev/modules/actions"
	"gitea.dev/modules/base"
	"gitea.dev/modules/runnercloud"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/test"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"
	actions_service "gitea.dev/services/actions"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

type fakeProvider struct {
	launch                     runnercloud.Launch
	vm                         runnercloud.Instance
	createErr, terminateErr    error
	created, found, terminated int
	timers                     []time.Time
	onCreate                   func(runnercloud.Launch)
}

func (p *fakeProvider) Create(ctx context.Context, launch runnercloud.Launch) (string, error) {
	p.created++
	p.launch = launch
	p.vm = runnercloud.Instance{ID: "i-test", Name: launch.Name, State: "running"}
	if p.onCreate != nil {
		p.onCreate(launch)
	}
	if p.createErr != nil {
		return "", p.createErr
	}
	return p.vm.ID, nil
}

func (p *fakeProvider) Describe(ctx context.Context, region, id string) (runnercloud.Instance, error) {
	return p.vm, nil
}

func (p *fakeProvider) Find(ctx context.Context, region, name, token string) (runnercloud.Instance, error) {
	p.found++
	if name != p.launch.Name || token != p.launch.Token {
		return runnercloud.Instance{}, errors.New("wrong lookup key")
	}
	return p.vm, nil
}

func (p *fakeProvider) SetRelease(ctx context.Context, region, id, name string, at time.Time) error {
	p.timers = append(p.timers, at)
	return nil
}

func (p *fakeProvider) Terminate(ctx context.Context, region, id, name string) error {
	if name != p.launch.Name || id != p.vm.ID {
		return errors.New("wrong machine")
	}
	p.terminated++
	if p.terminateErr != nil {
		return p.terminateErr
	}
	p.vm = runnercloud.Instance{State: "missing"}
	return nil
}

func (p *fakeProvider) Price(context.Context, runnercloud.Spec) (runnercloud.Quote, error) {
	panic("unexpected price request")
}

type fixture struct {
	controller
	now   time.Time
	cloud *fakeProvider
	pool  *cloud_model.Pool
	job   *actions_model.ActionRunJob
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	t.Cleanup(test.MockVariableValue(&setting.AppURL, "https://git.test/code/"))
	t.Cleanup(test.MockVariableValue(&setting.Actions.Enabled, true))
	t.Cleanup(test.MockVariableValue(&setting.Actions.EndlessTaskTimeout, 3*time.Hour))
	t.Cleanup(test.MockVariableValue(&actions_service.EmitJobsIfReadyByRun, func(int64) error { return nil }))
	f := &fixture{now: time.Now().Truncate(time.Second), cloud: &fakeProvider{}}
	f.controller = controller{now: func() time.Time { return f.now }, provider: func(context.Context, *cloud_model.Account) (runnercloud.Provider, error) { return f.cloud, nil }}
	t.Cleanup(timeutil.MockSet(f.now))
	acct := &cloud_model.Account{Name: "mock", Provider: runnercloud.Aliyun, Enabled: true, Revision: 1}
	require.NoError(t, db.Insert(ctx, acct))
	f.pool = &cloud_model.Pool{
		AccountID: acct.ID, Name: "test pool", Label: "cloud-test", Region: "cn-shanghai", Zone: "cn-shanghai-a",
		Image: "m-image", InstanceType: "ecs.g7.large", VPC: "vpc-test", Subnet: "vsw-test", SecurityGroup: "sg-test",
		DiskType: "cloud_essd", DiskGiB: 40, JobImage: "ubuntu:24.04", MaxConcurrent: 1, Enabled: true,
		Currency: "CNY", HourlyMicros: 3600000, LongHourlyMicros: 7200000, PriceMode: "markup", MarkupBPS: 1000, AllowLong: true,
		BandwidthMbps: 8, EgressCostMicros: 250000,
	}
	require.NoError(t, cloud_model.SavePool(ctx, f.pool))
	run := &actions_model.ActionRun{
		Title: "cloud test", RepoID: 1, OwnerID: 2, WorkflowID: "test.yaml", Index: 98791,
		TriggerUserID: 2, Ref: "refs/heads/master", CommitSHA: "c2d72f548424103f01ee1dc02889c1e2bff816b0",
		Event: "schedule", TriggerEvent: "schedule", ScheduleID: 1, Status: actions_model.StatusWaiting,
	}
	require.NoError(t, db.Insert(ctx, run, &repo_model.RepoUnit{RepoID: 1, Type: unit.TypeActions}))
	f.job = &actions_model.ActionRunJob{
		RunID: run.ID, RepoID: run.RepoID, OwnerID: run.OwnerID, CommitSHA: run.CommitSHA, Name: "build", JobID: "build", Attempt: 1,
		Status: actions_model.StatusWaiting, RunsOn: []string{f.pool.Label},
		WorkflowPayload: []byte("on: push\njobs:\n  build:\n    runs-on: cloud-test\n    steps:\n      - run: echo hello\n"),
	}
	require.NoError(t, actions_model.InsertRunJob(ctx, f.job))
	return f
}

func (f *fixture) tick(t *testing.T, d time.Duration) {
	t.Helper()
	f.now = f.now.Add(d)
	timeutil.MockSet(f.now)
	require.NoError(t, f.reconcile(t.Context()))
}

func (f *fixture) lease(t *testing.T) *cloud_model.Lease {
	t.Helper()
	l, err := cloud_model.GetLeaseByJob(t.Context(), f.job.ID)
	require.NoError(t, err)
	return l
}

func (f *fixture) egressToken(t *testing.T) string {
	t.Helper()
	match := regexp.MustCompile("Authorization: Bearer ([0-9a-f]{64})").FindStringSubmatch(string(f.cloud.launch.UserData))
	require.Len(t, match, 2)
	token := match[1]
	l := f.lease(t)
	assert.NotEqual(t, l.RegistrationHash, l.EgressTokenHash)
	require.Equal(t, l.EgressTokenHash, base.EncodeSha256(token))
	return token
}

func TestCloudRunnerLifecycle(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	var runner *actions_model.ActionRunner
	// Registration can commit before the provider returns an instance ID.
	f.cloud.onCreate = func(launch runnercloud.Launch) {
		require.False(t, db.InTransaction(ctx))
		assert.Equal(t, cloud_model.StateCreating, f.lease(t).State)
		token := regexp.MustCompile("cloud_[0-9a-f]{64}").Find(launch.UserData)
		require.NotEmpty(t, token)
		stop, reportErr := cloud_model.ReportEgress(ctx, f.egressToken(t), cloud_model.EgressReport{})
		require.NoError(t, reportErr)
		require.False(t, stop)
		var err error
		runner, err = actions_model.RegisterCloudRunner(ctx, string(token), "v1", true)
		require.NoError(t, err)
	}
	f.tick(t, 0)
	l := f.lease(t)
	require.Equal(t, cloud_model.StateReady, l.State)
	assert.Equal(t, runner.ID, l.RunnerID)
	assert.Empty(t, l.RegistrationHash)
	assert.Equal(t, "i-test", l.InstanceID)
	assert.Regexp(t, "^gitea-ci-[0-9a-f]{32}$", l.Name)
	assert.True(t, f.cloud.launch.Spot)
	assert.Equal(t, f.now.Add(time.Hour), f.cloud.launch.ReleaseAt)
	assert.EqualValues(t, 4620000+250000, l.ReservedMicros)
	assert.EqualValues(t, 1000, l.MultiplierMilli)
	assert.EqualValues(t, 3960000, l.BilledHourlyMicros)
	assert.EqualValues(t, 250000, l.EgressCostMicros)
	assert.EqualValues(t, quota.CNYUnit, l.EgressGBMicros)
	assert.EqualValues(t, quota.BillingGB, l.EgressLimitBytes)
	assert.True(t, l.PublicEgress)
	f.tick(t, time.Minute)
	assert.Equal(t, 1, f.cloud.created)

	task, _, err := actions_model.CreateTaskForRunner(ctx, runner)
	require.NoError(t, err)
	require.NotNil(t, task)
	f.tick(t, time.Second)
	l = f.lease(t)
	require.Equal(t, cloud_model.StateRunning, l.State)
	require.Len(t, f.cloud.timers, 1)
	assert.Equal(t, l.DeadlineUnix+120, f.cloud.timers[0].Unix())
	assert.EqualValues(t, 3600, l.DeadlineUnix-l.StartedUnix)
	f.tick(t, time.Second)
	assert.Len(t, f.cloud.timers, 1)

	_, err = actions_model.UpdateTaskByState(ctx, runner.ID, &runnerv1.TaskState{Id: task.ID, Result: runnerv1.Result_RESULT_SUCCESS})
	require.NoError(t, err)
	require.NoError(t, cloud_model.SetAccountEnabled(ctx, l.AccountID, 1, false))
	setting.Actions.Enabled = false
	f.tick(t, time.Second)
	assert.Zero(t, f.cloud.terminated)
	assert.True(t, WaitingForEgressFinal(f.lease(t), f.now.Unix()))
	_, err = cloud_model.ReportEgress(ctx, f.egressToken(t), cloud_model.EgressReport{Final: true, Bytes: 1000000})
	require.NoError(t, err)
	f.tick(t, time.Second)
	assert.Equal(t, 1, f.cloud.terminated)
	_, err = actions_model.GetRunnerByID(ctx, runner.ID)
	assert.ErrorIs(t, err, util.ErrNotExist)
	assert.Equal(t, cloud_model.StateReleasing, f.lease(t).State)
	f.tick(t, 20*time.Second)
	f.tick(t, time.Minute)
	l = f.lease(t)
	assert.Equal(t, cloud_model.StateReleased, l.State)
	assert.Equal(t, cloud_model.ReasonCompleted, l.ReleaseReason)
	assert.Equal(t, (l.ReleasedUnix-l.CreatedUnix)*1000+250, l.AccruedMicros)
	assert.EqualValues(t, 1000000, l.EgressBytes)
	assert.Empty(t, l.EgressTokenHash)
	f.tick(t, time.Minute)
	assert.Equal(t, 1, f.cloud.terminated)
}

func TestCloudRunnerLostResponseAndCleanup(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.cloud.createErr = errors.New("confidential create payload")
	err := f.reconcile(ctx)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "confidential")
	l := f.lease(t)
	assert.Empty(t, l.InstanceID)
	assert.NotContains(t, l.LastError, "confidential")
	assert.Equal(t, cloud_model.StateCreating, l.State)
	f.tick(t, 20*time.Second)
	l = f.lease(t)
	assert.Equal(t, cloud_model.StateBooting, l.State)
	assert.Equal(t, "i-test", l.InstanceID)
	assert.Equal(t, 1, f.cloud.found)
	assert.Equal(t, 1, f.cloud.created)

	// Boot timeout, failed termination, restart and retry.
	f.cloud.terminateErr = errors.New("confidential terminate payload")
	f.now = f.now.Add(registerWindow)
	timeutil.MockSet(f.now)
	err = f.reconcile(ctx)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "confidential")
	l = f.lease(t)
	assert.Equal(t, "registration_timeout", l.ReleaseReason)
	assert.Equal(t, cloud_model.StateReleasing, l.State)
	assert.Empty(t, l.RegistrationHash)
	assert.NotContains(t, l.LastError, "confidential")
	assert.Equal(t, 1, f.cloud.terminated)
	f.tick(t, time.Second)
	assert.Equal(t, 1, f.cloud.terminated)
	f.cloud.terminateErr = nil
	f.tick(t, time.Minute)
	f.tick(t, time.Minute)
	f.tick(t, time.Minute)
	assert.Equal(t, cloud_model.StateFailed, f.lease(t).State)
	assert.Equal(t, 2, f.cloud.terminated)
	job, err := actions_model.GetRunJobByRepoAndID(ctx, f.job.RepoID, f.job.ID)
	require.NoError(t, err)
	assert.Equal(t, actions_model.StatusFailure, job.Status)
}

func TestCloudRunnerAdmission(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.pool.MonthlyBudgetMicros = 1
	require.NoError(t, cloud_model.SavePool(ctx, f.pool))
	f.tick(t, 0)
	assert.Zero(t, f.cloud.created)
	f.pool.MonthlyBudgetMicros = 0
	require.NoError(t, cloud_model.SavePool(ctx, f.pool))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "runner_seconds", Mode: "hard", Limit: 0}, "test policy"))
	f.tick(t, 0)
	assert.Zero(t, f.cloud.created)
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "runner_seconds", Mode: "hard", Limit: 120}, "test policy"))
	_, err := db.Exec(ctx, "UPDATE action_run SET need_approval = ? WHERE id = ?", true, f.job.RunID)
	require.NoError(t, err)
	f.tick(t, 0)
	assert.Zero(t, f.cloud.created)
	_, err = db.Exec(ctx, "UPDATE action_run SET need_approval = ? WHERE id = ?", false, f.job.RunID)
	require.NoError(t, err)
	require.NoError(t, db.Insert(ctx, &cloud_model.Extension{OwnerID: 2, RepoID: 1, EvidenceOwnerID: 2, Status: "approved"}))
	f.tick(t, 0)
	l := f.lease(t)
	assert.True(t, l.Extended)
	assert.False(t, f.cloud.launch.Spot)
	assert.Equal(t, f.pool.LongHourlyMicros, l.HourlyMicros)
	assert.EqualValues(t, 7920000, l.BilledHourlyMicros)
	assert.Equal(t, f.now.Add(3*time.Hour+15*time.Minute), f.cloud.launch.ReleaseAt)
}

func TestCloudRunnerCountsUnclaimedMachines(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.pool.MaxConcurrent = 3
	require.NoError(t, cloud_model.SavePool(ctx, f.pool))
	require.NoError(t, quota.SetPolicy(ctx, 1, quota.Policy{OwnerID: 2, Resource: "concurrent", Mode: "hard", Limit: 1}, "test policy"))
	second := *f.job
	second.ID, second.JobID, second.Name = 0, "second", "second"
	require.NoError(t, actions_model.InsertRunJob(ctx, &second))
	f.tick(t, 0)
	f.tick(t, time.Second)
	assert.Equal(t, 1, f.cloud.created)
	_, err := cloud_model.GetLeaseByJob(ctx, second.ID)
	assert.ErrorIs(t, err, util.ErrNotExist)
}

func TestCloudRunnerJobSelector(t *testing.T) {
	job := &actions_model.ActionRunJob{Status: actions_model.StatusWaiting, RunsOn: []string{"Cloud-Test"}}
	assert.True(t, matchJob(job, "cloud-test"))
	job.RunsOnGroup = "private"
	assert.False(t, matchJob(job, "cloud-test"))
	job.RunsOnGroup = ""
	job.RunsOn = append(job.RunsOn, "linux")
	assert.False(t, matchJob(job, "cloud-test"))
	job.RunsOn = []string{"cloud-test"}
	job.SourceTaskID = 3
	assert.False(t, matchJob(job, "cloud-test"))
	job.SourceTaskID = 0
	job.Status = actions_model.StatusBlocked
	assert.False(t, matchJob(job, "cloud-test"))
}

func TestCloudRunnerSpotTimerFallback(t *testing.T) {
	now := time.Now()
	vm := new(fakeProvider)
	l := &cloud_model.Lease{Provider: runnercloud.Tencent, DeadlineUnix: now.Add(time.Hour).Unix()}
	require.NoError(t, alignRelease(t.Context(), vm, l, now))
	assert.Empty(t, vm.timers)
	assert.Equal(t, l.DeadlineUnix+120, l.ReleaseUnix)
}

func (f *fixture) startTask(t *testing.T) *actions_model.ActionTask {
	t.Helper()
	ctx := t.Context()
	f.tick(t, 0)
	stop, err := cloud_model.ReportEgress(ctx, f.egressToken(t), cloud_model.EgressReport{})
	require.NoError(t, err)
	require.False(t, stop)
	token := regexp.MustCompile("cloud_[0-9a-f]{64}").Find(f.cloud.launch.UserData)
	runner, err := actions_model.RegisterCloudRunner(ctx, string(token), "v1", true)
	require.NoError(t, err)
	task, _, err := actions_model.CreateTaskForRunner(ctx, runner)
	require.NoError(t, err)
	require.NotNil(t, task)
	_, err = actions_module.WriteLogs(ctx, task.LogFilename, 0, nil)
	require.NoError(t, err)
	return task
}

func TestCloudRunnerInterrupted(t *testing.T) {
	f := newFixture(t)
	f.startTask(t)

	// A transient miss is not an interruption, and a mismatched machine is
	// never touched, even if it has the same provider ID.
	f.cloud.vm.State = "missing"
	f.tick(t, 10*time.Second)
	assert.Equal(t, cloud_model.StateRunning, f.lease(t).State)
	f.cloud.vm.State = "running"
	f.tick(t, time.Second)
	assert.Zero(t, f.lease(t).MissingSinceUnix)
	f.cloud.vm.Name = "unrelated"
	require.Error(t, f.reconcile(t.Context()))
	assert.Zero(t, f.cloud.terminated)
	f.cloud.vm.Name = f.cloud.launch.Name
	f.cloud.vm.State = "stopped"
	f.tick(t, 20*time.Second)
	l := f.lease(t)
	assert.Equal(t, cloud_model.StateReleasing, l.State)
	assert.Equal(t, cloud_model.ReasonInterrupted, l.ReleaseReason)
	assert.Equal(t, cloud_model.ResultIgnored, l.Outcome)
	assert.Equal(t, 1, f.cloud.terminated)
}

func TestCloudRunnerDeadline(t *testing.T) {
	f := newFixture(t)
	task := f.startTask(t)
	// Active heartbeat just before the server deadline. The last contact must
	// be fresh, or this would be a lost worker rather than an enforced timeout.
	_, err := db.Exec(t.Context(), "UPDATE action_task SET updated = ? WHERE id = ?", task.DeadlineUnix-1, task.ID)
	require.NoError(t, err)
	f.tick(t, time.Hour)
	l := f.lease(t)
	assert.Equal(t, cloud_model.StateReleasing, l.State)
	assert.Equal(t, cloud_model.ReasonPlatformTimeout, l.ReleaseReason)
	assert.Equal(t, cloud_model.ResultPlatformTimeout, l.Outcome)
	assert.Equal(t, 1, f.cloud.terminated)
}

func (f *fixture) addSecondProvider(t *testing.T, sharedLabel bool) *cloud_model.Pool {
	t.Helper()
	ctx := t.Context()
	f.pool.BillingGroup = "cloud-shared"
	require.NoError(t, cloud_model.SavePool(ctx, f.pool))
	account := &cloud_model.Account{Name: "second", Provider: runnercloud.Tencent, Enabled: true, Revision: 1}
	require.NoError(t, db.Insert(ctx, account))
	pool := &cloud_model.Pool{
		AccountID: account.ID, Name: "second pool", Label: "cloud-second", BillingGroup: f.pool.BillingGroup,
		Region: "ap-shanghai", Zone: "ap-shanghai-1", Image: "img-image", InstanceType: "S5.LARGE8",
		VPC: "vpc-test", Subnet: "subnet-test", SecurityGroup: "sg-test", DiskType: "CLOUD_SSD",
		DiskGiB: 40, JobImage: "ubuntu:24.04", MaxConcurrent: 2, Enabled: true, BandwidthMbps: 8,
		Currency: "CNY", HourlyMicros: 5400000, PriceMode: "markup", MarkupBPS: 2100, EgressCostMicros: 200000,
	}
	require.NoError(t, cloud_model.SavePool(ctx, pool))
	if sharedLabel {
		f.job.RunsOn = []string{f.pool.BillingGroup}
		_, err := db.GetEngine(ctx).ID(f.job.ID).Cols("runs_on").Update(f.job)
		require.NoError(t, err)
	}
	return pool
}

func TestCloudRunnerGroupBilling(t *testing.T) {
	t.Run("member keeps the group price", func(t *testing.T) {
		f := newFixture(t)
		f.addSecondProvider(t, false)
		f.tick(t, 0)
		l := f.lease(t)
		assert.Equal(t, f.pool.ID, l.PoolID)
		assert.Equal(t, f.pool.Label, l.Label)
		assert.Equal(t, f.pool.BillingGroup, l.BillingGroup)
		assert.EqualValues(t, 6534000, l.BilledHourlyMicros)
		assert.EqualValues(t, 3600000, l.HourlyMicros)
	})
	t.Run("budget includes egress and placement uses the available pool", func(t *testing.T) {
		f := newFixture(t)
		other := f.addSecondProvider(t, true)
		other.MonthlyBudgetMicros = 6930000 // covers compute alone
		require.NoError(t, cloud_model.SavePool(t.Context(), other))
		f.startTask(t)
		l := f.lease(t)
		assert.Equal(t, f.pool.ID, l.PoolID)
		assert.Equal(t, f.pool.BillingGroup, l.Label)
		assert.Equal(t, l.Label, l.BillingGroup)
		assert.EqualValues(t, 6534000, l.BilledHourlyMicros)
		assert.EqualValues(t, 1000, l.MultiplierMilli)
		assert.Equal(t, 1, f.cloud.created)
	})
	t.Run("unavailable provider is skipped before creation", func(t *testing.T) {
		f := newFixture(t)
		f.addSecondProvider(t, true)
		var tried []string
		f.controller.provider = func(_ context.Context, a *cloud_model.Account) (runnercloud.Provider, error) {
			tried = append(tried, a.Provider)
			if len(tried) == 1 {
				return nil, errors.New("unavailable")
			}
			return f.cloud, nil
		}
		f.tick(t, 0)
		require.Len(t, tried, 2)
		assert.NotEqual(t, tried[0], tried[1])
		assert.Equal(t, tried[1], f.lease(t).Provider)
		assert.Equal(t, 1, f.cloud.created)
	})
	t.Run("lost response never causes a second launch", func(t *testing.T) {
		f := newFixture(t)
		f.addSecondProvider(t, true)
		f.cloud.createErr = errors.New("provider timeout")
		require.Error(t, f.reconcile(t.Context()))
		f.tick(t, time.Minute)
		assert.Equal(t, 1, f.cloud.created)
		assert.Equal(t, 1, f.cloud.found)
	})
}

func TestCloudRunnerEgressAdmissionAndTermination(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// A second at 3.96 CNY/h costs exactly 1,100 microyuan. A single byte
	// fits on its own too, but the two together exceed this balance.
	budget := quota.Policy{OwnerID: 2, Resource: quota.CNYMicros, Mode: "hard", Limit: 1100}
	require.NoError(t, quota.SetPolicy(ctx, 1, budget, "combined admission"))
	f.tick(t, 0)
	assert.Zero(t, f.cloud.created)
	budget.Limit = 1000000
	require.NoError(t, quota.SetPolicy(ctx, 1, budget, "combined admission"))
	limit := quota.Policy{OwnerID: 2, Resource: quota.RunnerEgressBytes, Mode: "hard", Limit: 0}
	require.NoError(t, quota.SetPolicy(ctx, 1, limit, "test egress ceiling"))
	f.tick(t, 0)
	assert.Zero(t, f.cloud.created)
	limit.Limit = 1000
	require.NoError(t, quota.SetPolicy(ctx, 1, limit, "test egress ceiling"))
	f.startTask(t)
	stop, err := cloud_model.ReportEgress(ctx, f.egressToken(t), cloud_model.EgressReport{Bytes: 100, Limited: true})
	require.NoError(t, err)
	require.True(t, stop)
	f.tick(t, time.Second)
	l := f.lease(t)
	assert.Equal(t, cloud_model.ReasonEgressLimit, l.ReleaseReason)
	assert.Equal(t, cloud_model.ResultIgnored, l.Outcome)
	assert.Equal(t, 1, f.cloud.terminated)
}

func TestCloudRunnerFinalCounterGrace(t *testing.T) {
	l := &cloud_model.Lease{
		State: cloud_model.StateReleasing, ReleaseReason: cloud_model.ReasonCompleted,
		RunnerID: 1, EgressLimitBytes: 1, StoppedUnix: 100,
	}
	assert.True(t, WaitingForEgressFinal(l, 129))
	assert.False(t, WaitingForEgressFinal(l, 130))
	l.EgressDenied = true
	assert.False(t, WaitingForEgressFinal(l, 101))
}
