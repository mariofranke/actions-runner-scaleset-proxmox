package config_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/config"
)

func TestDisjointRunnerSizesOnSameRepo(t *testing.T) {
	t.Parallel()
	shared := strings.NewReplacer(
		"org: org-a", "repo: owner/app",
		"org: org-b", "repo: OWNER/App",
		"[self-hosted, linux, proxmox, x64]", "[linux-x64]",
		"[self-hosted, linux, gpu]", "[gpu-pool]",
	).Replace(validMultiScalesetYAML)
	cfg, err := config.Parse([]byte(shared))
	require.NoError(t, err)
	require.Len(t, cfg.Scalesets, 2)
	for _, tc := range []struct{ from, to, reason string }{
		{"[linux-x64]", "[linux-x64, all]", "share the same scope"},
		{"[gpu-pool]", "[linux-x64]", "share the same scope"},
		{"gpu-pool", "linux-x64-gpu", "share the same scope"},
		{"linux-x64", "GPU-pool-other", "share the same scope"},
		{"min: 15000", "min: 14999", "overlap"},
	} {
		t.Run(tc.to, func(t *testing.T) {
			_, err := config.Parse([]byte(strings.ReplaceAll(shared, tc.from, tc.to)))
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

func TestRunnerBudgetOptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ opts, reason string }{
		{"runner_memory_limit_mb: 45056", "requires pool.capacity.enabled"},
		{"runner_memory_limit_mb: -1", "RunnerMemoryLimitMB"},
		{"enabled: true, runner_memory_limit_mb: 45056, evict_idle_for_demand: true", "evict_idle_for_demand"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			raw := strings.Replace(validMultiScalesetYAML, "pool:\n", "pool:\n  capacity: {"+tc.opts+"}\n", 1)
			_, err := config.Parse([]byte(raw))
			require.ErrorContains(t, err, tc.reason)
		})
	}
}
