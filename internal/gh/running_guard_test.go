package gh

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/pool"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
)

func TestGuardRequiresJobAgeAndConsecutiveObservations(t *testing.T) {
	for _, state := range []string{"idle", "offline", "missing"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			row := pool.RowSnapshot{VMID: 2004, RunnerID: 5, JobID: 7, Name: "gh-runner-test-2004", State: "running", StateSince: now}
			mgr := &fakeManager{rows: []pool.RowSnapshot{row}}
			srv := runnersServer(t, nil)
			t.Cleanup(srv.Close)
			cfg := baseCfg()
			cfg.RunningOfflineGrace = 5 * time.Minute
			cfg.RunningIdleGrace = 35 * time.Minute
			r, err := New(cfg, newTestClient(t, srv), mgr, &stubProv{}, silentLogger(), nil)
			require.NoError(t, err)
			r.now = func() time.Time { return now }
			poll := func(minute int, status string) {
				now = row.StateSince.Add(time.Duration(minute) * time.Minute)
				runners := map[string]pool.RunnerInfo{}
				gr := pool.RunnerInfo{ID: 5, Online: status != "offline", Busy: status == "busy"}
				if status == "other-id" {
					gr.ID = 6
				}
				if status != "missing" {
					runners[row.Name] = gr
				}
				r.applyMatrix(t.Context(), mgr.rows, runners, status == "partial")
			}
			for minute := 10; minute < 35; minute++ {
				poll(minute, state)
			}
			require.Empty(t, mgr.destroyCalls, "a new observation window must preserve minimum job age")
			poll(35, "busy")
			poll(36, state)
			poll(41, "partial")
			poll(42, state)
			poll(47, "other-id")
			poll(48, state)
			poll(52, state)
			require.Empty(t, mgr.destroyCalls)
			poll(53, state)
			require.Len(t, mgr.destroyCalls, 1, "a confirmed, sustained observation must still allow cleanup")
		})
	}
}

func TestGuardResetsAfterRequestFailure(t *testing.T) {
	t.Parallel()
	now := time.Now()
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "rejected", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total_count":0,"runners":[]}`))
	}))
	t.Cleanup(srv.Close)
	mgr := &fakeManager{rows: []pool.RowSnapshot{{VMID: 2004, RunnerID: 5, JobID: 7, Name: "gh-runner-test-2004", State: "running", StateSince: now.Add(-2 * time.Hour)}}}
	cfg := baseCfg()
	cfg.RunningOfflineGrace = 5 * time.Minute
	r, err := New(cfg, newTestClient(t, srv), mgr, &stubProv{}, silentLogger(), nil)
	require.NoError(t, err)
	r.now = func() time.Time { return now }
	require.NoError(t, r.Tick(t.Context()))
	now = now.Add(4 * time.Minute)
	fail.Store(true)
	require.Error(t, r.Tick(t.Context()))
	now = now.Add(2 * time.Minute)
	fail.Store(false)
	require.NoError(t, r.Tick(t.Context()))
	require.Empty(t, mgr.destroyCalls)
	now = now.Add(5 * time.Minute)
	require.NoError(t, r.Tick(t.Context()))
	require.Len(t, mgr.destroyCalls, 1)
}

func TestSharedOrphansAreReportOnly(t *testing.T) {
	t.Parallel()
	var mutations atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			mutations.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	cfg := baseCfg()
	cfg.ReportOnlyOrphans = true
	prov := &stubProv{owned: []*provisioner.VM{{VMID: 10001, Name: "gh-runner-test-10001", Node: "pve1"}}}
	r, err := New(cfg, newTestClient(t, srv), &fakeManager{}, prov, silentLogger(), nil)
	require.NoError(t, err)
	now := time.Now()
	r.now = func() time.Time { return now }
	ctx := context.Background()
	for range 3 {
		r.cleanupOrphanRunners(ctx, nil, map[string]pool.RunnerInfo{"gh-runner-test-10001": {ID: 11, Online: true}}, false)
		r.sweepProxmoxOrphans(ctx, nil)
		now = now.Add(cfg.OrphanGrace + time.Minute)
	}
	require.Empty(t, prov.destroys)
	require.Zero(t, mutations.Load())
}
