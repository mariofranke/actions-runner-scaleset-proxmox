package pool

import (
	"context"
	"testing"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/stretchr/testify/require"
)

func TestRegistrationBinding(t *testing.T) {
	ctx := t.Context()
	fp := &fakeProv{}
	st := newTestStore(t)
	mgr := newTestManager(t, st, fp, Config{RequireKnownGuests: true})
	defer mgr.Close()
	acquired := VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
	row := &store.VM{VMID: acquired.VMID, Node: acquired.Node, Name: acquired.Name, Instance: acquired.Instance,
		State: store.StateAssigned, PoolKind: store.PoolKindHot, Profile: "default"}
	require.Error(t, mgr.BindRunner(ctx, &acquired, 71))
	require.NoError(t, st.Insert(row))
	other := acquired
	other.Instance = "7c694b73-ce40-403b-8044-22f7286f04aa"
	require.Error(t, mgr.BindRunner(ctx, &other, 70))
	require.NoError(t, mgr.ReleaseAssignment(ctx, &other))
	require.Error(t, mgr.BindRunner(ctx, &acquired, 0))
	require.Error(t, mgr.BindRunner(ctx, &acquired, -1))
	require.NoError(t, mgr.BindRunner(ctx, &acquired, 71))
	require.Error(t, mgr.BindRunner(ctx, &acquired, 72))
	e := RunnerEvent{VMID: row.VMID, Name: "another-10001", RunnerID: 71}
	accepted, err := mgr.JobStarted(ctx, e, JobMetadata{Repo: "wrong"})
	require.NoError(t, err)
	require.False(t, accepted)
	require.NoError(t, mgr.JobCompleted(ctx, e))
	current, err := st.Get(row.VMID)
	require.NoError(t, err)
	require.Equal(t, int64(71), current.RunnerID)
	require.Equal(t, store.StateAssigned, current.State)
	require.Empty(t, current.Repo)
	e.Name = acquired.Name
	accepted, err = mgr.JobStarted(ctx, e, JobMetadata{Repo: "right"})
	require.NoError(t, err)
	require.True(t, accepted)
	require.NoError(t, mgr.ReleaseAssignment(ctx, &acquired))
	current, err = st.Get(row.VMID)
	require.NoError(t, err)
	require.Equal(t, store.StateRunning, current.State)
	require.Equal(t, "right", current.Repo)
	mgr.wg.Wait()
	require.Empty(t, fp.destroys)
}

type reusingPoll struct {
	*fakeProv
	state  string
	during func()
}

func (f *reusingPoll) PowerState(context.Context, *provisioner.VM) (string, error) {
	if f.during != nil {
		f.during()
	}
	return f.state, nil
}

func TestPowerObservationIdentity(t *testing.T) {
	for _, test := range []string{"stopped", "paused", "unknown", "replaced", "started"} {
		t.Run(test, func(t *testing.T) {
			st := newTestStore(t)
			row := &store.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1",
				State: store.StateAssigned, PoolKind: store.PoolKindHot, Profile: "default", RunnerID: 71}
			require.NoError(t, st.Insert(row))
			prov := &reusingPoll{fakeProv: &fakeProv{}, state: test}
			mgr := newTestManager(t, st, prov, Config{RequireKnownGuests: true})
			defer mgr.Close()
			switch test {
			case "replaced":
				prov.state = "stopped"
				prov.during = func() {
					require.NoError(t, st.Delete(row.VMID))
					replacement := *row
					replacement.Instance = "7c694b73-ce40-403b-8044-22f7286f04aa"
					require.NoError(t, st.Insert(&replacement))
				}
			case "started":
				prov.state = "stopped"
				prov.during = func() {
					ok, err := mgr.JobStarted(t.Context(), RunnerEvent{VMID: row.VMID, Name: row.Name, RunnerID: 71}, JobMetadata{})
					require.NoError(t, err)
					require.True(t, ok)
				}
			}
			mgr.powerPollOnce(t.Context())
			mgr.wg.Wait()
			if test == "stopped" {
				require.Equal(t, []int{row.VMID}, prov.destroys)
				return
			}
			require.Empty(t, prov.destroys)
			current, err := st.Get(row.VMID)
			require.NoError(t, err)
			if test == "started" {
				require.Equal(t, store.StateRunning, current.State)
			} else {
				require.Equal(t, store.StateAssigned, current.State)
			}
		})
	}
}

func TestRetryRegistrationConflict(t *testing.T) {
	for _, test := range []struct {
		label        string
		old, current int64
		accept       bool
	}{
		{"unbound-and-stale", 0, 70, false},
		{"different", 71, 70, false},
		{"same", 71, 71, true},
	} {
		t.Run(test.label, func(t *testing.T) {
			guest := &provisioner.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
			prev := RowSnapshot{VMID: guest.VMID, Name: guest.Name, Node: guest.Node, Instance: guest.Instance, State: "assigned", RunnerID: test.old}
			fp := &fakeProv{listOwnedRet: []*provisioner.VM{guest}}
			st := newTestStore(t)
			mgr := newTestManager(t, st, fp, Config{RequireKnownGuests: true,
				PreviousRunning: map[int]RowSnapshot{guest.VMID: prev},
				RunnerLister: func(context.Context) (map[string]RunnerInfo, error) {
					return map[string]RunnerInfo{guest.Name: {ID: test.current, Online: true, Busy: true}}, nil
				}})
			defer mgr.Close()
			err := mgr.Adopt(t.Context())
			if test.accept {
				require.NoError(t, err)
				row, e := st.Get(guest.VMID)
				require.NoError(t, e)
				require.Equal(t, store.StateRunning, row.State)
				require.Equal(t, test.current, row.RunnerID)
			} else {
				require.Error(t, err)
				_, e := st.Get(guest.VMID)
				require.ErrorIs(t, e, store.ErrNotFound)
			}
			mgr.wg.Wait()
			require.Empty(t, fp.destroys)
		})
	}
}
