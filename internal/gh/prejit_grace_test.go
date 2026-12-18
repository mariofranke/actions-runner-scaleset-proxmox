package gh

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/config"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/nodeselector"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/observability"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/pool"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

type retryProvisioner struct {
	*stubProv
	deleted chan provisioner.VM
}

func (p *retryProvisioner) Destroy(_ context.Context, v *provisioner.VM) error {
	p.deleted <- *v
	return nil
}

// Start at adoption with a real store. Advance the reconciliation clock
// only after the new state has a timestamp, without waiting five minutes.
func TestRetryBeforeRegistrationGrace(t *testing.T) {
	ctx := t.Context()
	st, err := store.New()
	require.NoError(t, err)
	sel, err := nodeselector.NewSingle("pve1")
	require.NoError(t, err)
	obs := observability.NewMetrics(prometheus.NewRegistry())
	guest := &provisioner.VM{VMID: 10001, Node: "pve1", Name: "gh-runner-test-10001", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
	p := &retryProvisioner{stubProv: &stubProv{owned: []*provisioner.VM{guest}}, deleted: make(chan provisioner.VM, 4)}
	mgr, err := pool.NewManager(pool.Config{ScaleSetName: "test", VMNamePrefix: "gh-runner-test-", TemplateNode: "pve1",
		MaxConcurrentRunners: 1, BootMaxAttempts: 3, ReconcileInterval: time.Second, RequireKnownGuests: true,
		VMIDRange:    config.VMIDRange{Min: 10000, Max: 10009},
		RunnerLister: func(context.Context) (map[string]pool.RunnerInfo, error) { return nil, nil },
		PreviousRunning: map[int]pool.RowSnapshot{guest.VMID: {VMID: guest.VMID, Name: guest.Name, Node: guest.Node,
			Instance: guest.Instance, State: "booting", StateSince: time.Now().Add(-time.Hour)}}}, st, p, sel, silentLogger(), obs)
	require.NoError(t, err)
	defer mgr.(interface{ Close() }).Close()
	require.NoError(t, mgr.Adopt(ctx))
	rows, err := mgr.ListRows(ctx)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "assigned", rows[0].State)

	cfg := baseCfg()
	cfg.ReportOnlyOrphans = true
	cfg.RequireBoundRunner = true
	cfg.AssignedGrace = 5 * time.Minute
	cfg.RunningOfflineGrace = 5 * time.Minute
	cfg.RunningIdleGrace = 35 * time.Minute
	server := httptest.NewServer(nil)
	t.Cleanup(server.Close)
	r, err := New(cfg, newTestClient(t, server), mgr, p, silentLogger(), obs)
	require.NoError(t, err)
	cutoff := rows[0].StateSince.Add(cfg.AssignedGrace)
	r.now = func() time.Time { return cutoff.Add(-time.Nanosecond) }
	r.applyMatrix(ctx, rows, nil, false)
	// A stale entry for the same name must neither promote nor take the
	// shorter offline path. It belongs to a different registration.
	for _, info := range []pool.RunnerInfo{{ID: 70, Online: true, Busy: true}, {ID: 70, Online: false}} {
		r.applyMatrix(ctx, rows, map[string]pool.RunnerInfo{guest.Name: info}, false)
		still, err := mgr.ListRows(ctx)
		require.NoError(t, err)
		require.Equal(t, rows, still, "a name alone must not bind or remove the guest")
	}
	r.now = func() time.Time { return cutoff }
	r.applyMatrix(ctx, rows, nil, true)
	still, err := mgr.ListRows(ctx)
	require.NoError(t, err)
	require.Equal(t, rows, still, "neither an early nor a truncated observation may delete the guest")
	r.applyMatrix(ctx, rows, nil, false)
	select {
	case got := <-p.deleted:
		require.Equal(t, guest.VMID, got.VMID)
		require.Equal(t, guest.Instance, got.Instance)
	case <-time.After(2 * time.Second):
		t.Fatal("confirmed absence after the full grace period must release the pre-JIT guest")
	}
	require.Eventually(t, func() bool { _, err := st.Get(guest.VMID); return err == store.ErrNotFound }, time.Second, 10*time.Millisecond)
	require.Empty(t, p.deleted)
}
