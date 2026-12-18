package pool

import (
	"context"
	"testing"
	"time"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/stretchr/testify/require"
)

func TestPreJobRetryIdentification(t *testing.T) {
	for _, tc := range []struct {
		state string
		id    int64
		want  store.State
	}{
		{"booting", 0, store.StateAssigned},
		{"hot", 0, store.StateAssigned},
		{"assigned", 0, store.StateAssigned},
		{"assigned", 71, store.StateRunning},
		{"running", 71, store.StateRunning},
		{"poison", 0, ""},
		{"provisioning", 0, ""},
		{"draining", 0, ""},
	} {
		t.Run(tc.state+"-"+map[bool]string{true: "known", false: "no-id"}[tc.id > 0], func(t *testing.T) {
			for _, changed := range []bool{false, true} {
				guest := &provisioner.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
				prev := RowSnapshot{VMID: guest.VMID, Instance: guest.Instance, Name: guest.Name, Node: guest.Node, RunnerID: tc.id, State: tc.state, StateSince: time.Now().Add(-time.Hour)}
				if changed {
					guest.Instance = "7c694b73-ce40-403b-8044-22f7286f04aa"
				}
				fp := &fakeProv{listOwnedRet: []*provisioner.VM{guest}}
				st := newTestStore(t)
				mgr := newTestManager(t, st, fp, Config{RequireKnownGuests: true,
					PreviousRunning: map[int]RowSnapshot{guest.VMID: prev},
					RunnerLister:    func(context.Context) (map[string]RunnerInfo, error) { return nil, nil }})
				defer mgr.Close()
				before := time.Now()
				err := mgr.Adopt(t.Context())
				mgr.wg.Wait()
				require.Empty(t, fp.destroys)
				require.Empty(t, fp.starts)
				if changed || tc.want == "" {
					require.Error(t, err)
					_, getErr := st.Get(guest.VMID)
					require.ErrorIs(t, getErr, store.ErrNotFound)
					continue
				}
				require.NoError(t, err)
				row, err := st.Get(guest.VMID)
				require.NoError(t, err)
				require.Equal(t, tc.want, row.State)
				require.False(t, row.StateSince.Before(before))
				require.Equal(t, tc.id, row.RunnerID)
				require.Equal(t, guest.Instance, row.Instance)
				_, err = mgr.Acquire(t.Context(), 42, 1)
				require.Error(t, err, "a recovered guest must not run a new job")
			}
		})
	}
}
