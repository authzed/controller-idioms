package patches

import "encoding/json"

// Patch targets generated objects by Kind ("*" matches all) and carries an
// inlined strategic-merge-style fragment or a single JSON6902 operation (see
// Apply for how the two are distinguished). A CRD that already has a patch
// type of the same JSON shape can alias this one (see the package doc).
type Patch struct {
	// Kind targets an object by its Kubernetes Kind name. The wildcard "*"
	// matches every kind.
	// +optional
	Kind string `json:"kind,omitempty"`

	// Patch is an inlined representation of a strategic merge patch (one
	// that just specifies the structure and fields to be modified) or a
	// single explicit JSON6902 patch operation. Which of the two it is gets
	// determined automatically when the patch is applied.
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Type=object
	Patch json.RawMessage `json:"patch"`
}

// DeepCopyInto copies the receiver into out. Both must be non-nil.
//
// Hand-written rather than generated: this package intentionally has no
// code-generation step, since it is meant to be embedded directly into CRD
// types defined by consumers (who run their own deepcopy-gen/controller-gen
// passes and would otherwise need to special-case an external type here).
func (p *Patch) DeepCopyInto(out *Patch) {
	*out = *p
	if p.Patch != nil {
		in, out := &p.Patch, &out.Patch
		*out = make(json.RawMessage, len(*in))
		copy(*out, *in)
	}
}

// DeepCopy returns a deep copy of the receiver, or nil if the receiver is
// nil. See the DeepCopyInto doc comment for why this is hand-written.
func (p *Patch) DeepCopy() *Patch {
	if p == nil {
		return nil
	}
	out := new(Patch)
	p.DeepCopyInto(out)
	return out
}
