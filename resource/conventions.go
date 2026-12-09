package resource

import (
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Conventions is the single source of truth for how a controller marks the
// objects it manages: which field manager it writes as, which label marks
// an object as visible to the controller's filtered watches, and how
// per-owner ownership annotations are named and applied.
//
// A Conventions value is typically constructed once per controller and
// shared by every Resource it creates, so that every object the controller
// touches is labelled and annotated the same way.
type Conventions struct {
	// FieldManager is the manager used for controller-scoped writes
	// (visibility labels, generated objects).
	FieldManager string
	// ManagedLabel is the label KEY marking objects as visible to the
	// controller's filtered informers. Its value is ManagedLabelValue.
	ManagedLabel string
	// ManagedLabelValue is the value paired with ManagedLabel. It defaults
	// to "true" when empty (see ManagedLabels).
	ManagedLabelValue string
	// OwnerAnnotationPrefix prefixes per-owner ownership annotations
	// (prefix + ownerName, value "owned" — matching adopt.Owned). Each
	// owner gets its own annotation key so that server-side apply can
	// reconcile one owner's ownership independently of any others.
	OwnerAnnotationPrefix string
	// OwnerLabelKey, when set, names a label whose value is the name of an
	// owner in the object's own namespace. OwnerKeys returns that owner in
	// addition to any annotation-derived owners.
	OwnerLabelKey string
	// OwnerNamespaceLabel, when set, names a label whose value is the
	// namespace of an object's owners, for objects that live in another
	// namespace or another cluster than their owner. When an object carries
	// it, OwnerKeys places every owner it finds in that namespace instead of
	// the object's own; without it on an object, owners stay in the
	// object's namespace. Write it with OwnerLabels.
	OwnerNamespaceLabel string
	// OwnerScopeLabel, when set, restricts ownership to objects carrying
	// this label key (any value): OwnerKeys returns nothing for objects
	// without it, and ManagedLabels additionally includes it with the value
	// "true". It lets several Resources share one cache while each indexes
	// only its own role's objects.
	OwnerScopeLabel string
	// OwnerFieldManagerPrefix, when set, replaces FieldManager + "-owner-"
	// as the prefix of OwnerFieldManager.
	OwnerFieldManagerPrefix string
}

// ManagedLabels returns the single-entry label map that marks an object as
// managed by the controller: ManagedLabel mapped to ManagedLabelValue, or
// "true" when ManagedLabelValue is empty. When OwnerScopeLabel is set, it is
// included with the value "true".
func (c Conventions) ManagedLabels() map[string]string {
	value := c.ManagedLabelValue
	if value == "" {
		value = "true"
	}
	labels := map[string]string{c.ManagedLabel: value}
	if c.OwnerScopeLabel != "" {
		labels[c.OwnerScopeLabel] = "true"
	}
	return labels
}

// OwnerLabels returns the labels a generated object owned by owner carries:
// ManagedLabels, plus OwnerLabelKey mapped to owner's name and
// OwnerNamespaceLabel mapped to owner's namespace, for whichever of those
// are set. OwnerKeys reads back exactly the owner these name.
func (c Conventions) OwnerLabels(owner types.NamespacedName) map[string]string {
	labels := c.ManagedLabels()
	if c.OwnerLabelKey != "" {
		labels[c.OwnerLabelKey] = owner.Name
	}
	if c.OwnerNamespaceLabel != "" {
		labels[c.OwnerNamespaceLabel] = owner.Namespace
	}
	return labels
}

// OwnerAnnotationKey returns the per-owner ownership annotation key for
// owner: OwnerAnnotationPrefix concatenated with owner.Name.
func (c Conventions) OwnerAnnotationKey(owner types.NamespacedName) string {
	return c.OwnerAnnotationPrefix + owner.Name
}

// OwnerFieldManager returns the field manager used when writing the
// per-owner ownership annotation for owner, unique to that owner so that
// server-side apply reconciles each owner's annotation independently of
// any others: OwnerFieldManagerPrefix (default FieldManager + "-owner-")
// + owner.Namespace + "-" + owner.Name.
func (c Conventions) OwnerFieldManager(owner types.NamespacedName) string {
	prefix := c.OwnerFieldManagerPrefix
	if prefix == "" {
		prefix = c.FieldManager + "-owner-"
	}
	return prefix + owner.Namespace + "-" + owner.Name
}

// OwnerKeys returns the namespace/name keys (types.NamespacedName.String)
// of the owners annotated on obj: one key per annotation whose key carries
// OwnerAnnotationPrefix, with the prefix trimmed off to recover the
// owner's name and obj's own namespace supplied as the owner's namespace
// (or, when obj carries OwnerNamespaceLabel, that label's value).
// When OwnerScopeLabel is set, objects lacking that label key have no
// owners. When OwnerLabelKey is set and obj carries that label, the owner it
// names (in obj's namespace) is returned too. Keys are deduplicated.
// It is the single implementation of that scan; (*Resource).OwnerIndex's
// index function is a thin wrapper around it.
func (c Conventions) OwnerKeys(obj metav1.Object) []string {
	if c.OwnerScopeLabel != "" {
		if _, ok := obj.GetLabels()[c.OwnerScopeLabel]; !ok {
			return nil
		}
	}
	ownerNamespace := obj.GetNamespace()
	if c.OwnerNamespaceLabel != "" {
		if ns, ok := obj.GetLabels()[c.OwnerNamespaceLabel]; ok {
			ownerNamespace = ns
		}
	}
	var owners []string
	for key := range obj.GetAnnotations() {
		// With no prefix, no annotation names an owner.
		if c.OwnerAnnotationPrefix == "" || !strings.HasPrefix(key, c.OwnerAnnotationPrefix) {
			continue
		}
		ownerName := strings.TrimPrefix(key, c.OwnerAnnotationPrefix)
		nn := types.NamespacedName{Namespace: ownerNamespace, Name: ownerName}
		owners = append(owners, nn.String())
	}
	if c.OwnerLabelKey != "" {
		if name, ok := obj.GetLabels()[c.OwnerLabelKey]; ok {
			nn := types.NamespacedName{Namespace: ownerNamespace, Name: name}
			if key := nn.String(); !slices.Contains(owners, key) {
				owners = append(owners, key)
			}
		}
	}
	return owners
}
