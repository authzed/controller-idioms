// Package widget is a stand-in custom resource for examples and tests.
//
// A Widget is what a CRD's generated Go types give a controller, written out
// by hand so that examples need no code generation: a spec, a status with
// conditions, deep copies, and a scheme registration.
package widget

import (
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GVR is the resource Widgets are served as.
var GVR = schema.GroupVersionResource{Group: "example.authzed.com", Version: "v1", Resource: "widgets"}

// GVK is the kind of a Widget.
var GVK = GVR.GroupVersion().WithKind("Widget")

// Widget is the object an example controller reconciles.
type Widget struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   Spec   `json:"spec,omitempty"`
	Status Status `json:"status,omitempty"`
}

type Spec struct {
	Replicas int32 `json:"replicas,omitempty"`
}

type Status struct {
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// WidgetList is the list type a client or informer needs for Widgets. The
// scheme takes its kind from the type name, so it must be WidgetList.
type WidgetList struct { //nolint:revive // the kind must be WidgetList
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Widget `json:"items"`
}

// New returns a Widget with its TypeMeta set, as one read from the API server has.
func New(name string) *Widget {
	return &Widget{
		TypeMeta:   metav1.TypeMeta{APIVersion: GVR.GroupVersion().String(), Kind: "Widget"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}
}

// AddToScheme registers Widget and WidgetList with s.
func AddToScheme(s *runtime.Scheme) error {
	s.AddKnownTypes(GVR.GroupVersion(), &Widget{}, &WidgetList{})
	metav1.AddToGroupVersion(s, GVR.GroupVersion())
	return nil
}

// GetStatusConditions, FindStatusCondition, SetStatusCondition and
// RemoveStatusCondition are the condition accessors status.Set and
// status.Remove need.
func (w *Widget) GetStatusConditions() *[]metav1.Condition { return &w.Status.Conditions }

func (w *Widget) FindStatusCondition(conditionType string) *metav1.Condition {
	return meta.FindStatusCondition(w.Status.Conditions, conditionType)
}

func (w *Widget) SetStatusCondition(c metav1.Condition) {
	meta.SetStatusCondition(&w.Status.Conditions, c)
}

func (w *Widget) RemoveStatusCondition(conditionType string) {
	meta.RemoveStatusCondition(&w.Status.Conditions, conditionType)
}

// DeepCopyInto and DeepCopyObject are what deepcopy-gen would write.
func (w *Widget) DeepCopyInto(out *Widget) {
	*out = *w
	w.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Status.Conditions = slices.Clone(w.Status.Conditions)
}

func (w *Widget) DeepCopyObject() runtime.Object {
	out := new(Widget)
	w.DeepCopyInto(out)
	return out
}

func (l *WidgetList) DeepCopyInto(out *WidgetList) {
	*out = *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]Widget, len(l.Items))
	for i := range l.Items {
		l.Items[i].DeepCopyInto(&out.Items[i])
	}
}

func (l *WidgetList) DeepCopyObject() runtime.Object {
	out := new(WidgetList)
	l.DeepCopyInto(out)
	return out
}
