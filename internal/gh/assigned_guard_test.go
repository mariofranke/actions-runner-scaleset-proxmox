package gh

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/pool"
)

func TestSharedAssignmentIgnoresInconsistentGitHub(t *testing.T) {
	old := pool.RowSnapshot{VMID: 2004, RunnerID: 5, JobID: 7, Name: "gh-runner-test-2004", State: "assigned", StateSince: time.Now().Add(-2 * time.Hour)}
	mgr := &fakeManager{rows: []pool.RowSnapshot{old}}
	srv := runnersServer(t, nil)
	t.Cleanup(srv.Close)
	cfg := baseCfg()
	cfg.RunningOfflineGrace = 5 * time.Minute
	r, err := New(cfg, newTestClient(t, srv), mgr, &stubProv{}, silentLogger(), nil)
	require.NoError(t, err)
	for _, gr := range []pool.RunnerInfo{{ID: 5, Busy: true, Online: false}, {ID: 6, Online: true}, {ID: 6, Online: true, Busy: true}} {
		r.applyMatrix(t.Context(), mgr.rows, map[string]pool.RunnerInfo{old.Name: gr}, false)
		require.Empty(t, mgr.destroyCalls)
		require.Empty(t, mgr.promoteCalls)
	}
	r.applyMatrix(t.Context(), mgr.rows, map[string]pool.RunnerInfo{old.Name: {ID: 5, Online: true, Busy: true}}, false)
	require.Len(t, mgr.promoteCalls, 1)
}
