package provisioner

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/tags"
	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/testutil/fakeproxmox"
)

// The same ID and name can be reused. Validate the generation that
// authorised the request before shutdown and again directly before DELETE.
func TestDestroyVerifiesCurrentGuest(t *testing.T) {
	for _, tc := range []string{"matched", "stopped", "reused", "renamed", "foreign", "ambiguous", "no-instance", "changed-after-stop"} {
		t.Run(tc, func(t *testing.T) {
			t.Parallel()
			fp := fakeproxmox.New(t, fakeproxmox.Options{})
			vm := seedOwnedGuest(fp)
			original := vm.Instance
			switch tc {
			case "stopped":
				require.NoError(t, fp.PowerOff(vm.VMID))
			case "reused":
				vm.Instance = "496c2048-9026-4fd8-bb47-3aeccb9165bb"
			case "renamed":
				vm.Name = "other"
			case "foreign":
				require.NoError(t, fp.SetVMConfig(vm.VMID, "tags", "gh-scaleset;gh-scaleset-owner-else;"+tags.InstancePrefix+original))
			case "ambiguous":
				require.NoError(t, fp.SetVMConfig(vm.VMID, "tags", "gh-scaleset;gh-scaleset-owner-test-scaleset;"+strings.Repeat(tags.InstancePrefix+original+";", 2)))
			case "no-instance":
				vm.Instance = ""
			}
			var mutations, deletes atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					mutations.Add(1)
				}
				if r.Method == http.MethodDelete {
					deletes.Add(1)
				}
				fp.Config.Handler.ServeHTTP(w, r)
				if tc == "changed-after-stop" && strings.HasSuffix(r.URL.Path, "/shutdown") {
					if err := fp.SetVMConfig(vm.VMID, "tags", "gh-scaleset;gh-scaleset-owner-test-scaleset"); err != nil {
						t.Error(err)
					}
				}
			}))
			t.Cleanup(api.Close)
			p := newTestProvisioner(t, api, "pve1")
			p.vmNamePrefix = "gh-runner-test-scaleset-"
			err := p.Destroy(t.Context(), vm)
			if tc == "matched" || tc == "stopped" {
				require.NoError(t, err)
				require.Equal(t, int32(1), deletes.Load())
				require.True(t, p.IsRecentlyDestroyed(vm.VMID, time.Hour))
				return
			}
			require.ErrorIs(t, err, tags.ErrNotOwned)
			require.Zero(t, deletes.Load())
			if tc != "changed-after-stop" {
				require.Zero(t, mutations.Load())
			}
			require.False(t, p.IsRecentlyDestroyed(vm.VMID, time.Hour))
		})
	}
}
