package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/write"
)

// The kernel publishes the groups it serves in this namespaced ConfigMap; the
// installation reads it and is the only writer of the cluster-scoped read
// grant (KOSD-C-04, KOSD-C-79). The names match
// kosd/pkg/extension.ReadGroupsConfigMap and ReadGroupsKey.
const (
	readGroupsConfigMap = "kos-extension-read-groups"
	readGroupsKey       = "groups"
)

// ErrRBACObjectUnowned reports an existing Role or RoleBinding with the name
// the installation renders that carries no installation ownership marker. The
// installation leaves the object untouched and refuses to report the step
// complete.
var ErrRBACObjectUnowned = errors.New("install: the existing RBAC object is not managed by this installation")

// staticGroups are the API groups the rendered control-plane role always
// covers. Anything else in its rules is an extension group the installation
// wrote for the installed components.
var staticGroups = map[string]bool{
	"":                             true,
	api.Group:                      true,
	"apiextensions.k8s.io":         true,
	"admissionregistration.k8s.io": true,
	"storage.k8s.io":               true,
	"networking.k8s.io":            true,
	"rbac.authorization.k8s.io":    true,
}

// ReadDeclaredGroups reads the groups the kernel published for the installed
// object classes. found is false when the kernel has not written a handoff
// yet.
func ReadDeclaredGroups(ctx context.Context, client dynamic.Interface, namespace string) (groups []string, found bool, err error) {
	if client == nil {
		return nil, false, nil
	}
	object, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).
		Namespace(namespace).Get(ctx, readGroupsConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read %s/%s: %w", namespace, readGroupsConfigMap, err)
	}
	encoded, present, err := unstructured.NestedString(object.Object, "data", readGroupsKey)
	if err != nil {
		return nil, true, fmt.Errorf("read %s: %w", readGroupsKey, err)
	}
	if !present {
		return nil, true, nil
	}
	if err := json.Unmarshal([]byte(encoded), &groups); err != nil {
		return nil, true, fmt.Errorf("decode %s: %w", readGroupsKey, err)
	}
	return normalizeGroups(groups), true, nil
}

// ExistingExtensionGroups reads the extension groups a served control-plane
// role already carries. An installation run that cannot read the kernel's
// handoff keeps them instead of dropping the control plane's reads.
func ExistingExtensionGroups(ctx context.Context, client dynamic.Interface) ([]string, error) {
	if client == nil {
		return nil, nil
	}
	role, err := client.Resource(schema.GroupVersionResource{
		Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles",
	}).Get(ctx, ControlPlaneName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read cluster role %s: %w", ControlPlaneName, err)
	}
	rules, _, err := unstructured.NestedSlice(role.Object, "rules")
	if err != nil {
		return nil, fmt.Errorf("read cluster role %s rules: %w", ControlPlaneName, err)
	}
	groups := make([]string, 0, len(rules))
	for _, raw := range rules {
		rule, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		values, ok := rule["apiGroups"].([]any)
		if !ok {
			continue
		}
		for _, value := range values {
			group, ok := value.(string)
			if !ok || staticGroups[group] {
				continue
			}
			groups = append(groups, group)
		}
	}
	return normalizeGroups(groups), nil
}

// PublishedExtensionGroups returns the groups the running kernel serves,
// unioned with the classes installed components declare. The handoff can lag
// a component creation by one kernel install pass, and the declaration is the
// same source the kernel reads (KOSD-C-19, KOSD-C-79).
func PublishedExtensionGroups(ctx context.Context, client dynamic.Interface, extensions apiextensionsclientset.Interface, artifacts extension.ArtifactSource, namespace string) ([]string, error) {
	if client == nil {
		return nil, nil
	}
	groups, found, err := ReadDeclaredGroups(ctx, client, namespace)
	if err != nil {
		return nil, err
	}
	classes, err := ComponentClasses(ctx, client, artifacts)
	if err != nil {
		return nil, err
	}
	declared := ExtensionGroups(classes)
	if !found {
		existing, err := ExistingExtensionGroups(ctx, client)
		if err != nil {
			return nil, err
		}
		return normalizeGroups(append(declared, existing...)), nil
	}
	handoff, err := servedExtensionGroups(ctx, extensions, groups)
	if err != nil {
		return nil, err
	}
	return normalizeGroups(append(handoff, declared...)), nil
}

// SetExtensionReadGroups replaces the control-plane role's extension groups
// with exactly groups. The installation is the only writer of the
// cluster-scoped grant (KOSD-C-04); an empty list removes the extension rule
// and leaves the static rules alone.
func SetExtensionReadGroups(ctx context.Context, client dynamic.Interface, namespace string, groups []string) error {
	if client == nil {
		return nil
	}
	plan, err := (Plan{
		Mode:            ModeExisting,
		Namespace:       namespace,
		Owner:           "installer",
		ExtensionGroups: groups,
	}).Normalize()
	if err != nil {
		return err
	}
	document := Document{
		GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
		Object: clusterRole(plan, map[string]any{markers.ManagedBy: write.ManagedByValue}),
	}
	return applyClusterRoleRules(ctx, client, document)
}

// servedExtensionGroups filters handoff groups against the object definitions
// the cluster actually serves. The handoff is writable by the control-plane
// identity, so a group it names is trusted only when a CRD for it has a served
// version and is Established (KOSD-C-19, KOSD-C-79).
func servedExtensionGroups(ctx context.Context, extensions apiextensionsclientset.Interface, groups []string) ([]string, error) {
	if extensions == nil {
		return nil, nil
	}
	list, err := extensions.ApiextensionsV1().CustomResourceDefinitions().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list object definitions: %w", err)
	}
	served := map[string]bool{}
	for index := range list.Items {
		definition := &list.Items[index]
		if definitionServed(definition) {
			served[definition.Spec.Group] = true
		}
	}
	kept := make([]string, 0, len(groups))
	for _, group := range normalizeGroups(groups) {
		if served[group] {
			kept = append(kept, group)
		}
	}
	return kept, nil
}

// definitionServed reports whether the definition serves at least one version
// and the API server marked it Established. A definition that exists but
// serves nothing cannot make its group readable (KOSD-C-19).
func definitionServed(definition *apiextensionsv1.CustomResourceDefinition) bool {
	anyServed := false
	for _, version := range definition.Spec.Versions {
		if version.Served {
			anyServed = true
			break
		}
	}
	if !anyServed {
		return false
	}
	for _, condition := range definition.Status.Conditions {
		if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
			return true
		}
	}
	return false
}

// GrantExtensionReads waits for the running kernel to publish the groups it
// serves, then replaces the control-plane role's extension groups with exactly
// that set, unioned with the installed components' declarations. It is the
// installation's write (KOSD-C-04, KOSD-C-79). A zero timeout reads the
// handoff once without waiting.
func GrantExtensionReads(ctx context.Context, client dynamic.Interface, extensions apiextensionsclientset.Interface, artifacts extension.ArtifactSource, namespace string, timeout time.Duration) error {
	groups, err := waitPublishedExtensionGroups(ctx, client, extensions, artifacts, namespace, timeout)
	if err != nil {
		return err
	}
	return SetExtensionReadGroups(ctx, client, namespace, groups)
}

// waitPublishedExtensionGroups waits for the kernel handoff. A handoff the
// kernel has not written yet is a state to wait out: the control plane is
// running but its first install pass has not completed, so the installation
// must not finish with an empty grant. When the wait expires the installed
// components' own declarations are the fallback; no declaration and no handoff
// is an installation that cannot prove the grant.
func waitPublishedExtensionGroups(ctx context.Context, client dynamic.Interface, extensions apiextensionsclientset.Interface, artifacts extension.ArtifactSource, namespace string, timeout time.Duration) ([]string, error) {
	if client == nil {
		return nil, nil
	}
	groups, found, err := ReadDeclaredGroups(ctx, client, namespace)
	if err != nil {
		return nil, err
	}
	classes, classErr := ComponentClasses(ctx, client, artifacts)
	if classErr != nil {
		return nil, classErr
	}
	declared := ExtensionGroups(classes)
	if found {
		handoff, err := servedExtensionGroups(ctx, extensions, groups)
		if err != nil {
			return nil, err
		}
		return normalizeGroups(append(handoff, declared...)), nil
	}
	if timeout <= 0 {
		return PublishedExtensionGroups(ctx, client, extensions, artifacts, namespace)
	}
	installed, err := HasInstalledComponents(ctx, client)
	if err != nil {
		return nil, err
	}
	if !installed {
		// No extension class is installed, so there is no grant to write and
		// no handoff to wait for. The read-grant controller covers classes
		// loaded later.
		return nil, nil
	}
	deadline := time.Now().Add(timeout)
	for {
		groups, found, err := ReadDeclaredGroups(ctx, client, namespace)
		if err != nil {
			return nil, err
		}
		classes, classErr := ComponentClasses(ctx, client, artifacts)
		if classErr != nil {
			return nil, classErr
		}
		declared := ExtensionGroups(classes)
		if found {
			handoff, err := servedExtensionGroups(ctx, extensions, groups)
			if err != nil {
				return nil, err
			}
			return normalizeGroups(append(handoff, declared...)), nil
		}
		if time.Now().After(deadline) {
			if len(declared) == 0 {
				return nil, fmt.Errorf("the kernel did not publish %s/%s within %s; the control-plane read grant cannot be written", namespace, readGroupsConfigMap, timeout)
			}
			return declared, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// RefreshExtensionReads rewrites the control-plane role's extension groups
// after a runtime component install or upgrade. The operator runs it as the
// installation; the control-plane identity never writes the cluster-scoped
// grant (KOSD-C-04). Existing groups are kept, so changing one extension does
// not drop the others.
func RefreshExtensionReads(ctx context.Context, client dynamic.Interface, classes []schema.GroupKind) error {
	if client == nil {
		return nil
	}
	existing, err := ExistingExtensionGroups(ctx, client)
	if err != nil {
		return err
	}
	return SetExtensionReadGroups(ctx, client, DefaultNamespace, append(existing, ExtensionGroups(classes)...))
}

// applyClusterRoleRules replaces one installation-owned cluster role's rules.
// A role the installation did not label belongs to whoever wrote it and is
// left alone.
func applyClusterRoleRules(ctx context.Context, client dynamic.Interface, document Document) error {
	resource := client.Resource(document.GVR)
	current, err := resource.Get(ctx, document.Object.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err := resource.Create(ctx, document.Object, metav1.CreateOptions{FieldManager: InstallerServiceAccount})
		return err
	}
	if err != nil {
		return fmt.Errorf("read cluster role %s: %w", document.Object.GetName(), err)
	}
	if current.GetLabels()[markers.ManagedBy] == "" {
		return nil
	}
	updated := current.DeepCopy()
	updated.Object["rules"] = document.Object.Object["rules"]
	if _, err := resource.Update(ctx, updated, metav1.UpdateOptions{FieldManager: InstallerServiceAccount}); err != nil {
		return fmt.Errorf("replace cluster role %s rules: %w", document.Object.GetName(), err)
	}
	return nil
}

// applyRoleRules writes one installation-owned namespaced Role: it creates a
// missing one and replaces the rules of a labelled one, so an older
// installation that gets a re-run or an upgrade gets the release's narrowed
// secret grants instead of keeping a role the release no longer ships. A role
// the installation did not label belongs to whoever wrote it: it is left alone
// and reported as a conflict instead of silently accepted. It reports whether
// it created the Role.
func (i *Installer) applyRoleRules(ctx context.Context, cluster *Cluster, document Document) (bool, string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		var writable dynamic.ResourceInterface = cluster.Dynamic.Resource(document.GVR)
		if namespace := document.Object.GetNamespace(); namespace != "" {
			writable = cluster.Dynamic.Resource(document.GVR).Namespace(namespace)
		}
		current, err := writable.Get(ctx, document.Object.GetName(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			created, uid, err := i.ensureDynamic(ctx, cluster, document.GVR, document.Object)
			if err != nil {
				return false, "", err
			}
			if created {
				return true, uid, nil
			}
			continue
		}
		if err != nil {
			return false, "", fmt.Errorf("read role %s %s: %w", document.Object.GetNamespace(), document.Object.GetName(), err)
		}
		if current.GetLabels()[markers.ManagedBy] != write.ManagedByValue {
			return false, "", fmt.Errorf("%w: role %s/%s does not carry %q=%q", ErrRBACObjectUnowned,
				document.Object.GetNamespace(), document.Object.GetName(), markers.ManagedBy, write.ManagedByValue)
		}
		updated := current.DeepCopy()
		updated.Object["rules"] = document.Object.Object["rules"]
		if _, err := writable.Update(ctx, updated, metav1.UpdateOptions{FieldManager: InstallerServiceAccount}); err != nil {
			return false, "", fmt.Errorf("replace role %s %s rules: %w", document.Object.GetNamespace(), document.Object.GetName(), err)
		}
		return false, "", nil
	}
	return false, "", fmt.Errorf("%w: role %s/%s kept reappearing while installing", ErrRBACObjectUnowned,
		document.Object.GetNamespace(), document.Object.GetName())
}

// normalizeGroups sorts and deduplicates an API group list, leaving out the
// kernel group and core (KOSD-C-19).
func normalizeGroups(groups []string) []string {
	seen := make(map[string]bool, len(groups))
	kept := make([]string, 0, len(groups))
	for _, group := range groups {
		if group == "" || group == api.Group || staticGroups[group] || seen[group] {
			continue
		}
		if len(validation.IsDNS1123Subdomain(group)) > 0 {
			continue
		}
		seen[group] = true
		kept = append(kept, group)
	}
	sort.Strings(kept)
	return kept
}

// ExtensionGroupsForTargets reads the classes the replacement packages of one
// extension upgrade declare. Existing groups stay in the role; the refresh
// adds the groups the new packages contribute (KOSD-C-04).
func ExtensionGroupsForTargets(ctx context.Context, targets []extension.UpgradeTarget, artifacts extension.ArtifactSource) ([]schema.GroupKind, error) {
	if artifacts == nil {
		return nil, nil
	}
	classes := make([]schema.GroupKind, 0, len(targets))
	for _, target := range targets {
		content, err := artifacts.Fetch(ctx, target.Reference)
		if err != nil {
			return nil, fmt.Errorf("read the package of %s: %w", target.Component, err)
		}
		artifact, err := extension.Read(content)
		if err != nil {
			return nil, fmt.Errorf("read the declaration of %s: %w", target.Component, err)
		}
		loaded, err := artifact.Declaration.Load()
		if err != nil {
			return nil, fmt.Errorf("load the declaration of %s: %w", target.Component, err)
		}
		for _, class := range loaded.Contributions.ObjectClasses {
			classes = append(classes, schema.GroupKind{Group: class.Group, Kind: class.Kind})
		}
	}
	return classes, nil
}
