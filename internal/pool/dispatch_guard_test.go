package pool

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/config"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/nodecap"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/testutil/fakeproxmox"
)

// Inject the same status before and at the clone boundary, through the
// real HTTP client. Only the former proves no remote clone can appear.
func TestCloneDispatchBoundary(t *testing.T) {
	for _, stage := range []string{"template-read", "clone-post"} {
		t.Run(stage, func(t *testing.T) {
			const unit = uint64(1 << 30)
			api := fakeproxmox.New(t, fakeproxmox.Options{Nodes: []string{"pve1"}, NodeCapacity: map[string]fakeproxmox.NodeCapacity{"pve1": {MemoryBytes: 59 * unit, CPUs: 64}}})
			var armed atomic.Bool
			var injected, posts, otherWrites atomic.Int32
			proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if armed.Load() {
					post := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/9000/clone")
					if post {
						posts.Add(1)
					} else if r.Method != http.MethodGet {
						otherWrites.Add(1)
					}
					if (stage == "template-read" && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/9000/")) || (stage == "clone-post" && post) {
						injected.Add(1)
						http.Error(w, "test failure", http.StatusForbidden)
						return
					}
				}
				api.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(proxy.Close)
			prov, err := provisioner.New(t.Context(), config.ProxmoxConfig{Endpoint: proxy.URL, InsecureSkipVerify: true, Auth: config.ProxmoxAuth{TokenID: "test@pve!demo", TokenSecret: "synthetic"}, TemplateVMID: 9000}, "test", "gh-runner-test-", provisioner.Options{}, nil)
			require.NoError(t, err)
			ac, err := nodecap.New(prov.Client(), nodecap.Options{Nodes: []string{"pve1"}, RunnerMemoryLimitBytes: 16 * unit, ReserveBytes: 8 * unit, CPUOvercommit: 1, OwnedVMIDs: []nodecap.VMIDRange{{Min: 10000, Max: 10009}}})
			require.NoError(t, err)
			alloc := newCountingAllocator()
			mgr := newTestManager(t, newTestStore(t), prov, Config{Capacity: ac, VMIDRange: config.VMIDRange{Min: 10000, Max: 10009}, Profiles: []ProfileSettings{{Name: "large", MemoryMB: 16384, CPUCores: 16, MaxConcurrentRunners: 1, IPAM: alloc}}})
			defer mgr.Close()
			armed.Store(true)
			var id int
			mgr.runClone("large", store.PoolKindHot, true, &id, func() {})
			mgr.wg.Wait()
			require.Positive(t, injected.Load())
			require.GreaterOrEqual(t, id, 10000)
			require.Zero(t, otherWrites.Load(), "a failed clone cannot authorize another Proxmox mutation")
			row, rowErr := mgr.store.Get(id)
			_, _, held := alloc.snapshot()
			another, ok, err := ac.Reserve(t.Context(), "pve1", nodecap.Shape{MemoryBytes: 16 * unit, VCPUs: 16})
			require.NoError(t, err)
			if ok {
				defer another.Release()
			}
			t.Logf("stage=%s posts=%d lease=%d reserved=%t retry=%t", stage, posts.Load(), held, ac.HoldsVMID(id), ok)
			if stage == "template-read" {
				require.Zero(t, posts.Load())
				require.ErrorIs(t, rowErr, store.ErrNotFound)
				require.Zero(t, held)
				require.False(t, ac.HoldsVMID(id))
				require.True(t, ok, "pre-dispatch failure must permit a new 16 GiB clone")
			} else {
				require.Equal(t, int32(1), posts.Load())
				require.NoError(t, rowErr)
				require.Equal(t, store.StatePoison, row.State)
				require.True(t, row.ClonePending)
				require.Equal(t, 1, held)
				require.True(t, ac.HoldsVMID(id))
				require.False(t, ok, "dispatch result is ambiguous")
			}
		})
	}
}

// A delayed ready notification must never resurrect a row claimed by
// the stuck-state sweep. Keep the row visible by forcing Delete to fail.
func TestLateBootAfterSweep(t *testing.T) {
	st := newTestStore(t)
	fp := &fakeProv{destroyErr: errors.New("hold delete for inspection")}
	mgr := newTestManager(t, st, fp, Config{})
	defer mgr.Close()
	row := &store.VM{VMID: 10002, Node: "pve1", Name: "gh-runner-test-10002", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1", Profile: defaultProfileName, PoolKind: store.PoolKindHot, State: store.StateBooting, UpdatedAt: time.Now().Add(-6 * time.Minute)}
	require.NoError(t, st.Insert(row))
	mgr.sweepStuckRows()
	mgr.wg.Wait()
	draining, err := st.Get(row.VMID)
	require.NoError(t, err)
	require.Equal(t, store.StateDraining, draining.State)
	mgr.runBootInline(t.Context(), &provisioner.VM{VMID: row.VMID, Node: row.Node, Name: row.Name, Instance: row.Instance}, row)
	after, err := st.Get(row.VMID)
	require.NoError(t, err)
	require.Equal(t, store.StateDraining, after.State, "delayed boot reply resurrected a draining guest")
	require.Len(t, fp.destroys, 1)
}

func TestLateBootFailureCannotDeleteReplacement(t *testing.T) {
	for _, state := range []store.State{store.StateBooting, store.StateRunning} {
		t.Run(string(state), func(t *testing.T) {
			st := newTestStore(t)
			fp := &fakeProv{waitErr: errors.New("late agent timeout")}
			mgr := newTestManager(t, st, fp, Config{RequireKnownGuests: true})
			defer mgr.Close()
			old := &store.VM{VMID: 10002, Node: "pve1", Name: "gh-runner-test-10002", Instance: "e3fd0373-90ac-4417-9d49-9d4025a574b1", Profile: defaultProfileName, PoolKind: store.PoolKindHot, State: store.StateBooting}
			replacement := old.Clone()
			replacement.State = state
			replacement.Instance = "7c694b73-ce40-403b-8044-22f7286f04aa"
			require.NoError(t, st.Insert(replacement))
			mgr.runBootInline(t.Context(), &provisioner.VM{VMID: old.VMID, Instance: old.Instance, Node: old.Node, Name: old.Name}, old)
			mgr.wg.Wait()
			require.Empty(t, fp.destroys, "a failure from a previous boot selected the current VM for deletion")
			got, err := st.Get(old.VMID)
			require.NoError(t, err)
			require.Equal(t, replacement.Instance, got.Instance)
			require.Equal(t, state, got.State)
			require.Zero(t, got.BootAttempts)
		})
	}
}
