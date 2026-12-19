// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cloudrunner_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	cloud "gitea.dev/models/cloudrunner"
	"gitea.dev/modules/timeutil"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newCloudLease(p *cloud.Pool, jobID int64, at time.Time, seconds int64) *cloud.Lease {
	token := strings.Repeat("a", 32)
	return &cloud.Lease{
		AccountID: p.AccountID, PoolID: p.ID, JobID: jobID, RepoID: 2, OwnerID: 3, EnterpriseID: 4,
		State: cloud.StateCreating, CreatedUnix: at.Unix(), ReservedUntilUnix: at.Unix() + seconds,
		Token: token, Name: "gitea-ci-" + token, RegistrationHash: strings.Repeat("b", 64), RegistrationExpiresUnix: at.Unix() + 600,
	}
}

func TestCloudLeaseBudgetAndRecovery(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 31, 23, 59, 40, 0, time.UTC)
	defer timeutil.MockSet(at)()
	p := newCloudPool(a.ID)
	p.MonthlyBudgetMicros = 100
	require.NoError(t, cloud.SavePool(ctx, p))
	l := newCloudLease(p, 41, at, 80)
	l.HourlyMicros, l.ReservedMicros = 1, 1
	require.NoError(t, cloud.Reserve(ctx, l, p.Revision))
	require.Positive(t, l.ID)
	assert.EqualValues(t, 80, l.ReservedMicros)
	assert.EqualValues(t, 3600, l.HourlyMicros)
	assert.EqualValues(t, 1000, l.MultiplierMilli)
	assert.EqualValues(t, 5400, l.BilledHourlyMicros)
	assert.Equal(t, p.Label, l.BillingGroup)
	require.ErrorIs(t, cloud.Reserve(ctx, newCloudLease(p, 41, at, 1), p.Revision), util.ErrAlreadyExist)
	// January has enough room for the second request. February does not.
	require.ErrorIs(t, cloud.Reserve(ctx, newCloudLease(p, 42, at, 70), p.Revision), cloud.ErrUnavailable)
	jan, err := cloud.GetPoolUsage(ctx, p.ID, at)
	require.NoError(t, err)
	assert.Equal(t, cloud.PoolUsage{Active: 1, ReservedMicros: 20, RemainingMicros: 80}, jan)
	feb, err := cloud.GetPoolUsage(ctx, p.ID, at.Add(35*time.Second))
	require.NoError(t, err)
	assert.Equal(t, cloud.PoolUsage{Active: 1, AccruedMicros: 15, ReservedMicros: 45, RemainingMicros: 40}, feb)
	require.ErrorIs(t, cloud.DeletePool(ctx, p.ID, p.Revision), cloud.ErrInUse)
	require.ErrorIs(t, cloud.SaveAccount(ctx, a, "new-key", "new-secret"), cloud.ErrInUse)
	other := &cloud.Account{Name: "other", Provider: "aliyun", Enabled: true}
	require.NoError(t, cloud.SaveAccount(ctx, other, testAccess, testSecret))
	move := *p
	move.AccountID = other.ID
	require.ErrorIs(t, cloud.SavePool(ctx, &move), cloud.ErrInUse)
	require.NoError(t, cloud.SetAccountEnabled(ctx, a.ID, a.Revision, false))
	require.ErrorIs(t, cloud.Reserve(ctx, newCloudLease(p, 43, at, 1), p.Revision), cloud.ErrUnavailable)
	open, err := cloud.ListActiveLeases(ctx, 0, 1)
	require.NoError(t, err)
	require.Len(t, open, 1)
	assert.Equal(t, l.Token, open[0].Token)
	got, err := cloud.GetLeaseByJob(ctx, l.JobID)
	require.NoError(t, err)
	assert.Equal(t, l.ID, got.ID)
	got.JobID, got.HourlyMicros, got.State, got.InstanceID = 1000, 1, cloud.StateBooting, "i-example"
	got.LastError = "secret-provider-error " + testSecret
	require.NoError(t, cloud.SaveLease(ctx, got))
	assert.Equal(t, l.HourlyMicros, got.HourlyMicros)
	assert.Equal(t, l.JobID, got.JobID)
	require.ErrorIs(t, cloud.SaveLease(ctx, l), cloud.ErrConflict)
	rows, n, err := cloud.ListLeases(ctx, cloud.LeaseFilter{Active: true, InstanceID: "i-example"})
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].RegistrationHash)
	assert.Empty(t, rows[0].Token)
	assert.NotContains(t, rows[0].Name, l.Token)
	assert.NotContains(t, rows[0].LastError, testSecret)
	got.State = cloud.StateReleasing
	require.NoError(t, cloud.SaveLease(ctx, got))
	got.State = cloud.StateReleased
	got.ReleasedUnix = at.Add(35 * time.Second).Unix()
	require.NoError(t, cloud.SaveLease(ctx, got))
	assert.EqualValues(t, 35, got.AccruedMicros)
	got.State = cloud.StateCreating
	require.ErrorIs(t, cloud.SaveLease(ctx, got), cloud.ErrConflict)
	totals, err := cloud.GetPoolsUsage(ctx, []int64{p.ID}, at.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, cloud.PoolUsage{AccruedMicros: 15, RemainingMicros: 85}, totals[p.ID])
	view, err := cloud.LeasesByJobIDs(ctx, []int64{41, 42})
	require.NoError(t, err)
	require.Len(t, view, 1)
	assert.Equal(t, cloud.StateReleased, view[41].State)
	assert.Empty(t, view[41].Token)
	p.Enabled = false
	p.Currency = "USD"
	require.ErrorIs(t, cloud.SavePool(ctx, p), util.ErrInvalidArgument)
	require.NoError(t, cloud.DeletePool(ctx, p.ID, p.Revision))
	require.NoError(t, cloud.DeleteAccount(ctx, a.ID, a.Revision+1))
	history, total, err := cloud.ListLeases(ctx, cloud.LeaseFilter{History: true, PoolID: p.ID, Page: 1, PageSize: 1})
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, history, 1)
	assert.EqualValues(t, 35, history[0].AccruedMicros)
}

func TestCloudPoolUsageBatchAndRounding(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	at := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)
	defer timeutil.MockSet(at)()
	p := newCloudPool(a.ID)
	p.HourlyMicros = 1
	require.NoError(t, cloud.SavePool(ctx, p))
	other := newCloudPool(a.ID)
	other.Name, other.Label, other.MonthlyBudgetMicros = "Extended", "cloud-extended", 0
	require.NoError(t, cloud.SavePool(ctx, other))
	page, count, err := cloud.ListPools(ctx, 2, 1)
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	require.Len(t, page, 1)
	assert.Equal(t, other.ID, page[0].ID)
	l := newCloudLease(p, 100, at, 2)
	require.NoError(t, cloud.Reserve(ctx, l, p.Revision))
	require.EqualValues(t, 1, l.ReservedMicros)
	long := newCloudLease(other, 101, at, 10)
	long.Extended = true
	require.NoError(t, cloud.Reserve(ctx, long, other.Revision))
	assert.EqualValues(t, 20, long.ReservedMicros)
	u, err := cloud.GetPoolsUsage(ctx, []int64{p.ID, other.ID}, at)
	require.NoError(t, err)
	assert.EqualValues(t, 1, u[p.ID].ReservedMicros)
	assert.EqualValues(t, 2, u[other.ID].ReservedMicros)
	assert.EqualValues(t, -1, u[other.ID].RemainingMicros)
	l.State, l.ReleasedUnix = cloud.StateFailed, at.Unix()+2
	require.NoError(t, cloud.SaveLease(ctx, l))
	feb, err := cloud.GetPoolUsage(ctx, p.ID, at.Add(time.Minute))
	require.NoError(t, err)
	assert.Zero(t, feb.AccruedMicros, "a fractional micro must not be rounded up in both months")
	p.Currency = "USD"
	require.ErrorIs(t, cloud.SavePool(ctx, p), util.ErrInvalidArgument)
	p.Currency = "CNY"
	defer timeutil.MockSet(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))()
	require.NoError(t, cloud.SavePool(ctx, p))
	require.ErrorIs(t, cloud.Reserve(ctx, newCloudLease(p, 102, at, 1), p.Revision-1), cloud.ErrConflict)
	require.NoError(t, cloud.SetPoolEnabled(ctx, p.ID, p.Revision, false))
	require.ErrorIs(t, cloud.Reserve(ctx, newCloudLease(p, 102, at, 1), p.Revision+1), cloud.ErrUnavailable)
}

func TestCloudLeaseParallelAdmission(t *testing.T) {
	a := prepareCloudAccount(t)
	ctx := t.Context()
	at := time.Date(2026, 5, 11, 6, 0, 0, 0, time.UTC)
	defer timeutil.MockSet(at)()
	for i, tc := range []struct {
		capacity int
		budget   int64
		label    string
	}{
		{2, 0, "parallel-capacity"}, {8, 200, "parallel-budget"},
	} {
		p := newCloudPool(a.ID)
		p.MaxConcurrent, p.MonthlyBudgetMicros, p.Label = tc.capacity, tc.budget, tc.label
		require.NoError(t, cloud.SavePool(ctx, p))
		var wg sync.WaitGroup
		start := make(chan struct{})
		results := make(chan error, 8)
		for j := range 8 {
			wg.Go(func() {
				<-start
				results <- cloud.Reserve(ctx, newCloudLease(p, int64(i*10+j+1), at, 100), p.Revision)
			})
		}
		close(start)
		wg.Wait()
		close(results)
		success := 0
		for err := range results {
			if err == nil {
				success++
			} else if !errors.Is(err, cloud.ErrUnavailable) {
				t.Errorf("unexpected admission error: %v", err)
			}
		}
		assert.Equal(t, 2, success)
		usage, err := cloud.GetPoolUsage(ctx, p.ID, at)
		require.NoError(t, err)
		assert.EqualValues(t, 2, usage.Active)
		assert.EqualValues(t, 200, usage.ReservedMicros)
	}
}
