# modeltest

A test of a controller's pass checks one scenario: seed the cluster, run the
pass, check the result. The bugs that reach production are often in the
scenarios nobody wrote: the ConfigMap was deleted between two passes, or
someone stripped an annotation the controller compares. `modeltest.Check`
takes the pass and a list of the ways the cluster can change under it, and
[rapid](https://pkg.go.dev/pgregory.net/rapid) draws random sequences of those
changes. After each change, Check runs the pass until it settles and checks
three properties every controller owes its caller:

- **Convergence**: within `MaxReconcilesToConverge` passes (default 5), a pass
  writes nothing and ends in `queue.Done`.
- **Idempotency**: once settled, one more pass writes nothing.
- **CacheImmutability**: no pass changes an object in an informer cache in
  place.

Then it checks any invariants of your own. When a property fails, rapid
shrinks the sequence to the shortest one that still fails, and prints it.

The example is in [example_test.go](example_test.go). It uses the
[idiomtest](../idiomtest) fixture and the same small setup as the idiomtest
examples: `forWidget` is the step a pass starts with, and `settingsFor(f)` is
a `component.Managed` for the ConfigMap of settings a Widget owns.
`settings(f)` is the fake cluster's ConfigMaps, for operations to change.

## Check a controller

```go
func TestExample_Check(t *testing.T) {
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
			"strip-hash": func(t modeltest.T, f *idiomtest.Fixture) {
				patch := []byte(`{"metadata":{"annotations":{"example.authzed.com/settings-hash":null}}}`)
				_, err := settings(f).Patch(context.Background(), "web-settings", types.MergePatchType, patch, metav1.PatchOptions{})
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
}
```

Each rapid run builds a new fixture and a new pass from `NewFixture` and
`Steps`. An operation plays the part of a user or another controller: it
changes the cluster through `f.Client()`. An earlier operation may have
deleted the object already, so each one accepts not-found.
`MaxReconcilesToConverge: 2` says that after any change, Ensure needs one pass
to apply and one more to find nothing to do.

## When a bug needs the right sequence

Here the pass remembers that it already created the ConfigMap, and skips
Ensure from then on:

```go
Steps: func(f *idiomtest.Fixture) []state.NewStep {
	created := false
	return []state.NewStep{
		forWidget("web"),
		state.When(func(context.Context) bool { return !created },
			settingsFor(f).Ensure(),
			state.Do(func(ctx context.Context) context.Context { created = true; return ctx }),
		),
		queue.Done,
	}
},
```

Every one-pass test of this controller passes, and so does every test that
runs it twice on an unchanged cluster. It goes wrong only when someone
deletes the ConfigMap after the first pass: no later pass creates it again.
Each settled pass still writes nothing and ends in `queue.Done`, so
Convergence and Idempotency hold; the test's own invariant fails. rapid
found it on its first run ("failed after 0 tests" means no run passed before
the failing one), then shrank that run's sequence of drawn changes to the
one that matters:

```text
--- FAIL: TestExample_Check (33.72s)
    example_test.go:36: [rapid] failed after 0 tests: web-settings has mode=fast: configmaps "web-settings" not found
        To reproduce, specify -run="TestExample_Check" -rapid.failfile="testdata/rapid/TestExample_Check/TestExample_Check-20261211152137-37460.fail" (or -rapid.seed=7294910818377298823)
        Failed test output:
    modeltest.go:175: [rapid] draw action: "delete-settings"
    modeltest.go:163: web-settings has mode=fast: configmaps "web-settings" not found
```

Most of the 33 seconds is shrinking: rapid reruns the test, with a new
fixture each time, on shorter and shorter sequences.

rapid writes the failing sequence to `testdata/rapid`; rerun with
`-rapid.failfile` to replay it. Add `testdata/rapid` to `.gitignore`, or
commit a failfile on purpose as a regression case.

A pass that writes on every run, such as a Build that stamps `time.Now()`
into an annotation, fails too. It fails at Convergence, on the first settle,
before any change is drawn, so a two-pass test would catch it just as well.

## How long it runs

By default rapid makes 100 runs of about 30 changes each, and every check
runs several passes. Bound that with `-rapid.checks` and `-rapid.steps` (or
`RAPID_CHECKS` and `RAPID_STEPS`). This package's tests run with
`-rapid.checks=15 -rapid.steps=6`, set in `TestMain` unless a flag or
environment variable already gives a budget, and `TestExample_Check` takes
about 2 seconds.

We recommend 15 checks of 6 steps for the tests that run on every change.
rapid's defaults (100 of 30) do about 30 times the work. Save them, or more,
for a nightly or pre-release run.

## Also in Config

- `Interleave` lets an operation land between single passes, so it sees a
  cluster the controller has only half reconciled. Check adds two actions,
  `reconcile` (one pass) and `settle` (run every invariant).
- `AllowRequeueAfter` accepts a pass that writes nothing and ends in one
  `RequeueAfter` as settled, for a controller that waits on a clock.
- `SettleTimeout` bounds how long each pass waits for the fixture's caches to
  catch up with the cluster (default 2s).
- An operation can draw values with `t.IntRange` and `t.Bool`, and call
  `f.FailNext` to make the next matching client call fail.
- `Invariants` adds checks of your own. The three built-in checks are not
  exported: they drive the pass Check built, so they work only inside Check.
  Tune them with `MaxReconcilesToConverge` and `AllowRequeueAfter`.
