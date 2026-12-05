package install

import (
	"context"
	"fmt"
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/markers"
)

// ComponentClasses lists the object classes the installed components declare.
// The install window whitelists classes an installed extension contributes
// (C-15), so the judgment has to read the same declarations the installer read
// rather than a list a caller assembled by hand.
func ComponentClasses(ctx context.Context, client dynamic.Interface, artifacts extension.ArtifactSource) ([]schema.GroupKind, error) {
	if client == nil || artifacts == nil {
		return nil, nil
	}
	plural, ok := api.ResourceName("SystemComponent")
	if !ok {
		return nil, fmt.Errorf("no resource name for SystemComponent")
	}
	list, err := client.Resource(schema.GroupVersionResource{
		Group: api.Group, Version: "v1beta1", Resource: plural,
	}).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list system components: %w", err)
	}
	classes := make([]schema.GroupKind, 0, len(list.Items))
	for index := range list.Items {
		component := &list.Items[index]
		attribution, err := markers.AttributionOf(component.GetLabels())
		if err != nil || attribution == markers.AttributionUnmanaged {
			continue
		}
		reference, found, err := unstructured.NestedString(component.Object, "spec", "package", "reference")
		if err != nil || !found || reference == "" {
			// An adopted component installs no package and contributes no class.
			continue
		}
		content, err := artifacts.Fetch(ctx, reference)
		if err != nil {
			return nil, fmt.Errorf("read the package of component %s: %w", component.GetName(), err)
		}
		artifact, err := extension.Read(content)
		if err != nil {
			return nil, fmt.Errorf("read the declaration of component %s: %w", component.GetName(), err)
		}
		loaded, err := artifact.Declaration.Load()
		if err != nil {
			return nil, fmt.Errorf("load the declaration of component %s: %w", component.GetName(), err)
		}
		for _, class := range loaded.Contributions.ObjectClasses {
			classes = append(classes, schema.GroupKind{Group: class.Group, Kind: class.Kind})
		}
	}
	return classes, nil
}

// ExtensionGroups turns the classes installed components declare into the API
// groups the control-plane read grant covers, sorted and deduplicated. The
// kernel group is not an extension group, and core has no declared class
// (KOSD-C-19).
func ExtensionGroups(classes []schema.GroupKind) []string {
	seen := make(map[string]bool, len(classes))
	groups := make([]string, 0, len(classes))
	for _, class := range classes {
		if class.Group == "" || class.Group == api.Group || seen[class.Group] {
			continue
		}
		seen[class.Group] = true
		groups = append(groups, class.Group)
	}
	sort.Strings(groups)
	return groups
}

// HasInstalledComponents reports whether an attributed component with a
// package reference exists. A bootstrap installation has none; it needs no
// extension read grant and must not wait for a handoff that would be empty.
func HasInstalledComponents(ctx context.Context, client dynamic.Interface) (bool, error) {
	if client == nil {
		return false, nil
	}
	plural, ok := api.ResourceName("SystemComponent")
	if !ok {
		return false, fmt.Errorf("no resource name for SystemComponent")
	}
	list, err := client.Resource(schema.GroupVersionResource{
		Group: api.Group, Version: "v1beta1", Resource: plural,
	}).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("list system components: %w", err)
	}
	for index := range list.Items {
		component := &list.Items[index]
		attribution, err := markers.AttributionOf(component.GetLabels())
		if err != nil || attribution == markers.AttributionUnmanaged {
			continue
		}
		reference, found, err := unstructured.NestedString(component.Object, "spec", "package", "reference")
		if err != nil || !found || reference == "" {
			continue
		}
		return true, nil
	}
	return false, nil
}
