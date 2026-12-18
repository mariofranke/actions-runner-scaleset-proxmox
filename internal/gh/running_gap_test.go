package gh

import (
	"github.com/stretchr/testify/require"
	"testing"
	"time"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/pool"
)

func TestRunningGapGrace(t *testing.T) {
	t.Parallel()
	srv := runnersServer(t, nil)
	defer srv.Close()
	cfg := baseCfg()
	cfg.RunningOfflineGrace = 5 * time.Minute
	now := time.Now()
	row := pool.RowSnapshot{VMID: 2004, RunnerID: 5, JobID: 7, Name: "gh-runner-test-2004", State: "running", StateSince: now.Add(-2 * time.Hour)}
	mgr := &fakeManager{rows: []pool.RowSnapshot{row}}
	r, err := New(cfg, newTestClient(t, srv), mgr, &stubProv{}, silentLogger(), nil)
	require.NoError(t, err)
	r.now = func() time.Time { return now }
	poll := func(advance time.Duration, status string) {
		t.Helper()
		now = now.Add(advance)
		runners := map[string]pool.RunnerInfo{}
		switch status {
		case "offline":
			runners[row.Name] = pool.RunnerInfo{ID: 5}
		case "busy":
			runners[row.Name] = pool.RunnerInfo{ID: 5, Online: true, Busy: true}
		}
		r.applyMatrix(t.Context(), mgr.rows, runners, status == "partial")
	}
	poll(0, "missing")
	poll(4*time.Minute, "offline")
	poll(2*time.Minute, "busy")
	require.Empty(t, mgr.destroyCalls)
	poll(time.Minute, "missing")
	poll(6*time.Minute, "partial")
	poll(time.Minute, "missing")
	require.Empty(t, mgr.destroyCalls)
	mgr.rows[0].JobID++
	poll(6*time.Minute, "offline")
	poll(4*time.Minute, "offline")
	require.Empty(t, mgr.destroyCalls, "a new job cannot inherit a previous gap")
	poll(time.Minute, "missing")
	require.Len(t, mgr.destroyCalls, 1)
	require.Equal(t, 2004, mgr.destroyCalls[0].VMID)
}
