// SPDX-License-Identifier: MPL-2.0

package module

import (
	"context"
	"errors"
	"sync"
)

// ErrModuleLifecycleInFlight reports a module mutation or archive fence that
// already owns the server's module lifecycle.
var ErrModuleLifecycleInFlight = errors.New("module lifecycle operation is in progress")

// ErrModuleArchiveExport reports that a server archive export owns the module
// lifecycle. Mutations must not start a writer while the archive is read.
var ErrModuleArchiveExport = errors.New("a server archive export is in progress")

// ErrServerDataWrite reports that a direct panel file write holds the server's
// data path. An export must not claim stopped consistency while such a write
// is in flight.
var ErrServerDataWrite = errors.New("a panel file write is in progress")

// ErrStagedPublication reports that a staged update is applying to the
// server's data path, or that a backup restore is replacing it. An archive
// export must not claim stopped consistency and a direct panel write must not
// start while either owns the tree.
var ErrStagedPublication = errors.New("a staged update is applying to the server data path, or a backup restore is replacing it")

// moduleGate serializes panel-driven module lifecycle operations and data-path
// ownership for one server. An archive fence is exclusive with every mutation,
// with direct panel file writes and with a staged publication. Mutations
// serialize with each other but fail fast when an archive is being read. A
// staged publication is exclusive with the archive fence and direct writes; it
// remains compatible with module mutations because publication itself may
// recreate a module.
//
// Lock order: a server lifecycle transition may be held before this gate
// (archive export does), and a staged publication holds this gate before the
// operation journal and before any module mutation it drives. No path takes
// the journal or a module mutation before this gate and then waits for it, and
// every data-path acquisition on this gate is non-waiting, so the order cannot
// cycle.
type moduleGate struct {
	mu          sync.Mutex
	mutation    bool
	export      bool
	publication bool
	dataWrites  int
	changed     chan struct{}
}

var moduleGates = struct {
	sync.Mutex
	gates map[string]*moduleGate
}{gates: make(map[string]*moduleGate)}

func moduleGateFor(serverID string) *moduleGate {
	moduleGates.Lock()
	defer moduleGates.Unlock()
	gate := moduleGates.gates[serverID]
	if gate == nil {
		gate = &moduleGate{changed: make(chan struct{})}
		moduleGates.gates[serverID] = gate
	}
	return gate
}

// ModuleTransition is one claim on a server's module lifecycle. Only the
// handle that acquired it can release it; Release is idempotent.
type ModuleTransition struct {
	gate     *moduleGate
	serverID string
	export   bool
	once     sync.Once
}

// ServerID is the server whose module lifecycle this handle owns.
func (t *ModuleTransition) ServerID() string {
	if t == nil {
		return ""
	}
	return t.serverID
}

// Release ends the claim and wakes waiters.
func (t *ModuleTransition) Release() {
	if t == nil {
		return
	}
	t.once.Do(func() {
		gate := t.gate
		gate.mu.Lock()
		if t.export {
			gate.export = false
		} else {
			gate.mutation = false
		}
		close(gate.changed)
		gate.changed = make(chan struct{})
		gate.mu.Unlock()
	})
}

// beginServerModuleMutation waits for another module mutation to finish. It
// refuses immediately while an archive export owns the server: an export may
// hold the fence for a long time and a module mutation must not queue behind
// it only to start a writer when the archive is complete.
func beginServerModuleMutation(ctx context.Context, serverID string) (*ModuleTransition, error) {
	if serverID == "" {
		return nil, errors.New("module lifecycle transition requires a server ID")
	}
	gate := moduleGateFor(serverID)
	for {
		gate.mu.Lock()
		if gate.export {
			gate.mu.Unlock()
			return nil, ErrModuleArchiveExport
		}
		if !gate.mutation {
			gate.mutation = true
			gate.mu.Unlock()
			return &ModuleTransition{gate: gate, serverID: serverID}, nil
		}
		wait := gate.changed
		gate.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// TryBeginServerModuleArchive claims the exclusive stopped-export fence. It
// fails rather than waiting when a module mutation or staged publication is
// already in flight, so an export never reads while a module create, start,
// update or delete could still change the effective writer state or while a
// batch is rewriting the same data tree. Direct panel writes are refused too.
func TryBeginServerModuleArchive(serverID string) (*ModuleTransition, error) {
	if serverID == "" {
		return nil, errors.New("module archive fence requires a server ID")
	}
	gate := moduleGateFor(serverID)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.export {
		return nil, ErrModuleLifecycleInFlight
	}
	// Report the data-path owner when a publication runs beside a module
	// mutation: the publication reason is the one the caller must wait on, and
	// the generic lifecycle message would hide it.
	if gate.publication {
		return nil, ErrStagedPublication
	}
	if gate.mutation {
		return nil, ErrModuleLifecycleInFlight
	}
	if gate.dataWrites > 0 {
		return nil, ErrServerDataWrite
	}
	gate.export = true
	return &ModuleTransition{gate: gate, serverID: serverID, export: true}, nil
}

// ReserveServerModuleMutation claims the server's module lifecycle gate before
// an RPC acknowledges an asynchronous module worker. Handing this reservation
// to the worker closes the window in which an export could start between the
// acknowledgement and the container mutation.
func ReserveServerModuleMutation(ctx context.Context, serverID string) (*ModuleTransition, error) {
	return beginServerModuleMutation(ctx, serverID)
}

// TryServerModuleMutation is the non-waiting acquisition used for nested
// cross-server dependency starts. Waiting there could deadlock two servers
// that depend on each other, so a busy dependency is reported and retried
// later instead of blocking while another server's gate is held.
func TryServerModuleMutation(serverID string) (*ModuleTransition, error) {
	if serverID == "" {
		return nil, errors.New("module lifecycle transition requires a server ID")
	}
	gate := moduleGateFor(serverID)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.export {
		return nil, ErrModuleArchiveExport
	}
	if gate.mutation {
		return nil, ErrModuleLifecycleInFlight
	}
	gate.mutation = true
	return &ModuleTransition{gate: gate, serverID: serverID}, nil
}

// DataWrite is one direct panel file mutation on a server's data path. While it
// is held an export cannot claim stopped consistency; if an export already owns
// the data path the write is refused.
type DataWrite struct {
	gate *moduleGate
	once sync.Once
}

// Release ends the data-write claim.
func (w *DataWrite) Release() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		gate := w.gate
		gate.mu.Lock()
		if gate.dataWrites > 0 {
			gate.dataWrites--
		}
		close(gate.changed)
		gate.changed = make(chan struct{})
		gate.mu.Unlock()
	})
}

// TryBeginServerDataWrite admits a direct panel file write unless an archive
// export or a staged publication already owns the server data. It does not
// wait: the caller can report a retryable refusal instead of queueing a writer
// behind a long export or publication.
func TryBeginServerDataWrite(serverID string) (*DataWrite, error) {
	if serverID == "" {
		return nil, errors.New("server data write requires a server ID")
	}
	gate := moduleGateFor(serverID)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.export {
		return nil, ErrModuleArchiveExport
	}
	if gate.publication {
		return nil, ErrStagedPublication
	}
	gate.dataWrites++
	return &DataWrite{gate: gate}, nil
}

// StagedPublication is one exclusive claim on a server's data path while a
// staged batch commits live files or rolls them back. Archive export and direct
// panel writes are refused while it is held; module mutations stay admitted
// because the publication may itself recreate a module. A backup restore takes
// the same claim while it replaces the data, inside its journaled operation.
type StagedPublication struct {
	gate *moduleGate
	once sync.Once
}

// Release ends the publication claim.
func (p *StagedPublication) Release() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		gate := p.gate
		gate.mu.Lock()
		gate.publication = false
		close(gate.changed)
		gate.changed = make(chan struct{})
		gate.mu.Unlock()
	})
}

// TryBeginServerStagedPublication admits a staged publication unless an archive
// export, another publication or a direct panel write already owns the server
// data path. It does not wait: the sweep can leave the batch staged and retry
// instead of queueing a long file commit behind another owner.
func TryBeginServerStagedPublication(serverID string) (*StagedPublication, error) {
	if serverID == "" {
		return nil, errors.New("staged publication requires a server ID")
	}
	gate := moduleGateFor(serverID)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.export {
		return nil, ErrModuleArchiveExport
	}
	if gate.publication {
		return nil, ErrStagedPublication
	}
	if gate.dataWrites > 0 {
		return nil, ErrServerDataWrite
	}
	gate.publication = true
	return &StagedPublication{gate: gate}, nil
}
