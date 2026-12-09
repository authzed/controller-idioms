package events

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"

	"github.com/authzed/ctxkey"

	"github.com/authzed/controller-idioms/state"
)

type sink struct {
	recorder record.EventRecorder
	object   runtime.Object
}

var sinkKey = ctxkey.New[sink]()

// WithRecorder returns ctx carrying recorder, with object as the object
// events are about.
func WithRecorder(ctx context.Context, recorder record.EventRecorder, object runtime.Object) context.Context {
	return sinkKey.Set(ctx, sink{recorder: recorder, object: object})
}

// On returns ctx with events about object instead, for an event about some
// other object than the one reconciled.
func On(ctx context.Context, object runtime.Object) context.Context {
	s := mustSink(ctx)
	s.object = object
	return sinkKey.Set(ctx, s)
}

func mustSink(ctx context.Context) sink {
	s, ok := sinkKey.Value(ctx)
	if !ok || s.recorder == nil {
		panic("events: no recorder in context; set one with events.WithRecorder")
	}
	return s
}

// Normalf emits a Normal event about the context's object.
func Normalf(ctx context.Context, reason, messageFmt string, args ...any) {
	emit(ctx, corev1.EventTypeNormal, reason, messageFmt, args)
}

// Warningf emits a Warning event about the context's object.
func Warningf(ctx context.Context, reason, messageFmt string, args ...any) {
	emit(ctx, corev1.EventTypeWarning, reason, messageFmt, args)
}

func emit(ctx context.Context, eventType, reason, messageFmt string, args []any) {
	s := mustSink(ctx)
	if len(args) == 0 {
		s.recorder.Event(s.object, eventType, reason, messageFmt)
		return
	}
	s.recorder.Eventf(s.object, eventType, reason, messageFmt, args...)
}

// Normal is a step that emits a Normal event and continues, named after
// reason.
func Normal(reason, messageFmt string, args ...any) state.NewStep {
	return step(corev1.EventTypeNormal, reason, messageFmt, args)
}

// Warning is a step that emits a Warning event and continues, named after
// reason.
func Warning(reason, messageFmt string, args ...any) state.NewStep {
	return step(corev1.EventTypeWarning, reason, messageFmt, args)
}

func step(eventType, reason, messageFmt string, args []any) state.NewStep {
	return state.Named(reason, state.Do(func(ctx context.Context) context.Context {
		emit(ctx, eventType, reason, messageFmt, args)
		return ctx
	}))
}
