package nodecap

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPoolRecoveryWaitsForEveryScaleSet(t *testing.T) {
	t.Parallel()
	rs := newResourceServer(t, []map[string]any{nodeRow("pve1", 59*gib, 64)})
	a := newAccountant(t, rs, func(o *Options) { o.RunnerMemoryLimitBytes = 44 * gib })
	a.BeginRecovery([]string{"app", "portal"})
	guests := []RecoveredGuest{{VMID: 10007, Node: "pve1", Shape: Shape{MemoryBytes: 16 * gib, VCPUs: 16}}}
	for range 2 {
		a.Recover("app", guests)
		_, ok, err := a.Reserve(t.Context(), "pve1", Shape{MemoryBytes: 4 * gib})
		require.NoError(t, err)
		require.False(t, ok)
	}
	a.Recover("portal", nil)
	st, err := a.Snapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(16*gib), st["pve1"].RunnerCommittedBytes)
	_, ok, err := a.Reserve(t.Context(), "pve1", Shape{MemoryBytes: 28 * gib})
	require.NoError(t, err)
	require.True(t, ok)
}

func TestPoolRecoveryStaleInventoryCannotResurrectConfirmedDeletion(t *testing.T) {
	t.Parallel()
	node := nodeRow("pve1", 59*gib, 64)
	rs := newResourceServer(t, []map[string]any{node, guestRow(10001, "pve1", 16*gib, 16)})
	a := newAccountant(t, rs, func(o *Options) { o.RunnerMemoryLimitBytes = 16 * gib })
	_, err := a.Snapshot(t.Context())
	require.NoError(t, err)
	a.ConfirmDestroyed(10001)
	settle()
	_, err = a.Snapshot(t.Context())
	require.NoError(t, err)
	require.False(t, a.HoldsVMID(10001))
	rs.setRows([]map[string]any{node})
	settle()
	_, ok, err := a.Reserve(t.Context(), "pve1", Shape{MemoryBytes: 16 * gib})
	require.NoError(t, err)
	require.True(t, ok)
}

func TestPoolRecoveryConfirmExternalRemoval(t *testing.T) {
	for _, tc := range []string{"present", "generic-404", "wrong-id", "pending", "confirmed", "id-reused"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			node := nodeRow("pve1", 59*gib, 64)
			var visible atomic.Bool
			var lookups atomic.Int32
			querying, proceed := make(chan struct{}), make(chan struct{})
			var released atomic.Bool
			unblock := func() {
				if released.CompareAndSwap(false, true) {
					close(proceed)
				}
			}
			defer unblock()
			rs := &resourceServer{}
			rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/cluster/resources":
					rows := []map[string]any{node}
					if visible.Load() {
						rows = append(rows, guestRow(10001, "pve1", 16*gib, 16))
					}
					writeJSON(w, map[string]any{"data": rows})
				case "/nodes/pve1/qemu/10001/config":
					if lookups.Add(1) == 1 && tc == "id-reused" {
						close(querying)
						<-proceed
					}
					if tc == "present" {
						writeJSON(w, map[string]any{"data": map[string]any{"name": "still-here"}})
						return
					}
					if tc == "generic-404" {
						http.NotFound(w, r)
						return
					}
					id := 10001
					if tc == "wrong-id" {
						id++
					}
					w.WriteHeader(http.StatusBadRequest)
					msg := fmt.Sprintf("Configuration file 'nodes/pve1/qemu-server/%d.conf' does not exist", id)
					writeJSON(w, map[string]any{"errors": map[string]string{"vm": msg}})
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			t.Cleanup(rs.Close)
			a := newAccountant(t, rs, func(o *Options) { o.RunnerMemoryLimitBytes = 16 * gib; o.Nodes = []string{"pve1"} })
			shape := Shape{MemoryBytes: 16 * gib, VCPUs: 16}
			reservation, ok, err := a.Reserve(t.Context(), "pve1", shape)
			require.NoError(t, err)
			require.True(t, ok)
			reservation.Bind(10001)
			if tc != "pending" {
				a.CloneCompleted(10001)
			}
			visible.Store(true)
			settle()
			_, err = a.Snapshot(t.Context())
			require.NoError(t, err)
			visible.Store(false)
			settle()
			if tc == "id-reused" {
				result := make(chan error, 1)
				go func() { _, err := a.Snapshot(t.Context()); result <- err }()
				select {
				case <-querying:
				case <-time.After(2 * time.Second):
					t.Fatal("no targeted read")
				}
				a.ConfirmDestroyed(10001)
				a.Recover("app", []RecoveredGuest{{VMID: 10001, Node: "pve1", Shape: shape}})
				unblock()
				require.NoError(t, <-result)
				require.True(t, a.HoldsVMID(10001), "late response released new claim")
				return
			}
			_, ok, err = a.Reserve(t.Context(), "pve1", shape)
			require.NoError(t, err)
			require.Equal(t, tc == "confirmed", ok)
			require.Equal(t, tc == "pending", lookups.Load() == 0)
		})
	}
}
