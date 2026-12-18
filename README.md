# controller-idioms

[![Go Report Card](https://goreportcard.com/badge/github.com/authzed/controller-idioms)](https://goreportcard.com/report/github.com/authzed/controller-idioms)
[![Go Documentation](https://pkg.go.dev/badge/github.com/authzed/controller-idioms)](https://pkg.go.dev/github.com/authzed/controller-idioms)
[![Discord Server](https://img.shields.io/discord/844600078504951838?color=7289da&logo=discord "Discord Server")](https://discord.gg/jTysUaxXzM)
[![Twitter](https://img.shields.io/twitter/follow/authzed?color=%23179CF0&logo=twitter&style=flat-square&label=@authzed "@authzed on Twitter")](https://twitter.com/authzed)

[Watch a short overview of controller-idioms on CNCF's YouTube](https://www.youtube.com/watch?v=yHJR8d9oHFI)

controller-idioms is a collection of generic libraries that complement and extend fundamental Kubernetes libraries (e.g. [controller-runtime]) to implement best practices for Kubernetes controllers.

These libraries were originally developed by [Authzed] to build the [SpiceDB Operator] and their internal projects powering [Authzed Dedicated].

[controller-runtime]: https://github.com/kubernetes-sigs/controller-runtime
[Authzed]: https://authzed.com
[SpiceDB Operator]: https://github.com/authzed/spicedb-operator
[Authzed Dedicated]: https://authzed.com/pricing

Available idioms include:

- **[adopt]**: efficiently watch resources the controller doesn't own (e.g. references to a secret or configmap)
- **[asynchandler]**: a vet check for goroutines started inside informer event handlers
- **[bootstrap]**: install required CRDs and default CRs typically for CD pipelines
- **[component]**: manage and aggregate resources that are created on behalf of another resource
- **[dsk]**: a deterministic simulated Kubernetes that runs a controller under test one tick at a time
- **[events]**: record Kubernetes events from a reconcile pass as steps
- **[fileinformer]**: an InformerFactory that watches local files typically for loading config without restarting
- **[graph]**: declare what a controller owns and references once, and derive its steps and requeues from that
- **[hash]**: hashing resources to detect modifications
- **[idiomtest]**: test a reconcile pass in one call against a fake client, synced informers and a fake queue
- **[informers]**: typed, shared, refcounted informer caches
- **[jobgate]**: hold steps until a Job has run
- **[metaapply]**: apply metadata changes (labels, annotations, finalizers) to existing objects without recreating them or dropping fields
- **[metrics]**: metrics for resources that implement standard `metav1.Condition` arrays
- **[modeltest]**: property-test that a reconcile pass converges and is idempotent
- **[patches]**: let users patch the objects a controller generates
- **[pause]**: handler that allows users stop the controller reconciling a particular resource without stopping the controller
- **[remote]**: build clients for other clusters from kubeconfig Secrets, safely
- **[resource]**: declare once how a controller marks the objects it manages
- **[spawn]**: run a child controller per owner object
- **[state]**: write a reconcile pass as a sequence of named steps
- **[static]**: controller for "static" resources that should always exist on startup
- **[status]**: write an object's status once per reconcile pass
- **[viz]**: chart the states a controller's passes took

[adopt]: https://pkg.go.dev/github.com/authzed/controller-idioms/adopt
[asynchandler]: ./analyzers/asynchandler/README.md
[bootstrap]: https://pkg.go.dev/github.com/authzed/controller-idioms/bootstrap
[component]: https://pkg.go.dev/github.com/authzed/controller-idioms/component
[dsk]: ./dsk/README.md
[events]: https://pkg.go.dev/github.com/authzed/controller-idioms/events
[fileinformer]: https://pkg.go.dev/github.com/authzed/controller-idioms/fileinformer
[graph]: https://pkg.go.dev/github.com/authzed/controller-idioms/graph
[hash]: https://pkg.go.dev/github.com/authzed/controller-idioms/hash
[idiomtest]: https://pkg.go.dev/github.com/authzed/controller-idioms/idiomtest
[informers]: https://pkg.go.dev/github.com/authzed/controller-idioms/informers
[jobgate]: https://pkg.go.dev/github.com/authzed/controller-idioms/jobgate
[metaapply]: https://pkg.go.dev/github.com/authzed/controller-idioms/metaapply
[metrics]: https://pkg.go.dev/github.com/authzed/controller-idioms/metrics
[modeltest]: https://pkg.go.dev/github.com/authzed/controller-idioms/modeltest
[patches]: https://pkg.go.dev/github.com/authzed/controller-idioms/patches
[pause]: https://pkg.go.dev/github.com/authzed/controller-idioms/pause
[remote]: https://pkg.go.dev/github.com/authzed/controller-idioms/remote
[resource]: https://pkg.go.dev/github.com/authzed/controller-idioms/resource
[spawn]: https://pkg.go.dev/github.com/authzed/controller-idioms/spawn
[state]: https://pkg.go.dev/github.com/authzed/controller-idioms/state
[static]: https://pkg.go.dev/github.com/authzed/controller-idioms/static
[status]: https://pkg.go.dev/github.com/authzed/controller-idioms/status
[viz]: https://pkg.go.dev/github.com/authzed/controller-idioms/viz

Have questions? Join our [Discord].

Looking to contribute? See [CONTRIBUTING.md].

[Discord]: https://authzed.com/discord
[CONTRIBUTING.md]: https://github.com/authzed/controller-idioms/blob/main/CONTRIBUTING.md

## Overview

This section covers handlers and the packages around them. To write a pass
as a sequence of state steps instead, see [State steps: a tour](#state-steps-a-tour).

### Handlers

A `Handler` is a small, composable, reusable piece of a controller's state machine.
It has a simple, familiar signature:

```go
func (h *MyHandler) Handle(context.Context) {
	// do some work
}
```

Handlers are similar to an [`http.Handler`](https://pkg.go.dev/net/http#Handler) or a [`grpc.UnaryHandler`](https://pkg.go.dev/google.golang.org/grpc#UnaryHandler), but can pass control to another handler as needed.  
This allows handlers to compose in nice ways:

```go
func mainControlLoop(ctx context.Context) {
	handler.Chain(
		validateServiceAccount,
		handler.Parallel(
			createJob,
			createPersistentVolume, 
        )
    ).Handle(ctx)
}
```

The `handler` package contains utilities for building, composing, and decorating handlers, and for building large state machines with them.
See the [docs](https://pkg.go.dev/github.com/authzed/controller-idioms/handler) for more details.

Handlers take some inspiration from [statecharts](https://statecharts.dev/) to deal with the complexity of writing and maintaining controllers, while staying close to golang idioms.

### Typed Context

Breaking a controller down into small pieces with `Handler`s means that each piece either needs to re-calculate results from other stages or fetch the previously computed result from `context`.

The `typedctx` package provides generic helpers for storing / retrieving values from a `context.Context`.

```go
var CtxExpensiveObject = typedctx.NewKey[ExpensiveComputation]()

func (h *ComputeHandler) Handle(ctx context.Context) {
    ctx = CtxExpensiveObject.WithValue(ctx, myComputedExpensiveObject)
}

func (h *UseHandler) Handle(ctx context.Context) {
    precomputedExpensiveObject = CtxExpensiveObject.MustValue(ctx)
	// do something with object
}
```

`Handlers` are typically chained in a way that preserves the context between handlers, but not always.

For example:

```go
var CtxExpensiveObject = typedctx.NewKey[ExpensiveComputation]()

func (h *ComputeHandler) Handle(ctx context.Context) {
    ctx = CtxExpensiveObject.WithValue(ctx, myComputedExpensiveObject)
}

func (h *DecorateHandler) Handle(ctx context.Context) {
	ComputeHandler{}.Handle(ctx)

    // this fails, because the ctx passed into the wrapped handler isn't passed back out 
    CtxExpensiveObject.MustValue(ctx)	
}
```

To deal with these cases, `typedctx` provides a `Boxed` context type that instead stores a pointer to the object, with additional helpers for making a "space" for the pointer to be filled in later.

```go
var CtxExpensiveObject = typedctx.Boxed[ExpensiveComputation](nil)

func (h *ComputeHandler) Handle(ctx context.Context) {
    ctx = CtxExpensiveObject.WithValue(ctx, myComputedExpensiveObject)
}

func (h *DecorateHandler) Handle(ctx context.Context) {
	// adds an empty pointer
	ctx = CtxExpensiveObject.WithBox(ctx)
	
	// fills in the pointer - note that the implementation of ComputeHandler didn't change
	ComputeHandler{}.Handle(ctx)

	// now this succeeds, and returns the unboxed value 
	CtxExpensiveObject.MustValue(ctx)	
}
```

### Typed Informers, Listers, Indexers

The `typed` package converts (dynamic) kube informers, listers, and indexers into typed counterparts via generics.

```go
informerFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, defaultResync, namespace, tweakListOptions)
indexer := informerFactory.ForResource(corev1.SchemeGroupVersion.WithResource("secrets")).Informer().Indexer()
secretIndexer := typed.NewIndexer[*corev1.Secret](indexer)

// secrets is []*corev1.Secret instead of unstructured
secrets, err := secretIndexer.ByIndex("my-index-name", "my-index-value")
```

### Controllers and Managers

The `manager` package provides an optional lightweight controller `Manager` abstraction (similar to kubernetes controller manager, or the manager from controller runtime). It also provides a simple `Controller` abstraction and some basic implementations.

The rest of `controller-idioms` can be used without using these if you are already using another solution.

#### `Manager`

- provides a way to start and stop a collection of controllers together
- controllers can be dynamically added/removed after the manager has started
- starts health / debug servers that tie into the health of the underlying controllers

#### `BasicController`

- provides default implementations of health and debug servers

#### `OwnedResourceController`

- implements the most common pattern for a controller: reconciling a single resource type via a workqueue
- has a single queue managing a single type
- on start, starts processing objects from the queue
- doesn't start any informers

### Informer Factory Registry

It can be useful to access the informer cache of one controller from another place, so that multiple controllers in the same binary don't need to open separate connections against the kube apiserver and maintain separate caches of the same objects.

The `typed` package provides a `Registry` that synchronizes access to shared informer factories across multiple controllers.

### Queue

The `queue` package provides helpers for working with client-go's `workqueues`.

`queue.OperationsContext` can be used from within a `Handler` to control the behavior of the queue that has called the handler.

The queue operations are:

- Done (stop processing the current key)
- Requeue (requeue the current key)
- RequeueAfter (wait for some period of time before requeuing the current key)
- ReqeueueErr (record an error and requeue)
- RequeueAPIError (requeue after waiting according to the priority and fairness response from the apiserver)

If calling these controls from a handler, it's important to `return` immediately so that the handler does not continue processing a key that the queue thinks has stopped.

### Middleware

Middleware can be injected between handlers with the `middleware` package.

```go
middleware.ChainWithMiddleware(
    middleware.NewHandlerLoggingMiddleware(4),
)(
    c.checkPause,
    c.adoptSecret,
    c.validate
).Handle(ctx)
```

## State steps: a tour

Handlers are one way to write a reconcile pass. The packages below give a
second way: a pass is a `state.Sequence` of steps, and each idiom is a step
constructor. Handlers keep working, neither API is deprecated, and
`handler.AsStep` lets a controller move one handler at a time.

Here is one whole pass of a controller for a Widget custom resource. It reads
the Widget, stops if a user paused it, keeps a finalizer on it, adopts the
Secret its spec names, creates its settings ConfigMap, and reports Ready.
Pause and the finalizer steps write the Widget themselves, so they run before
`Batched`, which writes the status once, at the end, from the Widget the
finalizer write returned. See [graph's Example_pass](./graph/example_test.go).

```go
cleanup := finalizer.New[*widget.Widget](cluster.client, widget.GVR, widget.GVK, "example.authzed.com/cleanup")
g := widgetGraph(cluster)

pass := state.Sequence(
	state.Do(cluster.getWidget),
	pause.Pause("example.authzed.com/paused", widgetObject, cluster.updateStatus),
	finalizer.SetFinalizer(widgetObject, cleanup.Add),
	finalizer.Finalize(widgetObject, cleanup.Remove, state.Do(deleteBackups)),
	widgetStatus.Batched(cluster.updateStatus,
		g.Steps(),
		state.Do(markReady),
		queue.Done,
	),
)

cluster.runPass(ownerOf(web), "creds", pass)
```

`cluster.runPass` is the example's test helper: it runs one pass against
`client/fake` and prints what the pass asked of the queue.

The sections below take one idea each. Every snippet is lines from the
package's examples; follow the link for the whole example and its output.
The snippets that call `cluster.runPass` use each example's own copy of that
helper.

### Writing a pass

#### A pass reads top to bottom as named states

A pass is a sequence of steps, and each step is a state named after its
function. See [state](./state/example_test.go).

```go
pass := state.Sequence(
	state.Do(fetch),
	state.NewStepFunc(validate),
	state.Do(apply),
)
```

#### Record an event as a step

The event recorder and the reconciled object travel in the context, so
recording an event is one step in the pass.
See [events](./events/example_test.go).

```go
pass := state.Sequence(
	state.NewStepFunc(validate(spec)),
	events.Normal("Scheduled", "scheduled %q", spec),
)

recorder := record.NewFakeRecorder(10)
state.Run(events.WithRecorder(context.Background(), recorder, job()), pass)
```

#### Write status once per pass

Steps record conditions as they go, and `Batched` writes them in one call at
the end of the pass, even when a step in the pass wrote the object itself.
See [status](./status/example_test.go).

```go
pass := widgetStatus.Batched(patch,
	state.Do(setReady),
	state.Do(setProgressing),
	queue.Done,
)
```

#### Pause as a step

`pause.Pause` is the first step of a pass: a paused object gets a `Paused`
condition and the pass stops there.
See [pause](./pause/example_test.go).

```go
pass := state.Sequence(
	pause.Pause(pausedLabel, widgetKey, patchStatus),
	state.Do(reconcile),
	queue.Done,
)
```

#### Finalizers as steps

`SetFinalizer` adds a finalizer, and `Finalize` runs the teardown steps of a
deleted object and removes the finalizer only when they all succeed.
See [finalizer](./finalizer/example_test.go).

```go
cleanup := finalizer.New[*widget.Widget](cluster, widget.GVR, widget.GVK, "example.authzed.com/cleanup")

pass := state.Sequence(
	finalizer.SetFinalizer(widgetKey, cleanup.Add),
	finalizer.Finalize(widgetKey, cleanup.Remove, state.Do(deleteBackups)),
	state.Do(reconcile),
	queue.Done,
)
```

#### Move from handlers one at a time

`handler.AsStep` runs a handler chain as a step, with the steps after it as
its `Next`, so a controller can keep its handlers while it moves to steps.
See [handler](./handler/example_test.go).

```go
pass := state.Sequence(
	state.Do(func(ctx context.Context) context.Context {
		fmt.Println("v2 step: before")
		return ctx
	}),
	handler.AsStep(func(next handler.ContextHandler) handler.ContextHandler {
		return &scaleHandler{Next: handler.NewHandler(next, "next")}
	}),
	state.Do(func(ctx context.Context) context.Context {
		fmt.Println("v2 step: after, replicas =", ctxReplicas.MustValue(ctx))
		return ctx
	}),
)
```

### Owning and referencing objects

#### Declare how you mark objects once

A `resource.Resource` holds the field manager, managed label and owner
annotation a controller uses, so its applies, watch selector and owner index
agree.
See [resource](./resource/example_test.go).

```go
configMaps := resource.New[*corev1.ConfigMap](conv, nil, fakeClient(), configMapsGVR, newConfigMap)
marks := configMaps.Conventions()

nn := types.NamespacedName{Namespace: "default", Name: "web-settings"}
patch := configMaps.NewPatch(nn).
	WithLabels(marks.ManagedLabels()).
	WithAnnotations(map[string]string{marks.OwnerAnnotationKey(web): owned}).
	WithData(map[string]string{"mode": "fast"})

applied, err := configMaps.Apply(ctx, nn, patch, marks.FieldManager, true)

watch := labels.SelectorFromSet(marks.ManagedLabels())
fmt.Println("watched:", watch.Matches(labels.Set(applied.Labels)))
fmt.Println("indexed under:", configMaps.OwnerIndex().Fn(applied))
```

#### Make an owned object exist as one step

`component.Managed` builds an object, applies it when its hash changes, and
deletes the owner's other objects of that kind.
See [component](./component/example_test.go).

```go
settings := component.NewManaged(cluster.configMaps, widgetKey, "example.authzed.com/settings-hash",
	func(ctx context.Context) (*applycorev1.ConfigMapApplyConfiguration, error) {
		web := widgetKey.MustValue(ctx)
		marks := cluster.configMaps.Conventions()
		return applycorev1.ConfigMap(web.Name+"-settings", web.Namespace).
			WithLabels(marks.ManagedLabels()).
			WithAnnotations(map[string]string{marks.OwnerAnnotationKey(web): "owned"}).
			WithData(map[string]string{"mode": "fast"}), nil
	})

web := ownerOf(widget.New("web"))
cluster.runPass(web, settings.Ensure())
```

#### Adopt objects you don't create

`adopt.Adopt` labels an object that a user created, such as a Secret, so the
controller's filtered cache can see it, and records the owner on it.
See [adopt](./adopt/example_test.go).

```go
creds := adopt.New(cluster.secrets, widgetKey, secretRef, credentials)

web := ownerOf(widget.New("web"))
cluster.runPass(web, "creds", state.Sequence(adopt.Adopt(creds), useCredentials))
```

#### Declare what you own and reference

A `graph.Graph` lists what a controller owns and references once, and derives
both the steps of a pass and the event handlers that requeue an owner.
`graph.NewBuilder` makes the caches and resources for it.
See [graph](./graph/example_test.go).

```go
g := graph.Define(graph.Owns(settings), graph.References(creds))

web := ownerOf(widget.New("web"))
cluster.runPass(web, "creds", g.Steps())

queued := make(chan types.NamespacedName, 8)
if err := g.WireRequeue(func(nn types.NamespacedName) { queued <- nn }); err != nil {
	fmt.Println(err)
	return
}
<-queued // the handlers first replay what the caches hold: web-settings and creds
<-queued

cluster.edit(configMapsGVR, "web-settings", `{"data":{"mode":"slow"}}`)
fmt.Println("web-settings edited, queued:", <-queued)
```

#### Let users patch what you generate

`patches.Apply` applies a user's patches, by kind, to an object the controller
generates, so a user can change one field without forking the controller.
See [patches](./patches/example_test.go).

```go
userPatches := []patches.Patch{
	{Kind: "Deployment", Patch: []byte(`{"spec":{"replicas":5}}`)},
}

generated := generatedDeployment()
fmt.Println("replicas before:", *generated.Spec.Replicas)

patched := applyappsv1.Deployment("", "")
if _, _, err := patches.Apply(generated, patched, userPatches, nil); err != nil {
	panic(err)
}
fmt.Println("replicas after:", *patched.Spec.Replicas)
```

#### Hold steps until a Job has run

A `jobgate.Gate`'s `Around` runs the steps it guards only after the Job for
the current target has completed. The guarded steps record the target on the
object the Job gates, here an annotation on the Deployment, and the `done`
func given to `New` reads it back, so later passes run without a Job. The gate
deletes the completed Job on the first pass where `done` reports true, since
the cache `done` reads may see the Job go before it sees the record.
See [jobgate](./jobgate/example_test.go).

```go
migrated := func(ctx context.Context) bool {
	d, ok := cluster.deployments.GetFromCache(widgetKey.MustValue(ctx))
	return ok && d.Annotations[versionKey] == schemaVersion.MustValue(ctx)
}
migration := jobgate.New(jobs, cluster.pods, schemaVersion, migrated).WithPoll(10 * time.Second)

cluster.runPass(web, "v2", migration.Around(rollOut)) // rollOut records v2 on the Deployment
```

#### A child controller per owner

`spawn.Children` starts a child controller when its owner appears, restarts it
when the owner's spec changes, and stops it when the owner goes away.
See [spawn](./spawn/example_test.go).

```go
regions := spawn.NewChildren(owner, spawn.NewRegistry(), currentVersion,
	func(ctx context.Context, v string) (spawn.Child, error) {
		name := owner.MustValue(ctx).Name
		fmt.Println("start", name, v)
		return spawn.Go(ctx, func(ctx context.Context) {
			<-ctx.Done() // a real child runs its controller here
			fmt.Println("stop", name, v)
		}), nil
	})

reconcile(regions.Ensure(), "a", "v1")
reconcile(regions.Ensure(), "a", "v1") // same spec: nothing to do
reconcile(regions.Ensure(), "a", "v2")
reconcile(regions.Teardown(), "a", "v2")
```

#### Clusters from kubeconfig Secrets, safely

`remote.FromKubeconfig` refuses a kubeconfig that would run a plugin or read
local files unless the caller opts in with `AllowLocalCredentials`.
See [remote](./remote/example_test.go).

```go
_, err := remote.FromKubeconfig(ctx, execKubeconfig, remote.WithDialer(fakeCluster))
fmt.Println(err)

// The controller's own operators wrote this one, so trust it.
c, err := remote.FromKubeconfig(ctx, execKubeconfig, remote.WithDialer(fakeCluster),
	remote.AllowLocalCredentials())
```

### Caches and clients

#### Typed caches that share an informer

Two `Watch` calls that ask for the same objects share one informer, and
reads return your Go type.
See [informers](./informers/example_test.go).

```go
set := informers.NewSet()
dbSecrets := labels.SelectorFromSet(labels.Set{"app": "db"})

backups := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithSelector(dbSecrets))
defer backups.Close()
rotation := set.Watch[*corev1.Secret](cluster, secretsGVR, informers.WithSelector(dbSecrets))
defer rotation.Close()
```

#### Live calls that return your Go type

`client.For` wraps a dynamic client so that `Get`, `List`, `Patch` and
`Apply` return a pointer to your Go type.
See [client](./client/example_test.go).

```go
secrets := client.For[*corev1.Secret](cluster, secretsGVR)
secret, err := secrets.Get(context.Background(), "default", "db-credentials", metav1.GetOptions{})
```

#### An owned-resource controller with no v1 registry

`manager.NewOwnedController` builds the owned-resource controller without a
`typed.Registry`, and `WithQueue` lets a test hand it a queue.
See [manager](./manager/example_test.go).

```go
controller := manager.NewOwnedController(
	logr.Discard(), "widgets", widget.GVR, queue.NewQueueOperationsCtx(), record.NewBroadcaster(),
	func(_ context.Context, _ schema.GroupVersionResource, namespace, name string) {
		reconciled <- namespace + "/" + name
	},
	manager.WithQueue(workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())),
)
```

### Testing and tooling

#### A fake client that behaves like an API server

The fake client's server-side apply sees other writers' changes, and
`WithAPIServerSemantics` adds resource versions, conflicts, generations and
finalizers.
See [client/fake](./client/fake/README.md).

```go
client := fake.NewClient(scheme.Scheme,
	fake.WithAPIServerSemantics(),
	fake.WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "settings"},
		Data:       map[string]string{"mode": "fast"},
	}),
)
```

#### Test a pass in one call

`idiomtest.New` builds a fake client, synced informers, a fake queue and an
event recorder, and `Run` runs a pass and reports how it ended.
See [idiomtest](./idiomtest/README.md).

```go
f := idiomtest.New(t)
settings := settingsFor(f)

f.Run(forWidget("web"), settings.Ensure(), queue.Done).RequireDone(t)
```

#### Property-test convergence and idempotency

`modeltest.Check` changes the cluster under a pass in random sequences and
checks that the pass converges, is idempotent and leaves the cache alone.
See [modeltest](./modeltest/README.md).

```go
modeltest.Check(t, modeltest.Config{
	NewFixture: func(t testing.TB) *idiomtest.Fixture { return idiomtest.New(t) },
	Steps: func(f *idiomtest.Fixture) []state.NewStep {
		return []state.NewStep{forWidget("web"), settingsFor(f).Ensure(), queue.Done}
	},
	Operations: map[string]func(modeltest.T, *idiomtest.Fixture){
		"delete-settings": func(t modeltest.T, f *idiomtest.Fixture) {
			err := settings(f).Delete(context.Background(), "web-settings", metav1.DeleteOptions{})
			require.True(t, err == nil || apierrors.IsNotFound(err))
		},
	},
	MaxReconcilesToConverge: 2,
	Invariants: []modeltest.Invariant{{
		Name: "web-settings has mode=fast",
		Check: func(f *idiomtest.Fixture) error {
			cm, err := settings(f).Get(context.Background(), "web-settings", metav1.GetOptions{})
			if err != nil {
				return err
			}
			if mode, _, _ := unstructured.NestedString(cm.Object, "data", "mode"); mode != "fast" {
				return fmt.Errorf("mode is %q", mode)
			}
			return nil
		},
	}},
})
```

#### Test a controller one tick at a time

DSK holds every watch event until the test calls `Tick`, runs requeues in
virtual time, and injects faults and partitions. Its files build only with
`-tags dsk`.
See [dsk](./dsk/README.md).

```go
d := dsk.New(t)
client := newClient(t, d)
startSettingsController(t, d, client)

create(t, client, widget.GVR, newWidget("web", 3))

d.TickUntilSteady(2)
```

#### See the states your passes took

A `viz.Recorder` installed as middleware charts every path a controller's
passes take, as Mermaid or as an XState machine.
See [viz](./viz/example_test.go).

```go
rec := viz.NewRecorder()
ctx := state.WithAmbientMiddleware(context.Background(), rec.Middleware("widgets"))

pass := state.Sequence(
	state.Do(fetch),
	state.When(isDeleting, state.NewTerminalStepFunc(cleanup)),
	state.Do(update),
)

for _, deleting := range []bool{false, true} {
	state.Run(withDeleting(ctx, deleting), pass)
}

chart, _ := rec.Mermaid("widgets")
fmt.Print(chart)
```

#### Catch goroutines started in event handlers

`asynchandler` is a vet check that reports a `go` statement inside an
informer event handler, where the work it enqueues runs after the handler
returns.
See [asynchandler](./analyzers/asynchandler/README.md).

```go
inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
	AddFunc: func(obj any) {
		go q.Add(obj) // reported
	},
})
```
