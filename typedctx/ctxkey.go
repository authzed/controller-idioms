package typedctx

import "context"

// AsCtxKey adapts a typedctx key to the ctxkey-shaped read/write interfaces
// (MustValue + Set) used by this module's state-step APIs, so existing
// typedctx-based controllers can call them without migrating keys.
func AsCtxKey[V any](k interface {
	SettableContext[V]
	MustValueContext[V]
},
) CtxKeyAdapter[V] {
	return CtxKeyAdapter[V]{key: k}
}

// CtxKeyAdapter adapts a typedctx key (WithValue/MustValue) to the
// ctxkey-shaped (Set/MustValue) interfaces expected by APIs such as
// resource.Fetch and component.Managed.Load. Construct one with AsCtxKey.
type CtxKeyAdapter[V any] struct {
	key interface {
		SettableContext[V]
		MustValueContext[V]
	}
}

// MustValue retrieves the value from the context, delegating to the
// underlying typedctx key's MustValue.
func (a CtxKeyAdapter[V]) MustValue(ctx context.Context) V {
	return a.key.MustValue(ctx)
}

// Set adds a value to the context, delegating to the underlying typedctx
// key's WithValue.
func (a CtxKeyAdapter[V]) Set(ctx context.Context, val V) context.Context {
	return a.key.WithValue(ctx, val)
}
