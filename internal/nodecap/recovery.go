package nodecap

import (
	"context"
	"fmt"
	"time"

	"github.com/jeffresc/actions-runner-scaleset-proxmox/internal/provisioner"
)

// BeginRecovery freezes new admissions until all configured scale sets
// have rebuilt their claims. Guest discovery and running jobs can proceed.
func (a *Accountant) BeginRecovery(names []string) {
	if a.opts.RunnerMemoryLimitBytes == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pendingRecovery = make(map[string]bool, len(names))
	for _, name := range names {
		a.pendingRecovery[name] = true
	}
}

// Recover records each known guest before removing the startup barrier.
// Reservations are reconciled by VMID, never summed twice across retries.
func (a *Accountant) Recover(name string, guests []RecoveredGuest) {
	if a.opts.RunnerMemoryLimitBytes == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range guests {
		delete(a.retired, g.VMID)
		claim := a.rememberLocked(g.VMID, g.Node, g.Shape)
		claim.complete, claim.observed = true, true
	}
	delete(a.pendingRecovery, name)
}

type RecoveredGuest struct {
	VMID  int
	Node  string
	Shape Shape
}

// Called once per fresh inventory, before publishing it to readers. A
// missing row is not proof of deletion. A late snapshot of a confirmed
// deletion may still count towards totals, but cannot resurrect the claim.
func (a *Accountant) rememberInventoryLocked(s *snapshot) {
	if a.opts.RunnerMemoryLimitBytes == 0 {
		return
	}
	for id, node := range s.runnerNode {
		if !a.retired[id] {
			a.rememberLocked(id, node, Shape{MemoryBytes: s.guestMem[id], VCPUs: s.guestVCPU[id]}).observed = true
		}
	}
}

func (a *Accountant) rememberLocked(id int, node string, shape Shape) *reservation {
	for _, r := range a.res {
		if r.vmid == id {
			r.shape.MemoryBytes = max(shape.MemoryBytes, r.shape.MemoryBytes)
			r.shape.VCPUs = max(shape.VCPUs, r.shape.VCPUs)
			return r
		}
	}
	a.nextRes++
	a.res[a.nextRes] = &reservation{id: a.nextRes, vmid: id, node: node, shape: shape, acct: a}
	return a.res[a.nextRes]
}

// CloneCompleted is called only on success. Pending requests, collisions
// and lost responses must never be resolved from a missing inventory row.
func (a *Accountant) CloneCompleted(vmid int) {
	if a.opts.RunnerMemoryLimitBytes == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.res {
		if r.vmid == vmid {
			r.complete = true
		}
	}
}

// HoldsVMID prevents an unresolved previous generation from being replaced.
func (a *Accountant) HoldsVMID(vmid int) bool {
	if a.opts.RunnerMemoryLimitBytes == 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.res {
		if r.vmid == vmid {
			return true
		}
	}
	return false
}

// recheckMissing handles out-of-band removal of a completed, observed guest
// on the single-node pilot. Do no I/O under the accounting lock. A late
// reply can only release the exact claim that initiated the probe.
func (a *Accountant) recheckMissing(ctx context.Context, fresh *snapshot) {
	if a.opts.RunnerMemoryLimitBytes == 0 || len(a.opts.Nodes) != 1 {
		return
	}
	type probe struct {
		id   uint64
		node string
		vmid int
	}
	var missing []probe
	a.mu.Lock()
	for id, r := range a.res {
		if !r.complete || !r.observed || r.vmid == 0 {
			continue
		}
		_, visible := fresh.guestMem[r.vmid]
		_, online := fresh.nodes[r.node]
		if !visible && online {
			missing = append(missing, probe{id, r.node, r.vmid})
		}
	}
	a.mu.Unlock()
	if len(missing) == 0 {
		return
	}
	// One budget for all optional probes in this shared fetch. Allow
	// the Proxmox client's four 5xx backoffs (7.5s in total). A timeout
	// leaves all unconfirmed claims charged until a later inventory.
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, q := range missing {
		if probeCtx.Err() != nil {
			return
		}
		path := fmt.Sprintf("/nodes/%s/qemu/%d/config", q.node, q.vmid)
		var cfg struct{ Name string }
		err := a.cli.Get(probeCtx, path, &cfg)
		if probeCtx.Err() != nil {
			return
		}
		if !provisioner.VMConfigMissing(err, q.node, q.vmid) {
			continue
		}
		a.mu.Lock()
		if r := a.res[q.id]; r != nil && r.vmid == q.vmid && r.complete {
			a.retireLocked(q.vmid)
			a.log.Info("nodecap: confirmed manual removal", "vmid", q.vmid, "node", q.node)
		}
		a.mu.Unlock()
	}
}
