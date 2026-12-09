package state

import (
	"context"
	"reflect"
	"regexp"
	"runtime"
	"strings"

	"github.com/authzed/ctxkey"
)

// Every step the package's constructors build is a state in its own
// right. It is named after the function it was built from, and it applies the
// ambient middleware around itself wherever it sits in the pipeline, so
// middleware reaches nested steps without the caller dispatching them.

// bracketOffer marks a context in which a bracket was opened for exactly the
// step about to run. That step enters the existing bracket instead of opening
// a second one, so Dispatch(Do(f)) and Named("x", Do(f)) are each one state.
// A name in the offer replaces the one the step would give itself.
type bracketOffer struct {
	open bool
	name string
}

var freshBracketKey = ctxkey.NewWithDefault(bracketOffer{})

func markFresh(ctx context.Context) context.Context {
	return freshBracketKey.Set(ctx, bracketOffer{open: true})
}

func clearFresh(ctx context.Context) context.Context {
	if freshBracketKey.Value(ctx).open {
		return freshBracketKey.Set(ctx, bracketOffer{})
	}
	return ctx
}

// clearing returns next so it runs with the fresh mark cleared: the mark is
// for the step a bracket was opened for, never for what follows it.
func clearing(next Step) Step {
	if next == nil {
		return nil
	}
	return StepFunc(func(ctx context.Context) Step { return next.Run(clearFresh(ctx)) })
}

// asState makes body a state called name. Entered through a fresh bracket, it
// takes that bracket; otherwise it opens its own with the ambient middleware.
// An unnamed state opens no bracket: it is transparent, and its steps belong
// to the enclosing state. With markChild, the bracket is offered to body's
// first step, so a name given by Named replaces the one that step would
// synthesize.
func asState(name string, markChild bool, body NewStep) NewStep {
	return func(next Step) Step {
		return StepFunc(func(ctx context.Context) Step {
			offer := freshBracketKey.Value(ctx)
			ctx = clearFresh(ctx)
			name := name
			if offer.name != "" {
				name = offer.name
			}
			if name == "" {
				return body(next).Run(ctx)
			}
			step := named(name, markChild, body)
			if !offer.open {
				step = AmbientMiddleware(ctx).Wrap(step)
			}
			return step(next).Run(ctx)
		})
	}
}

// named records name for StepName and in the enclosing capture slot, then
// runs body.
func named(name string, markChild bool, body NewStep) NewStep {
	return func(next Step) Step {
		return StepFunc(func(ctx context.Context) Step {
			ctx = stepNameKey.Set(ctx, name)
			// First writer wins, so an outer name is recorded over any nested
			// ones, and concurrent branches do not race.
			if slot, ok := stepNameCaptureKey.Value(ctx); ok && slot != nil {
				slot.CompareAndSwap(nil, &name)
			}
			if markChild {
				return body(clearing(next)).Run(freshBracketKey.Set(ctx, bracketOffer{open: true, name: name}))
			}
			return body(next).Run(ctx)
		})
	}
}

var statePkg = reflect.TypeFor[bracketOffer]().PkgPath()

var closureSuffix = regexp.MustCompile(`^(func\d+|\d+|gowrap\d+)$`)

// funcName synthesizes a state name from the function fn: its declared name,
// or for a closure the name of the function it was declared in. Closures with
// no enclosing function (package-level literals) have no name and yield "".
func funcName(fn any) string {
	v := reflect.ValueOf(fn)
	if v.Kind() != reflect.Func || v.IsNil() {
		return ""
	}
	f := runtime.FuncForPC(v.Pointer())
	if f == nil {
		return ""
	}
	full := f.Name()
	// The package's own functions (Continue, WithoutAmbientMiddleware) are
	// plumbing, not states.
	if strings.HasPrefix(full, statePkg+".") {
		return ""
	}
	// Drop the import path, then the package name.
	if i := strings.LastIndex(full, "/"); i >= 0 {
		full = full[i+1:]
	}
	if i := strings.Index(full, "."); i >= 0 {
		full = full[i+1:]
	}
	full = strings.ReplaceAll(full, "[...]", "")
	full = strings.TrimSuffix(full, "-fm")
	parts := strings.Split(full, ".")
	for len(parts) > 0 && closureSuffix.MatchString(parts[len(parts)-1]) {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 || parts[0] == "init" || parts[0] == "glob" {
		return ""
	}
	// A method is named without its receiver: steps are methods on the
	// value holding their dependencies, which names nothing about the step.
	return parts[len(parts)-1]
}

// questionName names a choice after the function that makes it.
func questionName(fn any) string {
	if name := funcName(fn); name != "" {
		return name + "?"
	}
	return ""
}
