package pool

import (
	"context"
	"errors"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/store"
)

func (vm *VM) matches(v *store.VM) bool {
	return vm.Instance != "" && v.Instance == vm.Instance && !v.ClonePending &&
		v.VMID == vm.VMID && v.Name == vm.Name && v.Node == vm.Node
}

// BindRunner is the only bridge between a newly acquired clone and its
// registration. In shared mode a missing or conflicting binding blocks JIT.
func (m *manager) BindRunner(ctx context.Context, vm *VM, id int64) error {
	if !m.cfg.RequireKnownGuests {
		if err := m.SetRunnerID(ctx, vm.VMID, id); err != nil {
			m.log.Warn("set runner id failed", "vmid", vm.VMID, "err", err)
		}
		return nil
	}
	if id <= 0 {
		return errors.New("JIT response has no positive runner ID")
	}
	ok, err := m.store.UpdateStateInIf(vm.VMID, []store.State{store.StateAssigned}, store.StateAssigned,
		func(v *store.VM) bool { return vm.matches(v) && v.RunnerID == 0 },
		func(v *store.VM) { v.RunnerID = id })
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("JIT assignment changed or already bound")
	}
	return nil
}

func (e RunnerEvent) matches(v *store.VM) bool {
	return e.RunnerID > 0 && e.RunnerID == v.RunnerID && e.VMID == v.VMID &&
		e.Name == v.Name && v.Instance != "" && !v.ClonePending
}

// Do not stamp a replacement job's metadata while rejecting a stale start.
func (m *manager) JobStarted(ctx context.Context, e RunnerEvent, meta JobMetadata) (bool, error) {
	if !m.cfg.RequireKnownGuests {
		if err := m.StampJobMetadata(ctx, e.VMID, meta); err != nil {
			m.log.Warn("job_started: stamp metadata failed", "vmid", e.VMID, "err", err)
		}
		return true, m.MarkRunning(ctx, e.VMID, e.RunnerID)
	}
	return m.store.UpdateStateInIf(e.VMID, []store.State{store.StateAssigned}, store.StateRunning,
		e.matches, func(v *store.VM) {
			v.Org, v.Repo, v.PriorityClass = meta.Org, meta.Repo, meta.PriorityClass
		})
}

func (m *manager) JobCompleted(ctx context.Context, e RunnerEvent) error {
	if !m.cfg.RequireKnownGuests {
		return m.MarkCompleted(ctx, e.VMID)
	}
	return m.complete(e.VMID, e.matches)
}

func (m *manager) ReleaseAssignment(ctx context.Context, vm *VM) error {
	if !m.cfg.RequireKnownGuests {
		return m.MarkCompleted(ctx, vm.VMID)
	}
	return m.complete(vm.VMID, func(v *store.VM) bool {
		return vm.matches(v) && v.State == store.StateAssigned
	})
}
