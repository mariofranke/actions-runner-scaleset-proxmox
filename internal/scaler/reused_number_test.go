package scaler

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/config"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/nodeselector"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/observability"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/pool"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// The name and VMID have been re-used. The current JIT registration is 71.
// Deliver events from the previous registration, and positive controls.
func TestReusedNumberWithLateGitHubEvent(t *testing.T) {
	const name = "gh-runner-test-10001"
	for _, tc := range []struct {
		label    string
		saved    int64
		event    int
		complete bool
		from     store.State
		valid    bool
	}{
		{"old-start", 71, 70, false, store.StateAssigned, false},
		{"old-metadata", 71, 70, false, store.StateRunning, false},
		{"old-end", 71, 70, true, store.StateRunning, false},
		{"old-end-before-start", 71, 70, true, store.StateAssigned, false},
		{"unbound-start", 0, 70, false, store.StateAssigned, false},
		{"unbound-end", 0, 70, true, store.StateAssigned, false},
		{"no-event-id", 71, 0, true, store.StateRunning, false},
		{"no-start-id", 71, 0, false, store.StateAssigned, false},
		{"correct-start", 71, 71, false, store.StateAssigned, true},
		{"correct-end", 71, 71, true, store.StateRunning, true},
		{"correct-end-before-start", 71, 71, true, store.StateAssigned, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			ctx := t.Context()
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			st, err := store.New()
			require.NoError(t, err)
			sel, err := nodeselector.NewSingle("pve1")
			require.NoError(t, err)
			prov := stubProvForScaler{}
			metrics := observability.NewMetrics(prometheus.NewRegistry())
			mgr, err := pool.NewManager(pool.Config{ScaleSetName: "test", VMNamePrefix: "gh-runner-test-", TemplateNode: "pve1",
				MaxConcurrentRunners: 1, BootMaxAttempts: 3, ReconcileInterval: time.Second, RequireKnownGuests: true,
				VMIDRange: config.VMIDRange{Min: 10000, Max: 10009}}, st, prov, sel, log, metrics)
			require.NoError(t, err)
			defer mgr.(interface{ Close() }).Close()
			sc := New(Config{ScaleSetID: 1, ScaleSetName: "test", NamePrefix: "gh-runner-test-"}, nil, mgr, prov, log, metrics)
			const vmid = 10001
			require.NoError(t, st.Insert(&store.VM{VMID: vmid, Name: name, Node: "pve1", State: tc.from, PoolKind: store.PoolKindHot,
				Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1", Profile: "default", RunnerID: tc.saved, Org: "current", Repo: "current/app"}))
			before, err := st.Get(vmid)
			require.NoError(t, err)
			if tc.complete {
				err = sc.HandleJobCompleted(ctx, &scaleset.JobCompleted{RunnerName: name, RunnerID: tc.event})
			} else {
				err = sc.HandleJobStarted(ctx, &scaleset.JobStarted{RunnerName: name, RunnerID: tc.event,
					JobMessageBase: scaleset.JobMessageBase{OwnerName: "event", RepositoryName: "repo"}})
			}
			require.NoError(t, err)
			if tc.valid && tc.complete {
				require.Eventually(t, func() bool { _, err := st.Get(vmid); return err == store.ErrNotFound }, time.Second, 10*time.Millisecond)
				return
			}
			after, err := st.Get(vmid)
			require.NoError(t, err)
			if !tc.valid {
				require.Equal(t, before, after, "a stale event must be a complete no-op")
			} else {
				require.Equal(t, store.StateRunning, after.State)
				require.Equal(t, int64(71), after.RunnerID)
				require.Equal(t, "event/repo", after.Repo)
			}
		})
	}
}
