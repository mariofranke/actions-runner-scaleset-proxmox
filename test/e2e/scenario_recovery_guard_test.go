//go:build e2e

package e2e

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/tags"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/testutil/fakegithub"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/testutil/fakeproxmox"
)

// Preserve the two fake services, restart the actual app with a new
// in-memory store and inject a failed inventory read on its first attempt.
func TestE2E_SharedRestartDuringJob(t *testing.T) {
	t.Parallel()
	const set = "guard-set"
	p := fakeproxmox.New(t, fakeproxmox.Options{TaskDuration: 5 * time.Millisecond})
	g := fakegithub.New(t, fakegithub.Options{ScaleSet: fakegithub.ScaleSetOptions{Name: set}})
	g.SetStatistics(fakegithub.Statistics{TotalAssignedJobs: 1})
	opts := Options{
		FakeProxmox: p, FakeGitHub: g, ScaleSetName: set, MaxConcurrentRunners: 2,
		Profiles: []ProfileSpec{{Name: "small", CPUCores: 2, MemoryMB: 4096}},
		Capacity: &CapacitySpec{RunnerMemoryLimitMB: 45056, ReserveMemoryMB: 8192},
	}
	running := func(h *Harness) bool {
		return h.MetricValue(t, "scaleset_pool_size", formatLabel("state", "running")) == 1
	}
	h := Start(t, opts)
	require.Eventually(t, func() bool { return h.MetricValue(t, "scaleset_pool_size", formatLabel("state", "assigned")) == 1 }, 20*time.Second, 100*time.Millisecond)
	vmid, name := awaitAssignedVM(t, h, set)
	id, exists := g.JITMintIDForRunnerOn(set, name)
	require.True(t, exists)
	g.SetRunner(fakegithub.Runner{ID: int64(id), Name: name, Status: "online", Busy: true})
	require.NoError(t, g.PostJobStarted(name, id))
	require.Eventually(t, func() bool { return running(h) }, 10*time.Second, 100*time.Millisecond)
	identity := func() string {
		for _, v := range p.Snapshot() {
			if v.VMID == vmid && v.Running {
				return tags.InstanceOf(v.Tags)
			}
		}
		return ""
	}
	before := identity()
	require.NotEmpty(t, before)
	h.Stop(t)
	require.Equal(t, before, identity())
	var scans, writes atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/nodes/pve1/qemu" && scans.Add(1) == 1 {
			http.Error(w, "injected inventory failure", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		p.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(api.Close)
	opts.FakeProxmox = &fakeproxmox.Server{Server: api}
	recovered := Start(t, opts)
	require.GreaterOrEqual(t, scans.Load(), int32(2), "listener became ready before successful adoption")
	require.Eventually(t, func() bool { return running(recovered) }, 10*time.Second, 100*time.Millisecond)
	require.Equal(t, before, identity())
	require.Zero(t, writes.Load(), "adoption must issue no Proxmox writes")
	require.Empty(t, g.RunnerDeletions())
	require.Equal(t, 1, g.JITMintCountFor(set))
	t.Log("active guest recovered with identical generation and registration after failed inventory read")
	g.SetStatistics(fakegithub.Statistics{})
	require.NoError(t, g.PostJobCompleted(name, id))
	require.Eventually(t, func() bool {
		for _, v := range p.Snapshot() {
			if v.VMID == vmid {
				return false
			}
		}
		return len(g.RunnerDeletions()) == 1
	}, 15*time.Second, 100*time.Millisecond)
	require.Equal(t, []int64{int64(id)}, g.RunnerDeletions())
}
