package pool

import (
	"context"
	"errors"
	"testing"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/stretchr/testify/require"
)

func TestUnknownCloneNeverDestroyedByID(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	fp := &fakeProv{cloneErr: errors.New("lost clone reply")}
	mgr := newTestManager(t, st, fp, Config{})
	defer mgr.Close()
	var id int
	mgr.runClone(mgr.defaultProfile(), store.PoolKindHot, true, &id, func() {})
	row, err := st.Get(id)
	require.NoError(t, err)
	require.True(t, row.ClonePending)
	require.Equal(t, store.StatePoison, row.State)
	require.ErrorContains(t, mgr.ForceDestroy(t.Context(), id, "manual"), "unconfirmed")
	mgr.destroy(t.Context(), mgr.targetVM(id, row.Node))
	mgr.wg.Wait()
	require.Empty(t, fp.destroys)
}

func TestStaleTeardownCannotRemoveReplacement(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	fp := &fakeProv{}
	mgr := newTestManager(t, st, fp, Config{})
	defer mgr.Close()
	row := &store.VM{VMID: 10003, Name: "gh-runner-test-10003", Node: "pve1", Instance: "new", State: store.StateRunning, Profile: defaultProfileName, PoolKind: store.PoolKindHot}
	require.NoError(t, st.Insert(row))
	old := mgr.targetVM(row.VMID, row.Node)
	old.Instance = "previous"
	mgr.destroy(t.Context(), old)
	require.Empty(t, fp.destroys)
	current, err := st.Get(row.VMID)
	require.NoError(t, err)
	require.Equal(t, "new", current.Instance)
}

func TestSharedAdoptionRejectsUnverifiedRunningGuests(t *testing.T) {
	for _, tc := range []string{"missing", "legacy", "wrong-name", "busy", "idle", "stopped-busy"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			st := newTestStore(t)
			guest := &provisioner.VM{VMID: 10001, Name: "gh-runner-test-10001", Node: "pve1", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
			if tc == "legacy" {
				guest.Instance = ""
			}
			if tc == "wrong-name" {
				guest.Name = "unrelated"
			}
			fp := &fakeProv{listOwnedRet: []*provisioner.VM{guest}, powerStateBy: map[int]string{10001: "running"}}
			if tc == "stopped-busy" {
				fp.powerStateBy[10001] = "stopped"
			}
			cfg := Config{RequireKnownGuests: true, RunnerLister: func(context.Context) (map[string]RunnerInfo, error) {
				if tc == "missing" {
					return nil, nil
				}
				return map[string]RunnerInfo{guest.Name: {ID: 11, Online: true, Busy: tc != "idle"}}, nil
			}}
			mgr := newTestManager(t, st, fp, cfg)
			defer mgr.Close()
			err := mgr.Adopt(t.Context())
			row, lookupErr := st.Get(guest.VMID)
			if tc == "busy" || tc == "idle" {
				require.NoError(t, err)
				require.NoError(t, lookupErr)
				require.Equal(t, store.StateRunning, row.State)
				require.Equal(t, guest.Instance, row.Instance)
				return
			}
			require.Error(t, err)
			require.ErrorIs(t, lookupErr, store.ErrNotFound)
			require.Empty(t, fp.destroys)
		})
	}
}
