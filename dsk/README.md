# dsk — Deterministic Simulated Kubernetes

Controller bugs hide in the order and timing of watch events. A test that
runs a controller against real informers can neither choose that order nor
know when the controller is done, so it sleeps and polls, and it passes or
fails by luck.

DSK is an in-process Go layer between a controller and its Kubernetes client
(envtest, kind, or a fake). It holds every watch event until the test says
`Tick`, so the test controls exactly what the controller sees and when.
`Tick` returns once the reconciles it caused have finished, and `IsSteady`
says when nothing more will happen.

## Why

Some classes of controller bugs are hard to test with standard approaches:

- **Convergence**: tick until `IsSteady()` or fail at a max-tick limit,
  catching both slow convergence (assert on tick count) and endless requeue
  loops (never reaches steady state).
- **Ordering races**: `Buffer()` returns pending events as a slice; tests can
  deliver them in any order, or use a property-testing library to enumerate
  the permutations.
- **Delayed requeues**: a controller that requeues after five minutes or an
  hour does its work then, and a test cannot wait that long.
- **Failures and partitions**: a write that fails once, or a region that drops
  off the network, takes code paths a healthy fake never reaches.

DSK makes these testable:

1. **Steady-state detection**: tick until `IsSteady()` returns true, or fail
   if you hit a max-tick limit.
2. **Event ordering control**: `Buffer()` gives you all pending events as a
   plain slice; `Flush()` delivers any subset. Test both orderings
   explicitly, or feed the slice to a property testing library to generate
   all permutations.
3. **Virtual time**: inside a `testing/synctest` bubble, `Advance(time.Hour)`
   runs an hour of the controller's life in milliseconds, and every requeue
   fires at its deadline, in order.
4. **Fault injection**: make chosen calls fail or stall without touching
   controller code, and cut one of several named clusters off with
   `Partition`.

## How it works

DSK wraps `dynamic.Interface` and `kubernetes.Interface`. Writes and reads
pass through to the underlying client immediately. `Watch` calls are
intercepted: events from upstream are buffered inside DSK and not forwarded
to the controller until `Flush` is called.

Cooperative tick completion uses a work queue that DSK tracks: one built by
`NewRateLimitingQueue`, or a wrapped one (`WrapQueue`, `WrapTypedQueue`).
DSK tracks items between `Get()` and `Done()` during each tick. `Flush`
returns only after every in-flight item has called `Done()`. Steady-state
detection (`IsSteady()`) additionally checks that the underlying queue is
fully drained. Informer event handlers are tracked too (`WrapInformer`,
given to `informers.WithInformerWrapper` or called on an informer), so
`Flush` also waits for the handler calls that each event causes.

```text
test code
   │
   ├── d.Dynamic(fake)              ← fake client (reactor path)
   ├── d.DynamicFromConfig(cfg)     ← real client (transport path)
   ├── d.Typed(fake)                ← fake typed client (reactor path)
   ├── d.TypedFromConfig(cfg)       ← real typed client (transport path)
   ├── d.NewRateLimitingQueue(...)  ← rate-limiting queue that DSK builds and tracks exactly
   ├── d.WrapQueue(q)               ← wraps workqueue.RateLimitingInterface
   └── d.WrapInformer               ← informers.InformerWrapper with handler tracking
          │
    DSK tick engine                  ← buffers watch events, tracks queue completion
          │
    underlying client                ← envtest / kind / fake
```

## Inspiration

The tick/delta-cycle model is borrowed from VHDL simulation. In VHDL, a
simulator advances time in discrete steps; within each step, signal changes
propagate through zero-time "delta cycles" until the design reaches
quiescence. DSK applies the same idea to controller testing: a `Tick` is a
delta cycle in which all pending watch events are delivered and all
resulting reconciles complete before the next tick begins. This gives
controller tests the same reproducibility that hardware engineers rely on
for gate-level simulation. Sigasi's
[VHDL's crown jewel](https://www.sigasi.com/opinion/jan/vhdls-crown-jewel/)
is a good primer on the concept.

## Installation

```sh
go get github.com/authzed/controller-idioms/dsk
```

All tests using DSK must be run with the `dsk` build tag:

```sh
go test -tags dsk ./...
```

## Quick start

The examples are in [example_test.go](example_test.go). Most share one small
controller, `startSettingsController`: it gives each Widget (the stand-in
custom resource from `internal/widget`) a ConfigMap, `<name>-settings`, that
holds its replica count. It watches Widgets and ConfigMaps through an
[informers](../informers) Set built with `d.WrapInformer`, and its worker
drains a queue built by `d.NewRateLimitingQueue` with `dsk.Drained()`.
`newClient` is a `client/fake` client with `fake.WithAPIServerSemantics`,
wrapped by `d.Dynamic`.

```go
func TestExample_TickUntilSteady(t *testing.T) {
	d := dsk.New(t)
	client := newClient(t, d)
	startSettingsController(t, d, client)

	create(t, client, widget.GVR, newWidget("web", 3))

	// Tick 1 delivers web, and the controller creates web-settings. Tick 2
	// delivers web-settings, and the controller has nothing left to do.
	// TickUntilSteady fails the test if the controller is not steady within
	// two ticks, as one that kept rewriting web-settings would not be.
	d.TickUntilSteady(2)

	if got := replicas(t, client, "web"); got != "3" {
		t.Fatalf("web-settings has replicas %q, want 3", got)
	}
}
```

The create goes straight to the fake. Its watch events wait in DSK until a
tick delivers them, and `Tick` itself waits for the events that writes owe,
so the test needs no sleep. With `TickUntilSteady(1)` the test fails, and
says why:

```text
controller did not reach steady state after 1 ticks: deliverable=1 pendingRVs=map[] pendingAnyEvent=map[] busy queues=
```

For real clusters (envtest, kind), use `DynamicFromConfig` or
`TypedFromConfig` instead:

```go
// Real cluster path — wraps the HTTP transport, covers all resource types.
client, err := d.DynamicFromConfig(restConfig)
typedClient, err := d.TypedFromConfig(restConfig)
```

## Both orders of two events

`Buffer()` returns the buffered events as a slice, and `Flush()` delivers the
ones you pass, in the order you pass them, and waits for the reconciles they
cause. `Step()` delivers just the first buffered event, and reports false
when none is left. `TestExample_BufferAndFlush` leaves a stale
`web-settings` behind and then creates `web`, and delivers the two events in
both orders, one `Flush` each. Then it steps through the events the
controller's own writes caused, and checks `IsSteady()`:

```go
create(t, client, configMapsGVR, newSettings("web", "1"))
create(t, client, widget.GVR, newWidget("web", 3))

events := d.Buffer() // web-settings, then web: the order they were written
if widgetFirst {
	slices.Reverse(events)
}
d.Flush(events[:1]) // waits for the reconcile this event causes
d.Flush(events[1:])
// Step delivers what the controller's own writes caused, one
// event at a time, until none is left. The bound stops a
// controller that never settles, and IsSteady then fails.
for range 10 {
	if !d.Step() {
		break
	}
}
if !d.IsSteady() {
	t.Fatal("not steady with no event left to deliver")
}
```

With the Widget first, the controller's cache does not have `web-settings`
yet, so its Create finds it already there and fails. The controller drops
the error: `web-settings`' own event brings `web` back, and that reconcile
fixes the data. A controller that did not watch its ConfigMaps passes the
settings-first order and fails the widget-first one:

```text
--- FAIL: TestExample_BufferAndFlush/widgetFirst=true
    example_test.go:79: web-settings has replicas "1", want 3
```

## Event handlers

`d.WrapInformer` has the signature of `informers.InformerWrapper`. Given to
`informers.WithInformerWrapper`, it lets `Tick` wait for the event handlers of
every cache the Set builds, so every key a handler queues is in the queue
when `Tick` returns. `TestExample_WrapInformer` queues the names of two new
Widgets and takes them from the queue by hand:

```go
set := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer))
widgets := set.Watch[*widget.Widget](informers.NewCluster(client), widget.GVR)
// ... AddFunc: func(obj any) { q.Add(obj.(*widget.Widget).Name) } ...

create(t, client, widget.GVR, newWidget("web", 1))
create(t, client, widget.GVR, newWidget("api", 1))
d.Tick()

// No sleep and no polling: both keys are queued. Nothing drains this
// queue, so Tick did not wait for reconciles, and the test takes them.
first, _ := q.Get()
second, _ := q.Get()
```

For an informer built another way, call `d.WrapInformer` on it before adding
handlers.

## Requeues and virtual time

`IsSteady()` cannot see a requeue that waits in the delaying queue
(`AddAfter` with a positive duration, or `AddRateLimited`). DSK records
those requeues. `HasPendingRequeues()` separates "steady" from "steady until
a requeue fires", and `NextRequeue()` returns the time until the earliest
requeue whose deadline DSK knows. `Advance(dur)` moves a `testing/synctest`
bubble's clock forward by `dur`, and stops at each known requeue deadline on
the way to wait for the reconciles it causes.

`TestExample_Advance` runs `startController`, whose worker calls the
reconcile it is given and queues the name again after the duration that
reconcile returns, as `queue.RequeueAfter` does. Every pass asks to run
again in five minutes:

```go
synctest.Test(t, func(t *testing.T) {
	d := dsk.New(t)
	client := newClient(t, d)
	var passes []time.Time
	startController(t, d, client, func(string) (requeueAfter time.Duration) {
		passes = append(passes, time.Now())
		return 5 * time.Minute
	})

	create(t, client, widget.GVR, newWidget("web", 1))
	d.TickUntilSteady(1)

	// IsSteady cannot see a requeue that is not due yet. NextRequeue can.
	if next, ok := d.NextRequeue(); !ok || next != 5*time.Minute {
		t.Fatalf("NextRequeue() = %v, %v; want 5m0s, true", next, ok)
	}

	// Advance stops at each requeue's deadline and waits for its pass.
	// The twelve minutes are the bubble's, and take no real time.
	d.Advance(12 * time.Minute)

	// Each pass ran five minutes after the one before.
	sinceFirst := make([]time.Duration, 0, len(passes))
	for _, p := range passes {
		sinceFirst = append(sinceFirst, p.Sub(passes[0]))
	}
	want := []time.Duration{0, 5 * time.Minute, 10 * time.Minute}
	if !slices.Equal(sinceFirst, want) {
		t.Fatalf("web was reconciled at %v after its first pass, want %v", sinceFirst, want)
	}
	// Steady, with the pass at 15m still to come.
	if !d.IsSteady() || !d.HasPendingRequeues() {
		t.Fatal("want steady with a requeue pending")
	}
})
```

The test takes well under a second of real time. When `Advance` returns, the
pass at 10m has finished, so the test reads `passes` without a lock or a
poll.

To run every pending requeue in turn, pair `NextRequeue` with `Advance`:

```go
for d.HasPendingRequeues() {
	dur, ok := d.NextRequeue()
	if !ok {
		t.Fatal("requeue with no known deadline; Advance by the limiter's delay")
	}
	d.Advance(dur)
}
```

`Advance` settles first: it ticks and waits for the queues to go idle, and
repeats until no watch event is buffered. Then, while a known deadline falls
before the end of `dur`, it sleeps to that deadline with `synctest.Sleep`,
which fires the due timers so the requeues surface and are reconciled, and
settles again. Last, it sleeps to the end of `dur` and settles once more. The
end is fixed when `Advance` starts, so `Advance` returns exactly `dur` later
unless a settle itself runs past that point. Because it settles at each
deadline, each requeued reconcile reads a cache that holds the writes of the
reconciles before it.

`Advance` must run inside a `testing/synctest` bubble, and calls `tb.Fatal`
otherwise. The bubble has these requirements:

- Call `dsk.New` with the bubble's `t`. DSK's watch drain goroutines select
  on `tb.Context().Done()`. A context from outside the bubble never blocks
  durably, so `synctest.Sleep` never returns. `New` with an outer `t` still
  works for `Tick`, `Flush` and `WaitForEvents`, but not for `Advance`.
- Create the work queues and start the controllers inside the bubble, so
  their timers use the bubble's clock.
- Every goroutine in the bubble must eventually block durably. Network I/O
  does not, so use fake clients. `DynamicFromConfig` and `TypedFromConfig`
  with an open watch do not work with `Advance`.
- Call `dsk.LogErrorHandlers(t)` if anything in the bubble may call
  `utilruntime.HandleError` (see [Core API](#core-api)).

On a queue built by `NewRateLimitingQueue`, DSK knows the delay of each
`AddRateLimited`, and `NextRequeue()` and `Advance` count it. On a wrapped
queue (`WrapQueue`, `WrapTypedQueue`), the rate limiter picks the delay where
DSK cannot see it. Those requeues count in `HasPendingRequeues()` until their
item is next dequeued, but `NextRequeue()` ignores them and `Advance` does
not stop for them. Advance by a duration that covers the limiter's delay, or
use `NewRateLimitingQueue`.

## Faults

`d.InjectFault` makes chosen calls fail or stall, with no change to the
controller. `TestExample_InjectFault` runs `startController` with a reconcile
that records the Widget's generation in `status.observedGeneration`, and
asks to try again in a second when the write fails. The first status write
fails with a conflict:

```go
var failures []error
startController(t, d, client, func(name string) (requeueAfter time.Duration) {
	if err := markObserved(t, client, name); err != nil {
		failures = append(failures, err)
		return time.Second // try again in a second
	}
	return 0
})

conflict := apierrors.NewConflict(widget.GVR.GroupResource(), "web", errors.New("the object has been modified"))
d.InjectFault(dsk.ErrorFault(conflict).OnVerb("update").OnSubresource("status").Times(1))

create(t, client, widget.GVR, newWidget("web", 3))
d.TickUntilSteady(2)
if len(failures) != 1 || !apierrors.IsConflict(failures[0]) {
	t.Fatalf("failures = %v, want one conflict", failures)
}

// The retry is a requeue a second out. Advance fires it, and this
// time the write goes through.
d.Advance(time.Second)
if got := observedGeneration(t, client, "web"); got != 1 {
	t.Fatalf("web has status.observedGeneration %d, want 1", got)
}
```

A controller that dropped the error and did not requeue fails with
`web has status.observedGeneration 0, want 1`.

`ErrorFault` returns an error for matching calls. `DelayFault` adds latency
before forwarding the call. `HoldFault` returns a fault and a release
function, and blocks matching calls until release is called. All three
implement `FaultBuilder` with chainable selectors:

| Selector | Matches on |
|---|---|
| `OnVerb(verb)` | API verb: `"get"`, `"list"`, `"watch"`, `"create"`, `"update"`, `"patch"`, `"delete"` |
| `OnResource(gvr)` | `schema.GroupVersionResource` |
| `OnNamespace(ns)` | namespace string |
| `OnName(name)` | object name (watches have no name, so `OnName` never matches a watch) |
| `OnSubresource(sub)` | subresource, for example `"status"`; `""` is the main resource. Unset matches any subresource |
| `OnCluster(name)` | calls through clients wrapped with `InCluster(name)`; see [Several clusters](#several-clusters) |
| `Times(n)` | not a selector: the fault fires only for its first `n` matching calls |

Unset selectors match everything. Selectors compose with AND. Each selector
returns a copy, so one builder can be the base of several faults (copies
made after `Times` share its count).

For conditions the selectors cannot express, `FaultFunc(f)` returns a fault
that calls `f(verb, gvr, namespace, name, subresource)` for every call. A
non-nil error fires the fault and is returned to the caller; nil leaves the
call alone. `f` runs under the fault set's lock, so it must be quick and must
not call back into the DSK.

When several faults match a call, the one injected last fires.
`d.RemoveFault(h)` removes one fault, `d.ClearFaults()` removes them all,
and `dsk.WithFaults(...)` passed to `New` injects faults from the start.

## Several clusters

A controller that talks to more than one apiserver gets one fake per
cluster, each wrapped with a name: `d.Dynamic(fake, dsk.InCluster("eu"))`.
DSK keeps each cluster's watches, handlers and expected events apart, so the
same GVR, namespace and selector watched on two clusters do not collide, and
one `Tick` waits for the handlers on all of them. `PendingEvent.Cluster()`
names an event's cluster. A client wrapped without `InCluster` is in
cluster `""`. `OnCluster(name)` scopes a fault to one cluster.

`d.Partition(name)` cuts a cluster off, as a network partition would. Every
call through its clients, reads and watches included, fails with a
connection-refused error (`utilnet.IsConnectionRefused`), and watch events
from it stay in DSK: `Tick`, `Step`, `Buffer`, `WaitForEvents` and
`IsSteady` leave them out. `d.RemoveFault(h)` heals it, and the next `Tick`
delivers the held events in their original order. Two gaps: `Flush` delivers
the events it is given, so a slice from a `Buffer` call made before
`Partition` still delivers that cluster's events; and over HTTP only resource
requests fail, while discovery (`/api`, `/apis`) still reaches the server.

`TestExample_Partition` writes three Widgets to `eu`, then cuts `eu` off
before their events reach the controller. `queueNewWidgets` returns a queue
that a cache on one cluster adds each new Widget's name to:

```go
us := newClient(t, d, dsk.InCluster("us"))
eu := newClient(t, d, dsk.InCluster("eu"))
usQueue := queueNewWidgets(t, d, us)
euQueue := queueNewWidgets(t, d, eu)

for _, name := range []string{"a", "b", "c"} {
	create(t, eu, widget.GVR, newWidget(name, 1))
}
partition := d.Partition("eu")

_, err := eu.Resource(widget.GVR).Namespace("default").Get(t.Context(), "a", metav1.GetOptions{})
if !utilnet.IsConnectionRefused(err) {
	t.Fatalf("Get from eu: got %v, want connection refused", err)
}
create(t, us, widget.GVR, newWidget("web", 1))
d.Tick()
// us carries on; eu's events wait in DSK.
if got, want := takeAll(usQueue), []string{"web"}; !slices.Equal(got, want) {
	t.Fatalf("queued %v from us, want %v", got, want)
}
if euQueue.Len() != 0 {
	t.Fatalf("queued %d Widgets from eu while it was cut off", euQueue.Len())
}

d.RemoveFault(partition)
d.Tick()
if got, want := takeAll(euQueue), []string{"a", "b", "c"}; !slices.Equal(got, want) {
	t.Fatalf("after healing, queued %v from eu, want %v", got, want)
}
```

## Core API

### `DSK`

```go
d := dsk.New(t, dsk.WithWaitBudget(time.Minute)) // one per test scenario; options are optional
client := d.Dynamic(fake)                    // fake dynamic.Interface (reactor path)
client := d.Dynamic(fake, dsk.InCluster("eu")) // a client of the cluster named eu; every client constructor takes it
client, err := d.DynamicFromConfig(cfg)      // real dynamic client (transport path)
client := d.Typed(fake)                      // fake kubernetes.Interface (reactor path)
client, err := d.TypedFromConfig(cfg)        // real typed client (transport path)
q      := d.NewRateLimitingQueue(rl, cfg)    // DSK-built rate-limiting queue (preferred)
q      := d.WrapQueue(q)                     // wrap workqueue.RateLimitingInterface
q      := d.WrapTypedQueue(q)                // wrap workqueue.TypedRateLimitingInterface[T]
q      := d.WrapQueue(q, dsk.Drained())      // workers drain this queue; always wait for its items
set    := informers.NewSet(informers.WithInformerWrapper(d.WrapInformer)) // track informers.Set handlers
dsk.LogErrorHandlers(t)                      // route utilruntime.HandleError to t.Logf (synctest)

buf := d.Buffer()                       // []PendingEvent — snapshot of buffered events, in Tick order
d.WaitForEvents(n)                      // block until ≥n events are buffered (no prior write needed)
d.Flush(buf)                            // deliver events in the given order, wait for reconciles
d.Step()                                // flush only the first buffered event; false if none
d.Tick()                                // flush all buffered events (= Flush(Buffer()))
d.Ticks(n)                              // Tick n times
d.TickUntilSteady(n)                    // Tick up to n times; tb.Fatal if not steady
ok  := d.IsSteady()                     // true when buffer empty and all queues idle
ok  := d.HasPendingRequeues()           // true when an AddAfter/AddRateLimited requeue has not fired yet
dur, ok := d.NextRequeue()              // time until the earliest requeue with a known deadline
d.Advance(dur)                          // synctest only: move virtual time by dur, settling at each requeue deadline

h   := d.InjectFault(dsk.ErrorFault(err).OnVerb("update")) // fail matching calls; also DelayFault, HoldFault, FaultFunc
h   := d.Partition("eu")                // cut a named cluster off; its events stay buffered
d.RemoveFault(h)                        // remove one fault, or heal a partition
d.ClearFaults()                         // remove every fault and heal every partition
```

`NewRateLimitingQueue` is the DSK counterpart of
`workqueue.NewTypedRateLimitingQueueWithConfig`; `cfg.DelayingQueue` and
`cfg.Clock` must be nil. Because DSK builds the queue, it sees every item
enter it, including requeues that come due, and the delay of each
`AddRateLimited`. A wrapped queue sees neither.
Register all queues before the first `Tick` or `Flush`.

Every wait that can hang (for the watch events that writes owe, for informer
handlers, for a tick's reconciles, for queues to go idle) is bounded by the
wait budget, 10 minutes by default. When a wait runs out of budget, DSK calls
`tb.Fatal` with a message that names what is owed. Inside a
`testing/synctest` bubble the budget is virtual time, so a wait that can
never finish fails at once. `WithWaitBudget(0)` removes the bound.

Inside a `testing/synctest` bubble, call `dsk.LogErrorHandlers(t)` if
anything in the bubble may call `utilruntime.HandleError`. The default
handlers include a rate limiter that remembers the real time when the package
was initialized; the bubble's clock starts in 2000, so the first
`HandleError` sleeps for decades of virtual time. `LogErrorHandlers` replaces
the handlers with one that logs through `t.Logf`, and restores them in
`t.Cleanup`. It changes a package global, so do not use it in parallel tests.

Call `d.Dynamic` or `d.Typed` once per fake client and share the result: each
call installs another DSK reactor on the fake, and every write then runs
through both.

### `PendingEvent`

`Buffer()` returns `[]PendingEvent`. Each value embeds `watch.Event` (giving
access to `Type` and `Object`) and carries an unexported routing pointer.
Slices of `PendingEvent` can be filtered, sorted, or passed directly to
`pgregory.net/rapid` generators. Accessors:

| Accessor | Returns |
|---|---|
| `GVR()` | the resource the event is for |
| `ResourceVersion()` | the event object's resourceVersion, or `""` |
| `Watch()` | the `WatchID` of the intercepted watch that delivers the event; unique per watch |
| `Cluster()` | the name the event's client was given with `InCluster`, or `""` |

`Buffer()` returns events in the order `Tick` delivers them. Each watch keeps
its arrival order, as an apiserver guarantees for one watch. Across watches,
events follow resourceVersion (write order with
`fake.WithAPIServerSemantics`). Each event sorts at its resourceVersion or at
the position of the event before it on its watch, whichever is later; a
delete event carries the object's last, older, resourceVersion, so this
keeps it after the writes before it on its watch. Events with a non-numeric
or empty resourceVersion, and the events after them on the same watch, come
last, in arrival order.

Pass values from `Buffer()` directly to `Flush()` — do not reconstruct them.

## Use cases

### Steady-state detection

Tick until `IsSteady()` or fail at a max-tick limit. The test fails clearly
instead of hanging.

```go
d.TickUntilSteady(20)
```

### Event ordering (manual)

```go
events := d.Buffer()

// Deliver controller A's events first, then B's
d.Flush(filterFor(events, controllerA))
d.Flush(filterFor(events, controllerB))
assertInvariant(t, client)
```

Each event can be delivered once, so test the reverse ordering in a fresh
DSK, as `TestExample_BufferAndFlush` does.

### Property testing with `pgregory.net/rapid`

`Buffer()` returns a plain Go slice, making it a first-class citizen in
property testing:

```go
rapid.Check(t, func(t *rapid.T) {
    d := dsk.New(t)
    // Instrument each fake once: a second Dynamic call on the same fake
    // stacks a second DSK reactor in front of the first.
    client := d.Dynamic(fake.NewClient(scheme, fake.WithAPIServerSemantics()))
    go controllerA.Run(t.Context(), client, d.WrapQueue(qA))
    go controllerB.Run(t.Context(), client, d.WrapQueue(qB))

    // Write through the DSK-instrumented client so Buffer() waits for the
    // watch event to arrive before returning — no sleep needed.
    createSharedResource(client, ...)

    // rapid generates a random ordering of buffered events
    ordering := rapid.SliceOf(rapid.SampledFrom(d.Buffer())).Draw(t, "ordering")
    d.Flush(ordering)

    assertInvariant(t, client)
})
```

## Client coverage

`d.Dynamic()` and `d.Typed()` intercept Watch calls for **all resource
types**:

- **Fake clients** (those satisfying the reactor interface, e.g.
  `fake.NewClient(scheme)`, `k8sfake.NewSimpleClientset()`): a universal
  watch reactor and write observer are installed on the underlying client.
  No per-type wrapper code is needed.
- **Real clients** (`DynamicFromConfig`, `TypedFromConfig`): the HTTP
  `RoundTripper` is wrapped at the config level, so all
  group-version-resource paths are intercepted transparently.

On fake clients every write, `Apply` and `ApplyStatus` included (fakes send
them as apply patches), reaches DSK's reactor, which runs the faults, records
the watch events the write owes, and answers the write with the fake's own
reactors. No
wrapper is involved.

### The fake's reaction chain

`d.Dynamic(fake)` and `d.Typed(fake)` capture the fake's reaction chain. Add
the fake's own reactors before the call:

- DSK copies the fake's reaction chain once, inside `Dynamic` or `Typed`, and
  puts its own reactor in front. DSK's reactor runs the faults and answers
  each action with the copied chain.
- A reactor prepended after the call runs in front of DSK's. If it handles an
  action, DSK's faults and write expectations do not run for that action. A
  watch reactor prepended after the call also bypasses DSK's watch
  interception.
- A reactor appended after the call never runs: DSK's reactor answers every
  action except a watch, with an error if no reactor in the copied chain
  handles it.

### API server semantics on the fake

`fake.NewClient(scheme, fake.WithAPIServerSemantics())` gives `client/fake`
the write bookkeeping of a real API server: create sets a UID, the
creationTimestamp and generation 1; every stored write gets a new
resourceVersion from one increasing counter; a stale resourceVersion is a
Conflict; main-resource writes keep the status and bump the generation only
on a spec change; status writes keep everything but the status; and a write
that changes nothing is a no-op that stores nothing and sends no watch event.
Seed objects (`fake.WithObjects`) get the create metadata they lack and keep
what they carry. DSK detects such no-op writes by resourceVersion and expects
no event for them. Without the option, the fake behaves exactly as before:
the upstream tracker does not assign resourceVersions as an API server does,
and every successful write sends an event, so DSK expects one for every
write.

### Choosing a fake

DSK works with any fake that has a reaction chain; `client/fake` is not
required. DSK answers each write with the fake's own reactors and adds no API
behavior of its own. In particular, an apply the fake cannot do returns the
fake's error: DSK does not turn it into a create or update. What a test can
exercise therefore depends on the fake:

| | `dynamicfake.NewSimpleDynamicClient` | `fake.NewClient` | `fake.NewClient` + `WithAPIServerSemantics` | `k8sfake.NewSimpleClientset` | `k8sfake.NewClientset` |
|---|---|---|---|---|---|
| Server-side apply | No: NotFound for a new object, an error for an existing one | Yes, with managedFields | Yes, with managedFields | Partly: NotFound for a new object; an existing one gets a strategic merge patch, without managedFields | Yes, with managedFields |
| Strategic merge patch | No | Kinds with a Go type in the scheme; 415 for CRD resources | Same | Yes (typed) | Yes (typed) |
| JSON and merge patch | Yes | Yes | Yes | Yes | Yes |
| resourceVersion, UID, generation set as by an API server | No | No | Yes | No | No |
| Stale resourceVersion is a Conflict | No | No | Yes | No | No |
| Write that changes nothing sends no watch event | No | No | Yes | No | No |
| Status kept apart from the main resource | No | No | Yes | No | No |

Notes:

- On fakes without API server semantics, every successful write sends a
  watch event, and DSK expects one.
- Server-side apply in `client/fake` merges by schema. Built-in types use the
  Kubernetes OpenAPI spec embedded in the package. CRD resources use the
  schema of the CRDs given with `fake.WithCRDs` or `fake.WithCRDBytes`,
  including `x-kubernetes-list-type` and `x-kubernetes-list-map-keys` (the
  kubebuilder `+listType` and `+listMapKey` markers). Without a schema, the
  fake deduces one: maps merge field by field and lists are replaced whole.
- A real API server accepts only JSON patch, merge patch and apply for CRD
  resources. `client/fake` returns 415 for a strategic merge patch to a
  resource registered with `WithCRDs` or `WithCRDBytes`. A kind with a Go type
  in the scheme that is not registered as a CRD gets a strategic merge patch,
  as an aggregated API server would give it.

## Limitations

- **In-process only.** DSK mediates calls to an existing Kubernetes client —
  it does not run its own API server. This is by design: DSK works with
  whatever client your controller already uses (envtest, kind, fake), so
  there is nothing new to deploy or configure.
- **`IsSteady()` ignores the delay heap.** `Len()` does not count items
  queued via `AddRateLimited` or `AddAfter(d > 0)` until they leave the delay
  heap, so `IsSteady()` can be true while a requeue is still due. Check
  `HasPendingRequeues()` too, and use `Advance` inside a `testing/synctest`
  bubble to fire the requeue (see
  [Requeues and virtual time](#requeues-and-virtual-time)).
- **Rate-limited delays on wrapped queues are not known.** On a queue built
  by `NewRateLimitingQueue`, `NextRequeue()` reports `AddRateLimited`
  deadlines. On a wrapped queue it reports only `AddAfter` deadlines, because
  the rate limiter picks the `AddRateLimited` delay where DSK cannot see it.
- **No-op writes over HTTP.** A real cluster sends no watch event for a write
  that changes nothing, but on the transport path DSK still expects one.
  `Tick`, `Buffer` and `Step` wait for it until the wait budget runs out,
  then call `tb.Fatal`. Test no-op writes with `fake.WithAPIServerSemantics`.
- **Relabel-out by PUT over HTTP.** DSK takes a PUT's labels from the request
  body, which holds the new labels. A PUT that takes an object out of a
  selector watch's selector sends that watch a DELETED event that `Tick` does
  not wait for. The event is still buffered if it arrives, and a later `Tick`
  delivers it.
- **A watch that closes over HTTP.** A watch that closes gives up the events
  writes still owe it. On a fake client those are the events left unread in
  the watch. Over HTTP, DSK cannot see an event the server sent before the
  watch closed, so `Tick` waits for it until the wait budget runs out.
- **One watch per key.** Two live watches with the same GVR, namespace and
  label selector credit the same handlers twice per write, so `Tick` may wait
  for handler calls that never come (DSK logs this). An `informers.Set`
  shares a watch only when the cluster, GVR, namespace, `selector.String()`,
  resync period and type parameter all match.

The package documentation ([doc.go](doc.go)) lists the full set of known
limits.

## Static analysis

A `go` statement inside an event handler can call `queue.Add` after the
handler returns. DSK counts a handler as finished when it returns, so it
never sees that enqueue, and `Tick` can report a steady state too early. The
[asynchandler](../analyzers/asynchandler) analyzer reports `go` statements in
the handlers of `cache.ResourceEventHandlerFuncs`,
`cache.ResourceEventHandlerDetailedFuncs`, and types that implement
`cache.ResourceEventHandler`.

Run it with `go vet`:

```sh
go build -o asynchandler ./analyzers/asynchandler/cmd/asynchandler
go vet -vettool=./asynchandler ./...
```

It checks only function literals written in the handler fields, and the
`OnAdd`, `OnUpdate` and `OnDelete` methods. It does not follow method values,
handlers assigned later, or functions the handler calls. The analyzer's
README lists what it flags and what it misses.
