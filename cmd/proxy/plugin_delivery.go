package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/LLM-4-People/millivolt/internal/logging"
	"github.com/LLM-4-People/millivolt/internal/metrics"
	"github.com/LLM-4-People/millivolt/internal/plugincred"
	"github.com/LLM-4-People/millivolt/internal/plugins"
)

// Plugin event delivery bounds. These are internal guardrails, not operator
// tunables: the queue is transient best-effort observability memory between
// the request finalize and the guest fan-out, and it must never become a
// backpressure path into inference (R1-4).
const (
	// pluginEventQueueCap bounds the queued record events. Each event is one
	// finalized record pointer plus one request credential capped by
	// plugincred.MaxValueBytes, so the credential memory is bounded at
	// 256 * 8 KiB; a full queue drops the newest event and counts the drop
	// instead of blocking the request path.
	pluginEventQueueCap = 256
	// pluginCloseBudget bounds only runtime.Close after the dispatcher join:
	// the serialized mv_shutdown calls share one absolute deadline, so Close
	// completes inside a drain-sized window even with a full module set. The
	// join itself (<-d.done) is unconditional and bounded by guest-call
	// termination (WithCloseOnContextDone cancels in-flight calls), except a
	// guest blocked in a context-ignoring host function (for example mv_log
	// into a blocking log writer) keeps the join waiting. A deadline-aware
	// join would break the exited-before-Close ordering, so it stays
	// unconditional (M3).
	pluginCloseBudget = 10 * time.Second
	// pluginDropLogInterval rate-limits the queue-full drop log that logDrops
	// emits OFF the request path: the first observed drop and at least every
	// interval-th drop afterwards emit one line reporting the current total.
	// The counter itself stays exact and rides the plugin status document; the
	// log is deferred to the dispatcher's fan-out boundaries and the shutdown
	// sweeps so the finalize never waits on the log sink (M3).
	pluginDropLogInterval = 256
)

// pluginDeliveryEvent is one queued fan-out: the finalized record and the
// request-scoped provider credential captured at enqueue time. The credential
// is transient bounded queue memory, never persisted or logged.
type pluginDeliveryEvent struct {
	cred *plugincred.Credential
	rec  *metrics.Record
}

// pluginDelivery owns the asynchronous record fan-out to the plugin runtime:
// one bounded queue and one dispatcher goroutine with explicit ownership,
// cancellation and shutdown. The request path only enqueues (nonblocking);
// the dispatcher calls the runtime with a context derived from drainCtx, the
// fan-out's process drain context, which drainStore cancels on every exit
// path. Shutdown therefore terminates in-flight guest calls through the
// runtime's WithCloseOnContextDone, drops the remaining queued events with
// one accounted log line, and only then runs runtime.Close, whose per-instance
// call locks serialize mv_shutdown against the exited dispatcher.
type pluginDelivery struct {
	runtime *plugins.Runtime
	// fanOut is the guest fan-out boundary (runtime.PublishRecord in
	// production); tests inject a blocking function to prove the enqueue
	// never waits on it.
	fanOut   func(context.Context, *metrics.Record)
	queue    chan pluginDeliveryEvent
	drainCtx context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	stopping atomic.Bool
	drops    atomic.Uint64
	// dropLogMark is the drop total at the last emitted rate-limited line, the
	// watermark logDrops advances so the log is emitted off the request path.
	dropLogMark atomic.Uint64
	stopOnce    sync.Once
}

// newPluginDelivery starts the one dispatcher goroutine for a boot-loaded
// runtime. The drain context lives until drainStore cancels it; guest calls
// derive their deadlines from it, never from an unbounded background context.
func newPluginDelivery(runtime *plugins.Runtime) *pluginDelivery {
	ctx, cancel := context.WithCancel(context.Background())
	d := &pluginDelivery{
		runtime:  runtime,
		fanOut:   runtime.PublishRecord,
		queue:    make(chan pluginDeliveryEvent, pluginEventQueueCap),
		drainCtx: ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
	}
	go d.run()
	return d
}

// publish is the proxy's PluginHook: a NONBLOCKING enqueue. It never waits on
// the dispatcher, a guest call or the log sink; a full queue or a stopping
// delivery drops the event and counts the drop without logging on the caller
// (the rate-limited line is emitted off the request path by logDrops). The
// credential is extracted from the carrier context here so the queue holds
// only the bounded credential struct and the record pointer, never the request
// context.
func (d *pluginDelivery) publish(ctx context.Context, rec *metrics.Record) {
	if d == nil || rec == nil {
		return
	}
	ev := pluginDeliveryEvent{cred: plugincred.From(ctx), rec: rec}
	if d.stopping.Load() {
		d.countDrop()
		return
	}
	select {
	case d.queue <- ev:
	default:
		d.countDrop()
	}
}

// countDrop is pure counting on the request path: it never logs, so a drop
// never blocks the finalize on the log sink (M3). logDrops owns the line.
func (d *pluginDelivery) countDrop() {
	d.drops.Add(1)
}

// logDrops emits the one rate-limited queue-full drop line, off the request
// path: the dispatcher calls it between fan-outs and shutdown calls it after
// the sweeps. The first observed drop and at least every pluginDropLogInterval
// drops afterwards emit one line reporting the current total. The callers are
// serialized (the dispatcher exits before shutdown sweeps), so the watermark
// advances without a race; the counter itself is never reset.
func (d *pluginDelivery) logDrops() {
	total := d.drops.Load()
	if total == 0 {
		return
	}
	mark := d.dropLogMark.Load()
	if mark != 0 && total-mark < pluginDropLogInterval {
		return
	}
	if d.dropLogMark.CompareAndSwap(mark, total) {
		logging.Printf("", "plugins: record event queue full; dropped %d events since boot", total)
	}
}

// dropped is the counted queue-full/shutdown drop total for the status
// document. It is exact for every drop counted before the final shutdown
// sweep; a send landing after that sweep is neither delivered nor counted
// (see shutdown).
func (d *pluginDelivery) dropped() uint64 {
	if d == nil {
		return 0
	}
	return d.drops.Load()
}

func (d *pluginDelivery) run() {
	defer close(d.done)
	for {
		select {
		case <-d.drainCtx.Done():
			return
		case ev := <-d.queue:
			if d.drainCtx.Err() != nil {
				// The cancel raced the receive: account the event as a drop
				// instead of dispatching into a canceled context, so the
				// shutdown drain plus this branch count every queued event.
				d.countDrop()
				return
			}
			ctx := d.drainCtx
			if ev.cred != nil {
				ctx = plugincred.With(ctx, ev.cred.Header, ev.cred.Value, ev.cred.Host)
			}
			d.fanOut(ctx, ev.rec)
			// Emit the rate-limited drop line between fan-outs, off the
			// request path (M3).
			d.logDrops()
		}
	}
}

// drainQueue accounts every remaining queued event as dropped. The dispatcher
// has exited, so nothing consumes them.
func (d *pluginDelivery) drainQueue() int {
	dropped := 0
	for {
		select {
		case <-d.queue:
			dropped++
		default:
			return dropped
		}
	}
}

// shutdown stops the delivery exactly once, called by drainStore (the
// process-wide drain owner) on every exit path: new enqueues refuse, the
// drain context cancels so in-flight guest calls terminate, the dispatcher
// exits, the remaining queued events are dropped with one accounted log
// line, and runtime.Close then runs mv_shutdown under a fresh bounded
// deadline (the canceled drain context would refuse it instantly). A
// finalize that passed the stopping check before it was set may still land
// one event after the drain: the post-Close sweep counts every straggler
// that arrived by then, but a send landing after that final sweep is
// neither delivered nor counted. That residual window is unobservable in
// practice (the process exits after the drain and the status plane is
// closed), and fencing it would put a mutex on the request path, so the
// bounded nonblocking enqueue keeps the window instead of a fence.
func (d *pluginDelivery) shutdown() {
	if d == nil {
		return
	}
	d.stopOnce.Do(func() {
		d.stopping.Store(true)
		d.cancel()
		<-d.done
		if dropped := d.drainQueue(); dropped > 0 {
			d.drops.Add(uint64(dropped))
			logging.Printf("", "plugins: dropped %d queued record events on shutdown", dropped)
		}
		ctx, cancel := context.WithTimeout(context.Background(), pluginCloseBudget)
		defer cancel()
		if err := d.runtime.Close(ctx); err != nil {
			logging.Printf("", "plugin runtime close: %v", err)
		}
		if late := d.drainQueue(); late > 0 {
			d.drops.Add(uint64(late))
		}
		// Final rate-limited drop total after the sweeps, off the request
		// path (M3).
		d.logDrops()
	})
}
