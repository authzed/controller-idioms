package idiomtest

import (
	"context"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"

	clientfake "github.com/authzed/controller-idioms/client/fake"
	"github.com/authzed/controller-idioms/events"
	"github.com/authzed/controller-idioms/informers"
	"github.com/authzed/controller-idioms/queue"
	queuefake "github.com/authzed/controller-idioms/queue/fake"
	"github.com/authzed/controller-idioms/state"
	"github.com/authzed/controller-idioms/viz"
)

// pipelineName is the fixed viz pipeline name every Fixture records its
// Run/RunFor calls under. One Fixture drives one logical reconcile scenario
// (see the Fixture doc comment), so there is never more than one pipeline
// per Recorder here.
const pipelineName = "test"

// syncTimeout bounds how long Cache waits for an informer's initial sync
// before failing the test.
const syncTimeout = 5 * time.Second

// Fixture is the fake-client-plus-informers-plus-queue block every idiom
// package's tests build by hand, assembled once. Construct one with New per
// logical reconcile scenario: it owns a single fake dynamic client, an
// informers.Set and Cluster over it, a fake queue.Interface, and a
// viz.Recorder, all wired together through Context.
//
// Queue call counts (see Queue) and recorded pipeline steps (see Trace)
// accumulate across every Run/RunFor call made on one Fixture -- they are
// never reset between calls. The Run family's Require* helpers count only
// the queue calls of the Run they check. A test
// that exercises more than one logical scenario should construct a fresh
// Fixture with New for each one rather than reuse one across scenarios;
// construction is cheap.
type Fixture struct {
	t testing.TB

	client  dynamic.Interface
	cluster *informers.Cluster
	set     *informers.Set
	queue   *queuefake.FakeInterface

	recorder *viz.Recorder
	events   *record.FakeRecorder
	ctx      context.Context

	// caches records one handle per Cache (or NewResource-built Cache) this
	// Fixture has constructed, in construction order -- see Caches.
	caches []CacheHandle

	// closeOnce guards closers so Close is idempotent whether it is called
	// directly (see Close) or only via the t.Cleanup backstop New
	// registers -- never both.
	closeOnce sync.Once
	// closers holds one Cache.Close func per Cache (or NewResource-built
	// Cache) this Fixture has constructed, in construction order -- see
	// Cache and Close.
	closers []func()
}

// config accumulates the effect of New's Option arguments.
type config struct {
	scheme    *runtime.Scheme
	objects   []runtime.Object
	listKinds map[schema.GroupVersionResource]string
}

// Option configures a Fixture at construction time.
type Option func(*config)

// WithScheme overrides the default scheme (corev1 and appsv1 registered)
// used to build the fake dynamic client.
func WithScheme(scheme *runtime.Scheme) Option {
	return func(c *config) { c.scheme = scheme }
}

// WithObjects seeds the fake dynamic client with objects, as if they
// already existed in the cluster before the scenario begins.
func WithObjects(objects ...runtime.Object) Option {
	return func(c *config) { c.objects = append(c.objects, objects...) }
}

// WithListKinds supplies GroupVersionResource-to-ListKind mappings the fake
// client's scheme-based auto-detection can't derive on its own -- see
// clientfake.NewFakeDynamicClientWithCustomListKinds.
func WithListKinds(gvrToListKind map[schema.GroupVersionResource]string) Option {
	return func(c *config) { c.listKinds = gvrToListKind }
}

// defaultScheme returns a scheme with corev1 and appsv1 registered, the
// default New uses when WithScheme is not passed.
func defaultScheme(t testing.TB) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("idiomtest: registering corev1 with scheme: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("idiomtest: registering appsv1 with scheme: %v", err)
	}
	return scheme
}

// New builds a Fixture: a fake dynamic client (seeded via WithObjects), an
// informers.Set and Cluster over it, a fake queue.Interface, and a
// viz.Recorder -- all wired into Context. See the Fixture doc comment for
// the one-fixture-per-scenario contract this establishes.
func New(t testing.TB, opts ...Option) *Fixture {
	t.Helper()

	cfg := &config{}
	for _, opt := range opts {
		opt(cfg)
	}

	scheme := cfg.scheme
	if scheme == nil {
		scheme = defaultScheme(t)
	}

	var client dynamic.Interface
	if cfg.listKinds != nil {
		client = clientfake.NewFakeDynamicClientWithCustomListKinds(scheme, cfg.listKinds, cfg.objects...)
	} else {
		client = clientfake.NewFakeDynamicClient(scheme, cfg.objects...)
	}

	cluster := informers.NewCluster(client)
	set := informers.NewSet()
	q := &queuefake.FakeInterface{}
	recorder := viz.NewRecorder()
	emitted := record.NewFakeRecorder(eventBuffer)

	ctx := t.Context()
	ctx = queue.NewQueueOperationsCtx().WithValue(ctx, q)
	ctx = events.WithRecorder(ctx, emitted, nil)
	ctx = state.WithAmbientMiddleware(ctx, recorder.Middleware(pipelineName))

	f := &Fixture{
		t:        t,
		client:   client,
		cluster:  cluster,
		set:      set,
		queue:    q,
		recorder: recorder,
		events:   emitted,
		ctx:      ctx,
	}
	t.Cleanup(f.Close)
	return f
}

// Client returns the fake dynamic client this Fixture wraps.
func (f *Fixture) Client() dynamic.Interface { return f.client }

// Set returns this Fixture's informers.Set. Every Cache and NewResource
// call watches through this Set, so calls that share a (gvr, namespace,
// selector, resync, K) tuple share one underlying informer -- see
// informers.Set.Watch.
func (f *Fixture) Set() *informers.Set { return f.set }

// Cluster returns this Fixture's informers.Cluster, wrapping Client.
func (f *Fixture) Cluster() *informers.Cluster { return f.cluster }

// Queue returns the fake queue.Interface wired into Context, for asserting
// call counts directly. Prefer Result's Require* helpers where they apply;
// reach for Queue for anything they don't cover.
func (f *Fixture) Queue() *queuefake.FakeInterface { return f.queue }

// eventBuffer is how many events a Fixture holds before emitting blocks
// (record.FakeRecorder sends on a channel). A model check runs many passes
// on one Fixture without draining it, hence the headroom.
const eventBuffer = 4096

// Recorder returns the fake event recorder wired into Context (see the
// events package). Steps emit through it; read what they emitted from its
// Events channel. Code that takes an EventRecorder directly can share it.
func (f *Fixture) Recorder() *record.FakeRecorder { return f.events }

// Context returns this Fixture's context: a fake queue.Interface wired in
// via queue.NewQueueOperationsCtx, a fake event recorder (see Recorder)
// wired in via events.WithRecorder, and this Fixture's viz.Recorder
// registered as ambient middleware so Run and RunFor record every
// dispatched step. Pass it directly to code under test that needs a
// context of its own; Run and RunFor already build on it. It derives from
// t.Context(), so it is cancelled when the test ends, before t.Cleanup
// functions run: a pass started from a Cleanup sees it cancelled.
func (f *Fixture) Context() context.Context { return f.ctx }

// Close closes every Cache (or NewResource-built Cache) this Fixture has
// constructed, in construction order, then every watch still open on Set,
// such as one the code under test opened itself. It is idempotent -- safe to call
// directly and still leave registered as a t.Cleanup backstop, or to call
// more than once -- because New already registers it via t.Cleanup; most
// callers never need to call it themselves.
//
// Call Close explicitly when one test builds many Fixtures, such as one per
// iteration of a property test: otherwise every Fixture's Caches wait for
// the outer *testing.T's Cleanup, so their informers -- and the goroutines
// backing them -- pile up for the whole test rather than being released as
// each Fixture is done.
func (f *Fixture) Close() {
	f.closeOnce.Do(func() {
		for _, closeCache := range f.closers {
			closeCache()
		}
		f.set.Close()
	})
}
