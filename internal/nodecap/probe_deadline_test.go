package nodecap

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPoolRecoveryBoundsAllProbesTogether(t *testing.T) {
	t.Parallel()
	node := nodeRow("pve1", 59*gib, 64)
	rs := &resourceServer{}
	var probes atomic.Int32
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cluster/resources" {
			writeJSON(w, map[string]any{"data": []map[string]any{node}})
			return
		}
		probes.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(15 * time.Second):
			t.Error("probe did not honor the shared deadline")
		}
	}))
	t.Cleanup(rs.Close)
	a := newAccountant(t, rs, func(o *Options) {
		o.RunnerMemoryLimitBytes = 32 * gib
		o.Nodes = []string{"pve1"}
	})
	shape := Shape{MemoryBytes: 16 * gib, VCPUs: 16}
	a.Recover("app", []RecoveredGuest{{VMID: 10001, Node: "pve1", Shape: shape}, {VMID: 10002, Node: "pve1", Shape: shape}})
	start := time.Now()
	_, ok, err := a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.False(t, ok, "a timeout must never release runner memory")
	require.Less(t, time.Since(start), 13*time.Second)
	require.Equal(t, int32(1), probes.Load(), "a second probe cannot start after the shared deadline")
	require.True(t, a.HoldsVMID(10001))
	require.True(t, a.HoldsVMID(10002))
}
