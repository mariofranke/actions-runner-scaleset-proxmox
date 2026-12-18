package provisioner

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/luthermonson/go-proxmox"
	"github.com/stretchr/testify/require"
)

// Synthetic responses exercise the pinned SDK, including its distinction
// between an HTTP reason phrase and a JSON error. No real server is queried.
type statusFixture struct {
	code         int
	status, body string
}

func (f statusFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{Request: req, StatusCode: f.code, Status: f.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(f.body))}, nil
}

func TestVMConfigMissingThroughSDK(t *testing.T) {
	const msg = "Configuration file 'nodes/pve1/qemu-server/10001.conf' does not exist"
	const body = "{\"errors\":{\"vm\":\"" + msg + "\"}}"
	for _, tc := range []struct {
		name     string
		response statusFixture
		absent   bool
	}{
		{"reason", statusFixture{500, "500 " + msg, "{}"}, true},
		{"body-only", statusFixture{500, "500 Internal Server Error", body}, false},
		{"bad-request-with-path", statusFixture{400, "400 Bad Request", body}, true},
		{"wrong-id", statusFixture{500, "500 " + strings.Replace(msg, "10001", "10002", 1), body}, false},
		{"wrong-node", statusFixture{500, "500 " + strings.Replace(msg, "pve1", "pve2", 1), body}, false},
		{"forbidden", statusFixture{403, "403 Forbidden", body}, false},
		{"generic-404", statusFixture{404, "404 Not Found", "{}"}, false},
		{"exists", statusFixture{200, "200 OK", "{\"data\":{\"name\":\"still-here\"}}"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli := proxmox.NewClient("https://pve.invalid", proxmox.WithHTTPClient(&http.Client{Transport: tc.response}), proxmox.WithAPIToken("test@pve!mock", "synthetic"))
			var cfg struct{ Name string }
			err := cli.Get(t.Context(), "/nodes/pve1/qemu/10001/config", &cfg)
			require.Equal(t, tc.absent, VMConfigMissing(err, "pve1", 10001))
		})
	}
}
