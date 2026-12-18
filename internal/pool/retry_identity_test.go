package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
)

func TestRetryRequiresExactPreviousIdentity(t *testing.T) {
	for _, tc := range []string{"exact", "new-instance", "wrong-node", "wrong-name", "different-id", "invalid-assignment", "no-runner-id", "no-list", "failed-list", "unknown-record", "cold"} {
		t.Run(tc, func(t *testing.T) {
			guest := &provisioner.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
			prev := RowSnapshot{Instance: guest.Instance, Node: guest.Node, VMID: guest.VMID, Name: guest.Name, State: "running", RunnerID: 71, StateSince: time.Now().Add(-2 * time.Hour)}
			list := func(context.Context) (map[string]RunnerInfo, error) { return nil, nil }
			switch tc {
			case "new-instance":
				guest.Instance = "7c694b73-ce40-403b-8044-22f7286f04aa"
			case "wrong-node":
				prev.Node = "pve2"
			case "wrong-name":
				prev.Name = "another-10001"
			case "different-id":
				prev.VMID++
			case "invalid-assignment":
				prev.State = "assigned"
				prev.RunnerID = -1
			case "no-runner-id":
				prev.RunnerID = 0
			case "no-list":
				list = nil
			case "failed-list":
				list = func(context.Context) (map[string]RunnerInfo, error) { return nil, errors.New("request failed") }
			case "unknown-record":
				list = func(context.Context) (map[string]RunnerInfo, error) {
					return map[string]RunnerInfo{guest.Name: {}}, nil
				}
			}
			fp := &fakeProv{listOwnedRet: []*provisioner.VM{guest}, powerStateBy: map[int]string{guest.VMID: "running"}}
			st := newTestStore(t)
			cfg := Config{RequireKnownGuests: true, PreviousRunning: map[int]RowSnapshot{guest.VMID: prev}, RunnerLister: list}
			if tc == "cold" {
				cfg.PreviousRunning = nil
			}
			mgr := newTestManager(t, st, fp, cfg)
			defer mgr.Close()
			start := time.Now()
			err := mgr.Adopt(t.Context())
			mgr.wg.Wait()
			require.Empty(t, fp.starts)
			require.Empty(t, fp.destroys)
			if tc != "exact" {
				require.Error(t, err)
				_, err = st.Get(guest.VMID)
				require.ErrorIs(t, err, store.ErrNotFound)
				return
			}
			require.NoError(t, err)
			row, err := st.Get(guest.VMID)
			require.NoError(t, err)
			require.Equal(t, store.StateRunning, row.State)
			require.Equal(t, prev.RunnerID, row.RunnerID)
			require.False(t, row.StateSince.Before(start), "must restart the entire running grace window")
		})
	}
}

func TestStoppedGuestWaitsForCompleteAdoption(t *testing.T) {
	spent := &provisioner.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
	unknown := &provisioner.VM{VMID: 10002, Node: "pve1", Name: "gh-runner-test-10002", Instance: "7c694b73-ce40-403b-8044-22f7286f04aa"}
	fp := &fakeProv{listOwnedRet: []*provisioner.VM{spent, unknown}, powerStateBy: map[int]string{spent.VMID: "stopped", unknown.VMID: "running"}}
	mgr := newTestManager(t, newTestStore(t), fp, Config{RequireKnownGuests: true, RunnerLister: func(context.Context) (map[string]RunnerInfo, error) { return nil, nil }})
	defer mgr.Close()
	require.ErrorContains(t, mgr.Adopt(t.Context()), "running VM missing")
	mgr.wg.Wait()
	require.Empty(t, fp.destroys)
	require.Empty(t, fp.starts)
}

func TestCleanupRefusesReusedVMID(t *testing.T) {
	fp := &fakeProv{}
	st := newTestStore(t)
	mgr := newTestManager(t, st, fp, Config{RequireKnownGuests: true})
	defer mgr.Close()
	vm := &store.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1", State: store.StateAssigned, PoolKind: store.PoolKindHot, Profile: "default", RunnerID: 71}
	require.NoError(t, st.Insert(vm))
	rows, err := mgr.ListRows(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	clone, err := st.Get(vm.VMID)
	require.NoError(t, err)
	require.NoError(t, st.Delete(vm.VMID))
	clone.Instance = "7c694b73-ce40-403b-8044-22f7286f04aa"
	require.NoError(t, st.Insert(clone))
	current, err := mgr.ListRows(t.Context())
	require.NoError(t, err)
	require.Len(t, current, 1)
	control := rows[0]
	control.Instance = clone.Instance
	require.Equal(t, control, current[0], "the identity token alone must distinguish these rows")
	require.NoError(t, mgr.PromoteToRunning(t.Context(), rows[0], 999))
	afterPromotion, err := mgr.ListRows(t.Context())
	require.NoError(t, err)
	require.Equal(t, current, afterPromotion, "a stale busy report must not change the replacement guest")
	ok, err := mgr.DestroyIfUnchanged(t.Context(), rows[0], "stale")
	require.NoError(t, err)
	require.False(t, ok)
	mgr.wg.Wait()
	require.Empty(t, fp.destroys)
	ok, err = mgr.DestroyIfUnchanged(t.Context(), current[0], "fresh")
	require.NoError(t, err)
	require.True(t, ok)
	mgr.wg.Wait()
	require.Equal(t, []int{vm.VMID}, fp.destroys)
}
