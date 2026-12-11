# idiomtest

Testing a controller's pass means building the same block every time: a fake
dynamic client, informers over it that have synced, a fake queue, an event
recorder, all put in one context. `idiomtest.New(t)` builds that block.
`f.Run(steps...)` runs a pass and returns how it ended. When a check fails, it
prints the chart of the steps every pass on the Fixture took.

The examples below are in [example_test.go](example_test.go). They share a
small setup: `forWidget` is the step a pass starts with (which Widget it is
for), and `settingsFor(f)` is a `component.Managed` for the ConfigMap of
settings a Widget owns, over a Resource that `f.NewResource` built.

## Run a pass

```go
func TestExample_Run(t *testing.T) {
	f := idiomtest.New(t)
	settings := settingsFor(f)

	f.Run(forWidget("web"), settings.Ensure(), queue.Done).RequireDone(t)

	cm, err := f.Client().Resource(configMapsGVR).Namespace("default").Get(f.Context(), "web-settings", metav1.GetOptions{})
	require.NoError(t, err)
	mode, _, _ := unstructured.NestedString(cm.Object, "data", "mode")
	require.Equal(t, "fast", mode)
}
```

`RequireDone` checks that the pass called `queue.Done` once and requeued
nothing. `RequireRequeued` and `RequireContinued` check the other two ways a
pass can end.

If the apply had failed and the pass had requeued instead, the test fails
with the chart of the runs and the queue calls the pass made:

```text
--- FAIL: TestExample_Run (0.13s)
    example_test.go:37: stateDiagram-v2
            state "Ensure configmaps" as Ensure_configmaps
            [*] --> forWidget
            forWidget --> Ensure_configmaps : 1
            Ensure_configmaps --> [*] : terminated: requeued

    example_test.go:37: idiomtest: want exactly one Done call and no requeues; got Done=0 Requeue=0 RequeueAfter=0 RequeueErr=1 RequeueAPIErr=0
```

## Inject an API error

```go
func TestExample_FailNext(t *testing.T) {
	f := idiomtest.New(t)
	settings := settingsFor(f)

	f.FailNext("patch", "configmaps", apierrors.NewServiceUnavailable("etcd is down"))
	f.Run(forWidget("web"), settings.Ensure(), queue.Done).RequireRequeued(t)
	require.Equal(t, 1, f.Queue().RequeueAPIErrCallCount())

	f.Run(forWidget("web"), settings.Ensure(), queue.Done).RequireDone(t)
}
```

`FailNext` fails only the next matching call; `Fail` fails every matching
call until you call the func it returns. A `Require*` check counts only the
queue calls of the `Run` it came from, but the counts on `f.Queue()` and the
chart add up over every `Run` on one Fixture, so build a new Fixture for each
separate scenario.

## Read from a typed cache

```go
func TestExample_Cache(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, widget.AddToScheme(scheme))
	web := widget.New("web")
	web.Namespace = "default"
	f := idiomtest.New(t, idiomtest.WithScheme(scheme), idiomtest.WithObjects(web))

	widgets := f.Cache[*widget.Widget](widget.GVR)
	cached, ok := widgets.Get("default", "web")
	require.True(t, ok)
	require.Equal(t, "web", cached.Name)

	api := widget.New("api")
	api.Namespace = "default"
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(api)
	require.NoError(t, err)
	_, err = f.Client().Resource(widget.GVR).Namespace("default").Create(f.Context(), &unstructured.Unstructured{Object: u}, metav1.CreateOptions{})
	require.NoError(t, err)

	require.True(t, f.SettleCaches(5*time.Second))
	require.Len(t, widgets.List(labels.Everything()), 2)
}
```

`f.Cache` returns a synced `informers.Cache` over the fixture's client, closed
when the test ends. A write through the client reaches the cache a moment
later; `SettleCaches` waits until every cache the fixture built matches the
client.

## Also on Fixture

- `RunFor(instance, steps...)` is `Run`, with the run tagged as `instance` in the chart.
- `Result.Trace()` returns the Mermaid chart a failed `Require*` check prints.
- `Actions()` lists every call made through the fake client, in order.
- `Recorder()` is the fake event recorder; read emitted events from its `Events` channel.
- `Caches()` returns a `CacheHandle` (GVR, `Covers`, `List`) for each cache the fixture built.
- `Set()` and `Cluster()` are the `informers.Set` and `informers.Cluster`, for code that opens its own watches.
- `Close()` closes every cache now instead of at test end, for a test that builds many Fixtures.
- `WithListKinds` gives the fake client list kinds it cannot derive from the scheme.
