// Package client makes live calls to the API server through a dynamic client
// and gives back your Go type, instead of a *unstructured.Unstructured you
// have to convert. It also holds a helper to lift client-side rate limits.
//
// Example reads a Secret with For[*corev1.Secret] and uses its Data
// directly; ExampleTyped_List and ExampleTyped_Apply show the other calls.
//
// # Typed calls
//
// For wraps a dynamic.Interface and a GroupVersionResource in a Typed[K],
// whose Get, List, Patch and Apply return K (or []K). A read through an
// informers.Cache avoids the API server; Typed is for the reads and writes
// that must go to it.
//
// Apply sends its configuration as the JSON it marshals to, not through the
// unstructured converter, so a field with its own marshalling (such as a
// duration type that serializes as a string) reaches the server intact.
//
// Decode does the conversion on its own, for an *unstructured.Unstructured
// you already hold. Reads decode the way informer caches do, so a live read
// and a cached read of the same object agree.
//
// # Rate limits
//
// DisableClientSideRateLimiting raises a rest.Config's Burst and turns off
// its QPS limit, for controllers that rely on API priority and fairness.
package client
