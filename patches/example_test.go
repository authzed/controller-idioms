package patches_test

import (
	"context"
	"fmt"

	applyappsv1 "k8s.io/client-go/applyconfigurations/apps/v1"

	"github.com/authzed/controller-idioms/patches"
)

// generatedDeployment is what a controller builds on its own: three replicas.
func generatedDeployment() *applyappsv1.DeploymentApplyConfiguration {
	return applyappsv1.Deployment("web", "default").
		WithSpec(applyappsv1.DeploymentSpec().WithReplicas(3))
}

// A user's patch changes one field of a Deployment the controller generates,
// without forking the controller.
func Example() {
	userPatches := []patches.Patch{
		{Kind: "Deployment", Patch: []byte(`{"spec":{"replicas":5}}`)},
	}

	generated := generatedDeployment()
	fmt.Println("replicas before:", *generated.Spec.Replicas)

	patched := applyappsv1.Deployment("", "")
	if _, _, err := patches.Apply(generated, patched, userPatches, nil); err != nil {
		panic(err)
	}
	fmt.Println("replicas after:", *patched.Spec.Replicas)

	// Output:
	// replicas before: 3
	// replicas after: 5
}

// A patch with an "op" is a JSON 6902 operation. Patches for other kinds are
// left alone, and Apply reports how many it applied.
func ExampleApply_jsonPatch() {
	userPatches := []patches.Patch{
		{Kind: "Deployment", Patch: []byte(`{"op":"replace","path":"/spec/replicas","value":2}`)},
		{Kind: "Service", Patch: []byte(`{"op":"replace","path":"/spec/replicas","value":9}`)},
	}

	patched := applyappsv1.Deployment("", "")
	applied, changed, err := patches.Apply(generatedDeployment(), patched, userPatches, nil)
	if err != nil {
		panic(err)
	}

	fmt.Println("applied:", applied, "changed:", changed)
	fmt.Println("replicas:", *patched.Spec.Replicas)

	// Output:
	// applied: 1 changed: true
	// replicas: 2
}

// Build wraps a build function so every object it builds gets the patches.
// The patches come from a callback, typically a field on the owner resource,
// so removing a patch from the owner removes it from the next build.
func ExampleBuild() {
	userPatches := []patches.Patch{
		{Kind: "*", Patch: []byte(`{"metadata":{"labels":{"team":"payments"}}}`)},
		{Kind: "Deployment", Patch: []byte(`{"spec":{"replicas":5}}`)},
	}

	build := patches.Build(
		func(context.Context) (*applyappsv1.DeploymentApplyConfiguration, error) {
			return generatedDeployment(), nil
		},
		func(context.Context) []patches.Patch { return userPatches },
		nil,
	)

	deployment, err := build(context.Background())
	if err != nil {
		panic(err)
	}
	fmt.Println("replicas:", *deployment.Spec.Replicas)
	fmt.Println("team:", deployment.Labels["team"])

	// Output:
	// replicas: 5
	// team: payments
}
