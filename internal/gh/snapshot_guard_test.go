package gh

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/config"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/nodeselector"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/observability"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/pool"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// Simulate a callback arriving exactly after ListRows, before applyMatrix.
// Use the real manager and store. A mock that only records force calls
// cannot tell whether the new state is still protected.
func TestSnapshotDoesNotOverrideJobStarted(t *testing.T) {
	ctx := t.Context()
	st, err := store.New()
	require.NoError(t, err)
	sel, err := nodeselector.NewSingle("pve1")
	require.NoError(t, err)
	m := observability.NewMetrics(prometheus.NewRegistry())
	prov := &stubProv{}
	mgr, err := pool.NewManager(pool.Config{ScaleSetName: "test", VMNamePrefix: "gh-runner-test-", TemplateNode: "pve1",
		MaxConcurrentRunners: 1, BootMaxAttempts: 3, ReconcileInterval: time.Second, RequireKnownGuests: true,
		VMIDRange: config.VMIDRange{Min: 10000, Max: 10009}}, st, prov, sel, silentLogger(), m)
	require.NoError(t, err)
	defer mgr.(interface{ Close() }).Close()
	cfg := baseCfg()
	cfg.ReportOnlyOrphans = true
	cfg.RunningOfflineGrace = 5 * time.Minute
	cfg.RunningIdleGrace = 35 * time.Minute
	server := httptest.NewServer(nil)
	t.Cleanup(server.Close)
	r, err := New(cfg, newTestClient(t, server), mgr, prov, silentLogger(), m)
	require.NoError(t, err)
	const id = 10001
	row := &store.VM{VMID: id, Node: "pve1", Name: "gh-runner-test-10001", Profile: "default", PoolKind: store.PoolKindHot,
		State: store.StateAssigned, StateSince: time.Now().Add(-10 * time.Minute), RunnerID: 7, JobID: 8, Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1"}
	require.NoError(t, st.Insert(row))
	old, err := mgr.ListRows(ctx)
	require.NoError(t, err)
	require.Len(t, old, 1)
	require.Equal(t, "assigned", old[0].State)
	require.NoError(t, mgr.MarkRunning(ctx, id, row.RunnerID))
	r.applyMatrix(ctx, old, nil, false)
	fresh, err := st.Get(id)
	require.NoError(t, err, "cleanup removed a newly running job")
	require.Equal(t, store.StateRunning, fresh.State, "stale assigned observation cancelled a newly running job")
}
