//go:build dsk

package dsk

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/watch"
)

// sortSink is an eventSink that only carries a watch identity.
type sortSink WatchID

func (sortSink) deliver(watch.Event)            {}
func (sortSink) registration() (watchKey, bool) { return watchKey{}, false }
func (s sortSink) watchID() WatchID             { return WatchID(s) }

// sortEvent builds an event on its own watch.
func sortEvent(id uint64, rv string) PendingEvent {
	return sortEventOn(WatchID(1000+id), id, rv)
}

// sortEventOn builds an event on watch w.
func sortEventOn(w WatchID, id uint64, rv string) PendingEvent {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "x"},
	}}
	if rv != "" {
		u.SetResourceVersion(rv)
	}
	return PendingEvent{Event: watch.Event{Type: watch.Added, Object: u}, dest: sortSink(w), id: id}
}

func TestSortPendingEvents(t *testing.T) {
	tests := []struct {
		name string
		in   []PendingEvent
		want []uint64 // arrival ids in expected order
	}{
		{
			name: "arrival order differs from numeric order",
			in:   []PendingEvent{sortEvent(1, "30"), sortEvent(2, "5"), sortEvent(3, "20")},
			want: []uint64{2, 3, 1},
		},
		{
			name: "numeric compares as numbers, not strings",
			in:   []PendingEvent{sortEvent(1, "100"), sortEvent(2, "9")},
			want: []uint64{2, 1},
		},
		{
			name: "numeric before non-numeric and empty",
			in:   []PendingEvent{sortEvent(1, "abc"), sortEvent(2, ""), sortEvent(3, "7")},
			want: []uint64{3, 1, 2},
		},
		{
			name: "non-numeric and empty keep arrival order",
			in:   []PendingEvent{sortEvent(4, ""), sortEvent(2, "x"), sortEvent(3, ""), sortEvent(1, "y"), sortEvent(5, "2")},
			want: []uint64{5, 1, 2, 3, 4},
		},
		{
			name: "equal RVs ordered by arrival",
			in:   []PendingEvent{sortEvent(3, "10"), sortEvent(1, "10"), sortEvent(2, "4"), sortEvent(4, "10")},
			want: []uint64{2, 1, 3, 4},
		},
		{
			// create a (rv 1), create b (rv 2), delete a (rv 1, a's last RV).
			name: "one watch keeps arrival order when a delete carries an older RV",
			in:   []PendingEvent{sortEventOn(1, 1, "1"), sortEventOn(1, 2, "2"), sortEventOn(1, 3, "1")},
			want: []uint64{1, 2, 3},
		},
		{
			// Watch 1: create a (1), create b (2), delete a (1, keyed 2).
			// Watch 2: create c (3). The delete keys at 2, before c.
			name: "across watches a delete sorts by its watch's previous key",
			in: []PendingEvent{
				sortEventOn(2, 4, "3"),
				sortEventOn(1, 1, "1"), sortEventOn(1, 2, "2"), sortEventOn(1, 3, "1"),
			},
			want: []uint64{1, 2, 3, 4},
		},
		{
			name: "a non-numeric RV sends the rest of its watch after keyed events",
			in: []PendingEvent{
				sortEventOn(1, 1, "5"), sortEventOn(1, 2, "x"), sortEventOn(1, 3, "3"),
				sortEventOn(2, 4, "4"),
			},
			want: []uint64{4, 1, 2, 3},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := slices.Clone(tc.in)
			sortPendingEvents(got)
			ids := make([]uint64, len(got))
			for i, p := range got {
				ids[i] = p.id
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("want arrival ids %v, got %v", tc.want, ids)
			}
		})
	}
}
