package nodecap

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRunnerBudgetAdmitsAtMostElevenConcurrentSmallJobs(t *testing.T) {
	t.Parallel()
	rs := newResourceServer(t, []map[string]any{nodeRow("pve1", 256*gib, 64)})
	a := newAccountant(t, rs, func(o *Options) {
		o.RunnerMemoryLimitBytes = 44 * gib
		o.Refresh = time.Minute // no clone is visible to Proxmox yet
	})
	var wg sync.WaitGroup
	var admitted, errors atomic.Int32
	start := make(chan struct{})
	for i := range 64 {
		wg.Go(func() {
			<-start
			r, ok, err := a.Reserve(t.Context(), "pve1", Shape{MemoryBytes: 4 * gib, VCPUs: 2})
			if err != nil {
				errors.Add(1)
				return
			}
			if ok {
				r.Bind(10000 + i)
				admitted.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	require.Zero(t, errors.Load())
	require.Equal(t, int32(11), admitted.Load())
	st, err := a.Snapshot(t.Context())
	require.NoError(t, err)
	require.Zero(t, st["pve1"].AvailableBytes)
	require.Equal(t, uint64(44*gib), st["pve1"].RunnerLimitBytes)
	require.Equal(t, uint64(44*gib), st["pve1"].RunnerCommittedBytes)
}

func TestRunnerBudgetUsesTighterOfPhysicalAndManagedLimit(t *testing.T) {
	t.Parallel()
	tagged := stoppedGuestRow(888, "pve1", 8*gib, 4)
	tagged["tags"] = ownerTags(t, "large")
	rs := newResourceServer(t, []map[string]any{
		nodeRow("pve1", 59*gib, 64), nodeRow("pve2", 59*gib, 64),
		guestRow(10001, "pve1", 16*gib, 16), stoppedGuestRow(10002, "pve1", 4*gib, 2), tagged,
		guestRow(201, "pve1", 4*gib, 2), stoppedGuestRow(202, "pve1", 128*gib, 4),
		guestRow(203, "pve2", 24*gib, 8), guestRow(10003, "pve2", 8*gib, 4),
	})
	a := newAccountant(t, rs, func(o *Options) {
		o.RunnerMemoryLimitBytes = 44 * gib
		o.ReserveBytes = 8 * gib
		o.OwnerScaleSets = []string{"large"}
	})
	st, err := a.Snapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(16*gib), st["pve1"].AvailableBytes) // 44 - 16 - 4 - 8
	require.Equal(t, uint64(19*gib), st["pve2"].AvailableBytes) // 59 - 8 - 24 - 8
	_, ok, err := a.Reserve(t.Context(), "pve1", Shape{MemoryBytes: 16 * gib})
	require.NoError(t, err)
	require.True(t, ok)
	fits, err := a.Fits(t.Context(), Shape{MemoryBytes: 4 * gib}, []string{"pve1", "pve2"})
	require.NoError(t, err)
	require.False(t, fits["pve1"])
	require.True(t, fits["pve2"])
}

func TestRunnerBudgetHoldsClaimAcrossPartialAndMissingRows(t *testing.T) {
	t.Parallel()
	node := nodeRow("pve1", 128*gib, 64)
	rs := newResourceServer(t, []map[string]any{node})
	a := newAccountant(t, rs, func(o *Options) {
		o.RunnerMemoryLimitBytes = 16 * gib
		o.ReservationTTL = time.Millisecond
	})
	shape := Shape{MemoryBytes: 16 * gib, VCPUs: 16}
	r, ok, err := a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.True(t, ok)
	settle() // VMID allocation took longer than the ordinary claim TTL
	_, ok, err = a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.False(t, ok)
	r.Bind(10001)
	for _, observed := range []uint64{0, 2, 16, 0} {
		rows := []map[string]any{node}
		if observed > 0 {
			rows = append(rows, guestRow(10001, "pve1", observed*gib, 2))
		}
		rs.setRows(rows)
		settle()
		st, err := a.Snapshot(t.Context())
		require.NoError(t, err)
		require.Equal(t, uint64(16*gib), st["pve1"].CommittedBytes)
		require.Zero(t, st["pve1"].AvailableBytes)
	}
	r.Release() // cleanup was requested, but deletion is not yet confirmed
	a.ConfirmDestroyed(10002)
	_, ok, err = a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.False(t, ok)
	a.ConfirmDestroyed(10001)
	r, ok, err = a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.True(t, ok)
	r.Release() // VMID allocation failed before Bind
	st, err := a.Snapshot(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(16*gib), st["pve1"].AvailableBytes)
}

func TestRunnerBudgetRefusesStaleDataAndUnconfirmedEviction(t *testing.T) {
	t.Parallel()
	rs := newResourceServer(t, []map[string]any{
		nodeRow("pve1", 128*gib, 64), guestRow(10001, "pve1", 48*gib, 16),
	})
	a := newAccountant(t, rs, func(o *Options) { o.RunnerMemoryLimitBytes = 44 * gib })
	shape := Shape{MemoryBytes: 4 * gib}
	_, ok, err := a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.False(t, ok)
	_, ok, err = a.ReserveFreeing(t.Context(), "pve1", shape, []int{10001})
	require.NoError(t, err)
	require.False(t, ok)
	rs.setFailing(true)
	settle()
	_, ok, err = a.Reserve(t.Context(), "pve1", shape)
	require.ErrorIs(t, err, ErrNoSnapshot)
	require.False(t, ok)
	rs.setFailing(false)
	rs.setRows([]map[string]any{nodeRow("pve1", 128*gib, 64)})
	_, ok, err = a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.False(t, ok, "a missing row alone does not confirm a manual deletion")
	a.ConfirmDestroyed(10001)
	_, ok, err = a.Reserve(t.Context(), "pve1", shape)
	require.NoError(t, err)
	require.True(t, ok)
}
