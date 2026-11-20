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
	// pluginCloseBudget bounds the whole plugin shutdown after the drain
	// cancel: in-flight guest calls terminate with the cancel, and the
	// serialized mv_shutdown calls share one absolute deadline, so Close
	// completes inside a drain-sized window even with a full module set.
	pluginCloseBudget = 10 * time.Second
	// pluginDropLogInterval rate-limits the queue-full log: the first drop
	// and every interval-th drop afterwards emit one line. The counter stays
	// exact and rides the plugin status document.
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
	stopOnce sync.Once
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
// the dispatcher or a guest call; a full queue or a stopping delivery drops
// the event and counts the drop. The credential is extracted from the carrier
// context here so the queue holds only the bounded credential struct and the
// record pointer, never the request context.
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

func (d *pluginDelivery) countDrop() {
	total := d.drops.Add(1)
	if total == 1 || total%pluginDropLogInterval == 0 {
		logging.Printf("", "plugins: record event queue full; dropped %d events since boot", total)
	}
}

// dropped is the exact queue-full/shutdown drop total for the status document.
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
	})
}
