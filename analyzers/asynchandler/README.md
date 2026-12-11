# asynchandler

`asynchandler` is a vet check for `go` statements inside informer event
handlers.

An event handler should do its work, or enqueue a key, before it returns.
A goroutine started from the handler can call `queue.Add` later, and nothing
that watches the handler can see that call. A test that waits for the
handler to finish has then already moved on, and a simulator such as
[dsk](../../dsk), the deterministic simulated Kubernetes that steps a
controller one tick at a time, cannot tell when the queue is settled. The
diagnostic names dsk for that reason. The check is useful without dsk too:
any test or tool that waits on handlers has the same blind spot.

## What it flags

```go
func handler(q workqueue.Interface) cache.ResourceEventHandlerFuncs {
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			go q.Add(obj) // reported
		},
		UpdateFunc: func(_, obj any) {
			q.Add(obj) // fine: runs before the handler returns
		},
	}
}
```

The diagnostic, reported at the `go` statement:

```text
go statement in event handler: work it enqueues runs after the handler returns, so handler tracking (such as dsk's Flush) cannot see it; enqueue synchronously instead
```

## What it checks

It reports a `go` statement in the body of:

- a function literal written directly in the `AddFunc`, `UpdateFunc` or
  `DeleteFunc` field of a `cache.ResourceEventHandlerFuncs` or
  `cache.ResourceEventHandlerDetailedFuncs` composite literal
- an `OnAdd`, `OnUpdate` or `OnDelete` method declared on a type that
  implements `cache.ResourceEventHandler`

It does not follow code the handler reaches by other routes, so these are
not reported:

- a method value or named function in the field, such as
  `AddFunc: c.onAdd`
- a handler assigned after construction, such as `h.AddFunc = func...`
- a `go` statement in a function the handler calls
- generic `cache.TypedResourceEventHandler` types
- anything that is not a `go` statement, such as a goroutine started by a
  library the handler calls

A report means a goroutine was started. The analyzer does not check that the
goroutine goes on to enqueue anything.

The cases it flags and the cases it leaves alone are in
[testdata/src/example/example.go](testdata/src/example/example.go). The test
runs them with `analysistest`.

## Running it

Build the command and give it to `go vet`:

```sh
go build -o asynchandler ./analyzers/asynchandler/cmd/asynchandler
go vet -vettool=./asynchandler ./...
```

Or run the command directly on packages:

```sh
go run ./analyzers/asynchandler/cmd/asynchandler ./...
```

`asynchandler.Analyzer` is an ordinary `analysis.Analyzer`, so it also works
in your own driver (`multichecker.Main`) or with `analysistest.Run`, as this
package's test does.
