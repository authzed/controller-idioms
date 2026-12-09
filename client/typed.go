package client

import (
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/dynamic"

	"github.com/authzed/controller-idioms/typed"
)

// Typed reads and writes one resource through a dynamic client and returns
// what the API server sent as K, a pointer to the resource's Go type. It is
// for live calls; reads that can be served from a cache should use an
// informers.Cache.
//
// An empty namespace makes a call cluster-wide (List) or cluster-scoped
// (the rest).
type Typed[K runtime.Object] struct {
	client dynamic.Interface
	gvr    schema.GroupVersionResource
}

// For returns a Typed client for gvr, whose objects are K.
func For[K runtime.Object](c dynamic.Interface, gvr schema.GroupVersionResource) Typed[K] {
	return Typed[K]{client: c, gvr: gvr}
}

func (t Typed[K]) resource(namespace string) dynamic.ResourceInterface {
	if namespace == "" {
		return t.client.Resource(t.gvr)
	}
	return t.client.Resource(t.gvr).Namespace(namespace)
}

// Get reads namespace/name.
func (t Typed[K]) Get(ctx context.Context, namespace, name string, opts metav1.GetOptions, subresources ...string) (K, error) {
	u, err := t.resource(namespace).Get(ctx, name, opts, subresources...)
	if err != nil {
		var zero K
		return zero, err
	}
	return Decode[K](u)
}

// List reads the objects in namespace, or in every namespace if it is empty.
func (t Typed[K]) List(ctx context.Context, namespace string, opts metav1.ListOptions) ([]K, error) {
	list, err := t.resource(namespace).List(ctx, opts)
	if err != nil {
		return nil, err
	}
	out := make([]K, 0, len(list.Items))
	for i := range list.Items {
		k, err := Decode[K](&list.Items[i])
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// Patch patches namespace/name with data, a patch of type pt.
func (t Typed[K]) Patch(ctx context.Context, namespace, name string, pt types.PatchType, data []byte, opts metav1.PatchOptions, subresources ...string) (K, error) {
	u, err := t.resource(namespace).Patch(ctx, name, pt, data, opts, subresources...)
	if err != nil {
		var zero K
		return zero, err
	}
	return Decode[K](u)
}

// Apply server-side applies cfg to namespace/name. cfg is sent as its JSON,
// as the API server reads it, so it is typically an apply configuration.
// (The unstructured converter is not used: a field that converts itself,
// such as Karpenter's NillableDuration, can convert to something other than
// its JSON.) Pass "status" as a subresource to apply status.
func (t Typed[K]) Apply(ctx context.Context, namespace, name string, cfg any, opts metav1.ApplyOptions, subresources ...string) (K, error) {
	var zero K
	data, err := json.Marshal(cfg)
	if err != nil {
		return zero, fmt.Errorf("client: marshalling apply configuration for %s/%s: %w", namespace, name, err)
	}
	obj := map[string]any{}
	// utiljson keeps integers int64, as the API machinery expects.
	if err := utiljson.Unmarshal(data, &obj); err != nil {
		return zero, fmt.Errorf("client: reading apply configuration for %s/%s: %w", namespace, name, err)
	}
	u, err := t.resource(namespace).Apply(ctx, name, &unstructured.Unstructured{Object: obj}, opts, subresources...)
	if err != nil {
		return zero, err
	}
	return Decode[K](u)
}

// Decode returns u as K. It decodes with typed.UnstructuredObjToTypedObj, as
// informer caches and listers do, so a live read and a cached read of the
// same object give the same K.
func Decode[K runtime.Object](u *unstructured.Unstructured) (K, error) {
	k, err := typed.UnstructuredObjToTypedObj[K](u)
	if err != nil {
		return k, fmt.Errorf("client: decoding %s as %T: %w", u.GetName(), k, err)
	}
	return k, nil
}
