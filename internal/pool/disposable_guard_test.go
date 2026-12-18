package pool

import (
	"testing"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/stretchr/testify/require"
)

func TestStoppedSharedGuestCannotServeNewDemand(t *testing.T) {
	guest := &provisioner.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
	fp := &fakeProv{listOwnedRet: []*provisioner.VM{guest}, powerStateBy: map[int]string{guest.VMID: "stopped"}}
	st := newTestStore(t)
	mgr := newTestManager(t, st, fp, Config{RequireKnownGuests: true})
	defer mgr.Close()
	require.NoError(t, mgr.Adopt(t.Context()))
	mgr.SetDesiredCount(1)
	mgr.reconcileOnce(t.Context())
	mgr.wg.Wait()
	require.NotContains(t, fp.starts, guest.VMID, "a stopped disposable guest may still have the previous job's disk")
	require.Equal(t, []int{guest.VMID}, fp.destroys)
	_, err := st.Get(guest.VMID)
	require.ErrorIs(t, err, store.ErrNotFound)
}
