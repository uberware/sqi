// SPDX-License-Identifier: AGPL-3.0-or-later

package lease

import (
	"context"
	"log/slog"
	"time"

	"github.com/uberware/sqi/internal/worker/protocol"
)

const (
	// defaultReregisterEvery is long enough for a registration on its way to
	// the server to land, so a fresh start does not register twice, and short
	// enough that a worker whose registration was dropped is back within
	// about half a minute.
	defaultReregisterEvery = 30 * time.Second
	// defaultMismatchLogEvery keeps a protocol mismatch, or a worker ID in
	// use, in the worker's log without repeating it once a second per queue.
	defaultMismatchLogEvery = 5 * time.Minute
)

// onRefusal acts on the reason a server gave for leasing nothing. The loop
// keeps asking for work at its usual pace whatever the reason.
func (l *Loop) onRefusal(ctx context.Context, r *protocol.LeaseRefusal) {
	switch r.Code {
	case protocol.LeaseRefusalNotRegistered:
		l.setYielding(false)
		l.reregister(ctx)
	case protocol.LeaseRefusalProtocolMismatch:
		l.logMismatch(ctx, r)
	case protocol.LeaseRefusalWorkerIDInUse:
		l.setYielding(true)
		l.logIDInUse(ctx)
	default:
		l.logUnknownRefusal(ctx, r)
	}
}

// setYielding tells the registration whether another live process holds this
// worker ID, when a registration is wired.
func (l *Loop) setYielding(yield bool) {
	if l.cfg.Registration != nil {
		l.cfg.Registration.SetYielding(yield)
	}
}

// reregister registers the worker again, unless no registration is wired,
// another queue is already registering, or the last registration or attempt
// is more recent than reregisterEvery. Nothing else sends a dropped
// registration a second time, so only the worker can bring it back.
func (l *Loop) reregister(ctx context.Context) {
	reg := l.cfg.Registration
	if reg == nil || !l.claimReregister(reg.LastRegisteredAt()) {
		return
	}
	defer l.releaseReregister()
	l.logger.WarnContext(ctx, "lease: the server does not hold this worker's registration; registering again")
	if err := reg.Register(ctx); err != nil {
		l.logger.WarnContext(ctx, "lease: registering again failed", slog.Any("error", err))
	}
}

// claimReregister reports whether this queue may start a registration now,
// and if so marks one as running.
func (l *Loop) claimReregister(lastRegistered time.Time) bool {
	l.refusalMu.Lock()
	defer l.refusalMu.Unlock()
	if l.registering {
		return false
	}
	last := lastRegistered
	if l.lastReregister.After(last) {
		last = l.lastReregister
	}
	if !last.IsZero() && time.Since(last) < l.reregisterEvery {
		return false
	}
	l.registering = true
	l.lastReregister = time.Now()
	return true
}

// releaseReregister marks the running registration as finished.
func (l *Loop) releaseReregister() {
	l.refusalMu.Lock()
	defer l.refusalMu.Unlock()
	l.registering = false
}

// logMismatch logs a protocol mismatch as an Error, at most once per
// mismatchLogEvery for the whole worker.
func (l *Loop) logMismatch(ctx context.Context, r *protocol.LeaseRefusal) {
	if !l.logDue(&l.lastMismatchLog) {
		return
	}
	l.logger.ErrorContext(
		ctx, "lease: the server speaks another wire protocol version and leases this worker no work",
		slog.String("worker_protocol_version", protocol.ProtocolVersion),
		slog.String("server_protocol_version", r.ServerProtocolVersion),
		slog.String("remediation", "run the same sqi version on the server and its workers (upgrade servers first, then workers)"),
	)
}

// logIDInUse logs, as an Error at most once per mismatchLogEvery for the
// whole worker, that another live process holds this worker ID's
// registration. The worker does not register again, even on a reconnect
// ([Registration.SetYielding]): that would take the ID from the live process,
// and the two would trade it back and forth. If the other process stops, the
// server tells this one it is not registered.
func (l *Loop) logIDInUse(ctx context.Context) {
	if !l.logDue(&l.lastIDInUseLog) {
		return
	}
	l.logger.ErrorContext(
		ctx, "lease: another worker process is registered with this worker ID and gets this worker's work",
		slog.String("worker_id", l.cfg.WorkerID),
		slog.String("remediation", "give each machine its own worker.data_dir (it holds the worker ID); "+
			"a copied data directory or cloned machine image shares it"),
	)
}

// logDue reports whether a log rate-limited to once per mismatchLogEvery, last
// written at *last, is due, and if so stamps *last.
func (l *Loop) logDue(last *time.Time) bool {
	l.refusalMu.Lock()
	defer l.refusalMu.Unlock()
	if !last.IsZero() && time.Since(*last) < l.mismatchLogEvery {
		return false
	}
	*last = time.Now()
	return true
}

// logUnknownRefusal logs, once per code, a refusal code this worker does not
// know (a newer server's).
func (l *Loop) logUnknownRefusal(ctx context.Context, r *protocol.LeaseRefusal) {
	l.refusalMu.Lock()
	seen := l.unknownCodes[r.Code]
	if !seen {
		if l.unknownCodes == nil {
			l.unknownCodes = make(map[string]bool)
		}
		l.unknownCodes[r.Code] = true
	}
	l.refusalMu.Unlock()
	if seen {
		return
	}
	l.logger.WarnContext(
		ctx, "lease: the server refused work for a reason this worker does not know",
		slog.String("code", r.Code),
		slog.String("server_protocol_version", r.ServerProtocolVersion),
	)
}
