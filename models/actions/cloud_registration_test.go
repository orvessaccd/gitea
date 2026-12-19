// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package actions

import (
	"context"
	"errors"
	"testing"
	"time"

	cloud_model "gitea.dev/models/cloudrunner"
	"gitea.dev/models/db"
	"gitea.dev/models/unittest"
	"gitea.dev/modules/base"
	"gitea.dev/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloudRegistration(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	now := time.Now().Unix()
	create := func(jobID int64, state string, expires int64) (*cloud_model.Lease, string) {
		t.Helper()
		token, hash := NewCloudRegistrationToken()
		require.True(t, ValidCloudRegistrationToken(token))
		assert.Len(t, token, len(CloudRegistrationPrefix)+64)
		assert.Equal(t, base.EncodeSha256(token), hash)
		lease := &cloud_model.Lease{
			JobID: jobID, RepoID: 3, OwnerID: 3, PoolID: 1, AccountID: 1, Revision: 1,
			Name: "gitea-ci-example", Label: "cloud-linux", State: state, RegistrationHash: hash, RegistrationExpiresUnix: expires,
		}
		require.NoError(t, db.Insert(ctx, lease))
		return lease, token
	}

	for i, state := range []string{cloud_model.StateCreating, cloud_model.StateBooting} {
		lease, token := create(int64(i+1), state, now+600)
		runner, err := RegisterCloudRunner(ctx, token, "v1", true)
		require.NoError(t, err)
		require.NotZero(t, runner.ID)
		assert.NotEmpty(t, runner.Token)
		assert.NotEqual(t, token, runner.Token)
		loaded, err := GetRunnerByID(ctx, runner.ID)
		require.NoError(t, err)
		assert.Equal(t, lease.ID, loaded.CloudLeaseID)
		assert.Equal(t, lease.Name, loaded.Name)
		assert.Equal(t, []string{lease.Label}, loaded.AgentLabels)
		assert.True(t, loaded.Ephemeral)
		assert.True(t, loaded.HasCancellingSupport)
		assert.Zero(t, loaded.OwnerID)
		assert.Zero(t, loaded.RepoID)
		assert.Zero(t, loaded.GroupID)
		registered := unittest.AssertExistsAndLoadBean(t, &cloud_model.Lease{ID: lease.ID})
		assert.Equal(t, cloud_model.StateReady, registered.State)
		assert.Equal(t, runner.ID, registered.RunnerID)
		assert.EqualValues(t, 2, registered.Revision)
		assert.GreaterOrEqual(t, registered.ReadyUnix, now)
		assert.Equal(t, registered.ReadyUnix, registered.UpdatedUnix)
		assert.Empty(t, registered.RegistrationHash)
		assert.Zero(t, registered.RegistrationExpiresUnix)
		_, err = RegisterCloudRunner(ctx, token, "replay", false)
		require.ErrorIs(t, err, util.ErrPermissionDenied)
	}

	_, expired := create(3, cloud_model.StateBooting, now-1)
	_, releasing := create(4, cloud_model.StateReleasing, now+600)
	unknown, _ := NewCloudRegistrationToken()
	for _, token := range []string{expired, releasing, unknown, "", "cloud_not-a-token"} {
		_, err := RegisterCloudRunner(ctx, token, "rejected", false)
		require.ErrorIs(t, err, util.ErrPermissionDenied)
	}
	unittest.AssertNotExistsBean(t, &ActionRunner{Version: "rejected"})

	lease, token := create(5, cloud_model.StateBooting, now+600)
	rollback := errors.New("rollback")
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := RegisterCloudRunner(ctx, token, "rollback", false); err != nil {
			return err
		}
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	unittest.AssertNotExistsBean(t, &ActionRunner{CloudLeaseID: lease.ID})
	fresh := unittest.AssertExistsAndLoadBean(t, &cloud_model.Lease{ID: lease.ID})
	assert.Equal(t, lease.RegistrationHash, fresh.RegistrationHash)
	assert.Zero(t, fresh.RunnerID)
	_, err = RegisterCloudRunner(ctx, token, "retry", false)
	require.NoError(t, err)
}
