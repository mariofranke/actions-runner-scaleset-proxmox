//go:build e2e

package e2e

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/tags"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/testutil/fakegithub"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/testutil/fakeproxmox"
)

// A real listener session fails, its ephemeral registration disappears,
// and JobCompleted is lost. Keep the VM powered on until the retry can
// be inspected. PowerOff represents the template's ExecStopPost action.
func TestE2E_SupervisorGapAfterJob(t *testing.T) { exerciseListenerGap(t, true) }

// Interrupt after successful JIT delivery but before the first JobStarted.
func TestE2E_SupervisorGapBeforeStart(t *testing.T) { exerciseListenerGap(t, false) }

func exerciseListenerGap(t *testing.T, started bool) {
	t.Helper()
	t.Setenv("SCALESET_GITHUB_RUNNING_IDLE_GRACE", "35m")
	t.Setenv("SCALESET_GITHUB_RUNNING_OFFLINE_GRACE", "5m")
	const set = "retry-small"
	p := fakeproxmox.New(t, fakeproxmox.Options{TaskDuration: 5 * time.Millisecond})
	g := fakegithub.New(t, fakegithub.Options{ScaleSet: fakegithub.ScaleSetOptions{Name: set}})
	g.SetStatistics(fakegithub.Statistics{TotalAssignedJobs: 1})
	h := Start(t, Options{FakeProxmox: p, FakeGitHub: g, ScaleSetName: set, MaxConcurrentRunners: 1,
		Profiles: []ProfileSpec{{Name: "small", CPUCores: 2, MemoryMB: 4096}},
		Capacity: &CapacitySpec{RunnerMemoryLimitMB: 4096, ReserveMemoryMB: 8192}})
	require.Eventually(t, func() bool { return h.MetricValue(t, "scaleset_pool_size", formatLabel("state", "assigned")) == 1 }, 20*time.Second, 100*time.Millisecond)
	vmid, name := awaitAssignedVM(t, h, set)
	id, ok := g.JITMintIDForRunnerOn(set, name)
	require.True(t, ok)
	g.SetRunner(fakegithub.Runner{ID: int64(id), Name: name, Status: "online", Busy: started})
	state := "assigned"
	if started {
		state = "running"
		require.NoError(t, g.PostJobStarted(name, id))
	}
	committed := func() float64 {
		return h.MetricValue(t, "scaleset_runner_memory_committed_bytes", formatLabel("node", "pve1"))
	}
	guest := func() string {
		for _, v := range p.Snapshot() {
			if v.VMID == vmid && v.Running {
				return tags.InstanceOf(v.Tags)
			}
		}
		return ""
	}
	require.Eventually(t, func() bool {
		return h.MetricValue(t, "scaleset_pool_size", formatLabel("state", state)) == 1 && committed() == 4<<30
	}, 12*time.Second, 100*time.Millisecond)
	before := guest()
	require.NotEmpty(t, before)
	previous := g.ActiveSessionID(set)
	require.NotEmpty(t, previous)
	g.SetStatistics(fakegithub.Statistics{})
	require.NoError(t, g.InterruptAndUnregister(set, int64(id)))
	client := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		resp, err := client.Get(h.ObsURL + "/readyz")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusServiceUnavailable
	}, 3*time.Second, 50*time.Millisecond, "the terminated listener still reported ready")
	retry := func() bool { current := g.ActiveSessionID(set); return current != "" && current != previous }
	require.Eventually(t, retry, 10*time.Second, 100*time.Millisecond, "failed to resume the session for a known guest")
	h.WaitReady(t, 5*time.Second)
	require.Eventually(t, func() bool {
		return h.MetricValue(t, "scaleset_pool_size", formatLabel("state", "running")) == 1
	}, 5*time.Second, 100*time.Millisecond, "a bound guest needs the running grace period")
	t.Logf("listener resumed with the same guest and no GitHub registration (JobStarted=%t)", started)
	require.Equal(t, before, guest(), "do not kill a possibly active runner based on a missing registration")
	require.Equal(t, float64(4<<30), committed())
	require.Equal(t, 1, g.JITMintCountFor(set))
	require.NoError(t, p.PowerOff(vmid))
	require.Eventually(t, func() bool {
		for _, v := range p.Snapshot() {
			if v.VMID == vmid {
				return false
			}
		}
		return retry() && committed() == 0
	}, 24*time.Second, 100*time.Millisecond, "release after verified poweroff")
	require.Equal(t, 1, g.JITMintCountFor(set))
	require.LessOrEqual(t, len(g.RunnerDeletions()), 1)
	t.Log("after poweroff: VM gone, 0 MiB committed, no replacement JIT")
}
