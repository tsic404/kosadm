package install

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/tsic404/kosadm/pkg/previewkeys"
)

var sharedSecretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// shareControlPlaneSecrets wires the control-plane cluster's typed client to
// the same Secret store as its dynamic client, so both paths see one object
// the way they do against a real API server. The installer creates the mounted
// credential through the typed client and removes it through the dynamic
// client; two separate fakes for each path hide that mismatch.
func shareControlPlaneSecrets(t *testing.T, cluster *Cluster) {
	t.Helper()
	dynamicClient := cluster.Dynamic.(*dynamicfake.FakeDynamicClient)
	kube := cluster.Kube.(*fixtureKube)
	var uidCounter int64
	nextUID := func() types.UID {
		uidCounter++
		return types.UID(fmt.Sprintf("shared-control-secret-uid-%d", uidCounter))
	}
	store := func(secret *corev1.Secret, namespace string, uid types.UID) error {
		stored := secret.DeepCopy()
		stored.Namespace = namespace
		stored.UID = uid
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(stored)
		if err != nil {
			return err
		}
		return dynamicClient.Tracker().Create(sharedSecretGVR, &unstructured.Unstructured{Object: content}, namespace)
	}
	kube.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		secret, ok := action.(clienttesting.CreateAction).GetObject().(*corev1.Secret)
		if !ok {
			return false, nil, nil
		}
		created := secret.DeepCopy()
		created.Namespace = action.GetNamespace()
		if created.UID == "" {
			created.UID = nextUID()
		}
		if err := store(secret, action.GetNamespace(), created.UID); err != nil {
			return true, nil, apierrors.NewAlreadyExists(sharedSecretGVR.GroupResource(), created.Name)
		}
		return true, created, nil
	})
	kube.PrependReactor("get", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, err := dynamicClient.Tracker().Get(sharedSecretGVR, action.GetNamespace(), action.(clienttesting.GetAction).GetName())
		if err != nil {
			return true, nil, err
		}
		var secret corev1.Secret
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.(*unstructured.Unstructured).Object, &secret); err != nil {
			return true, nil, err
		}
		return true, &secret, nil
	})
	kube.PrependReactor("update", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		secret := action.(clienttesting.UpdateAction).GetObject().(*corev1.Secret).DeepCopy()
		secret.Namespace = action.GetNamespace()
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(secret)
		if err != nil {
			return true, nil, err
		}
		if err := dynamicClient.Tracker().Update(sharedSecretGVR, &unstructured.Unstructured{Object: content}, secret.Namespace); err != nil {
			return true, nil, err
		}
		return true, secret, nil
	})
	kube.PrependReactor("delete", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		err := dynamicClient.Tracker().Delete(sharedSecretGVR, action.GetNamespace(), action.(clienttesting.DeleteAction).GetName())
		return true, nil, err
	})
}

// replacePreviewRingOnCreate makes the preview key ring's create store a
// same-name replacement with its own UID while the create response reports the
// original UID, so rollback must refuse to delete the replacement.
func replacePreviewRingOnCreate(t *testing.T, client *dynamicfake.FakeDynamicClient, namespace string) {
	t.Helper()
	replacement := previewSecretFixture(namespace, "replacement-ring", true)
	replacement.SetUID("replacement-uid")
	replacement.SetResourceVersion("2")
	client.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
		object, ok := action.(clienttesting.CreateAction).GetObject().(*unstructured.Unstructured)
		if !ok || object.GetName() != previewkeys.SecretName {
			return false, nil, nil
		}
		if err := client.Tracker().Create(sharedSecretGVR, replacement, namespace); err != nil {
			return true, nil, err
		}
		response := object.DeepCopy()
		response.SetUID("original-uid")
		return true, response, nil
	})
}

// TestInstallExternal__rollsBackTheMountedCredentialWithItsCreateUID pins the
// identity rule for the mounted credential: when the typed client and the
// dynamic client see the same Secret, the UID recorded from the create
// response lets rollback delete it and both namespaces, reporting the run
// rolled back.
func TestInstallExternal__rollsBackTheMountedCredentialWithItsCreateUID(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	shareControlPlaneSecrets(t, fixture.controlPlane)
	fixture.injections = []Injection{{Point: StepFirstOwner, Hit: 1}}
	cp := fixture.controlPlane.Dynamic.(*dynamicfake.FakeDynamicClient)
	cpNamespaceDeletes := watchNamespaceDeletes(fixture.controlPlane)
	runner := fixture.build(t, plan)
	managedNamespaceDeletes := watchNamespaceDeletes(&Cluster{Dynamic: fixture.dynamic, Kube: fixture.kube})

	result, err := runner.InstallExternal(context.Background())
	if err == nil {
		t.Fatalf("the injected run succeeded: %+v", result)
	}
	if result.Completed || !result.RolledBack {
		t.Fatalf("result = %+v, want a rolled-back incomplete run", result)
	}
	if _, err := cp.Resource(renderedGVR("secrets")).Namespace(plan.Namespace).Get(context.Background(), ManagedCredentialSecret, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the mounted credential survived rollback in the dynamic client: %v", err)
	}
	if _, err := fixture.controlPlane.Kube.CoreV1().Secrets(plan.Namespace).Get(context.Background(), ManagedCredentialSecret, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the mounted credential survived rollback in the typed client: %v", err)
	}
	if _, err := cp.Resource(namespaceGVR).Get(context.Background(), plan.Namespace, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("control-plane namespace %s survived rollback: %v", plan.Namespace, err)
	}
	if got := fixture.objectsOf(t, namespaceGVR, ""); len(got) != 0 {
		t.Fatalf("managed namespace %s survived rollback: %+v", plan.Namespace, got)
	}
	if *cpNamespaceDeletes == 0 {
		t.Fatal("rollback issued no control-plane namespace delete request")
	}
	if *managedNamespaceDeletes == 0 {
		t.Fatal("rollback issued no managed namespace delete request")
	}
}

// TestInstallExternal__retainsTheMountedCredentialWhenItsIdentityIsUnknown
// pins the other half of the identity rule: a credential create that returns
// no UID, or fails without an answer, leaves the object unverified, so
// rollback keeps the Secret and the control-plane namespace that carries it.
func TestInstallExternal__retainsTheMountedCredentialWhenItsIdentityIsUnknown(t *testing.T) {
	cases := []struct {
		name  string
		write func(t *testing.T, cluster *Cluster, namespace string)
	}{
		{
			name: "empty create UID",
			write: func(t *testing.T, cluster *Cluster, namespace string) {
				t.Helper()
				dynamicClient := cluster.Dynamic.(*dynamicfake.FakeDynamicClient)
				kube := cluster.Kube.(*fixtureKube)
				kube.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
					secret, ok := action.(clienttesting.CreateAction).GetObject().(*corev1.Secret)
					if !ok || secret.Name != ManagedCredentialSecret {
						return false, nil, nil
					}
					stored := secret.DeepCopy()
					stored.Namespace = namespace
					stored.UID = "stored-credential-uid"
					content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(stored)
					if err != nil {
						return true, nil, err
					}
					if err := dynamicClient.Tracker().Create(sharedSecretGVR, &unstructured.Unstructured{Object: content}, namespace); err != nil {
						return true, nil, err
					}
					response := secret.DeepCopy()
					response.Namespace = namespace
					response.UID = ""
					return true, response, nil
				})
			},
		},
		{
			name: "uncertain create",
			write: func(t *testing.T, cluster *Cluster, namespace string) {
				t.Helper()
				dynamicClient := cluster.Dynamic.(*dynamicfake.FakeDynamicClient)
				kube := cluster.Kube.(*fixtureKube)
				kube.PrependReactor("create", "secrets", func(action clienttesting.Action) (bool, runtime.Object, error) {
					secret, ok := action.(clienttesting.CreateAction).GetObject().(*corev1.Secret)
					if !ok || secret.Name != ManagedCredentialSecret {
						return false, nil, nil
					}
					stored := secret.DeepCopy()
					stored.Namespace = namespace
					stored.UID = "uncertain-credential-uid"
					content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(stored)
					if err != nil {
						return true, nil, err
					}
					if err := dynamicClient.Tracker().Create(sharedSecretGVR, &unstructured.Unstructured{Object: content}, namespace); err != nil {
						return true, nil, err
					}
					return true, nil, errors.New("the server closed the connection before answering")
				})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := externalPlan()
			fixture := newInstallFixture(t)
			fixture.controlPlane = newFakeCluster(t)
			shareControlPlaneSecrets(t, fixture.controlPlane)
			tc.write(t, fixture.controlPlane, plan.Namespace)
			cp := fixture.controlPlane.Dynamic.(*dynamicfake.FakeDynamicClient)
			cpNamespaceDeletes := watchNamespaceDeletes(fixture.controlPlane)

			result, err := fixture.build(t, plan).InstallExternal(context.Background())
			if err == nil {
				t.Fatalf("the credential write with an unknown identity succeeded: %+v", result)
			}
			if result.Completed || result.RolledBack {
				t.Fatalf("result = %+v, want an unrolled-back failure", result)
			}
			if got := secretOf(t, cp, plan.Namespace, ManagedCredentialSecret); got.GetUID() == "" {
				t.Fatal("the mounted credential was removed or lost its UID")
			}
			if *cpNamespaceDeletes != 0 {
				t.Fatalf("rollback issued %d control-plane namespace delete requests, want none while the credential remains residual", *cpNamespaceDeletes)
			}
			if _, err := cp.Resource(namespaceGVR).Get(context.Background(), plan.Namespace, metav1.GetOptions{}); err != nil {
				t.Fatalf("control-plane namespace %s was removed: %v", plan.Namespace, err)
			}
		})
	}
}

// TestInstall__lateFailureKeepsTheNamespaceWithAReplacedRing pins the stable
// cluster key: on a same-cluster install the namespace is created without a
// cluster pointer and the ring with a fresh wrapper, yet a replaced ring is
// still seen as residual for the same namespace, so a failure at the first
// Owner or the settle wait issues no namespace delete and keeps the namespace.
func TestInstall__lateFailureKeepsTheNamespaceWithAReplacedRing(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*installFixture)
	}{
		{
			name: "first owner",
			setup: func(fixture *installFixture) {
				fixture.injections = []Injection{{Point: StepFirstOwner, Hit: 1}}
			},
		},
		{
			name: "settle",
			setup: func(fixture *installFixture) {
				fixture.settleTimeout = 30 * time.Millisecond
				widgetsInTheWindow(fixture, widgetObject("shop-widget", false))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := existingPlan()
			fixture := newInstallFixture(t)
			tc.setup(fixture)
			runner := fixture.build(t, plan)
			replacePreviewRingOnCreate(t, fixture.dynamic, plan.Namespace)
			namespaceDeletes := watchNamespaceDeletes(&Cluster{Dynamic: fixture.dynamic, Kube: fixture.kube, APIExtensions: fixture.extensions})

			result, err := runner.Install(context.Background())
			if err == nil {
				t.Fatalf("the run succeeded: %+v", result)
			}
			if result.Completed || result.RolledBack {
				t.Fatalf("result = %+v, want an unrolled-back run with the replacement ring", result)
			}
			if got := previewSecretOf(t, fixture.dynamic, plan.Namespace); string(got.GetUID()) != "replacement-uid" {
				t.Fatalf("rollback deleted or replaced the same-name Secret: UID %q, want replacement-uid retained", got.GetUID())
			}
			if *namespaceDeletes != 0 {
				t.Fatalf("rollback issued %d namespace delete requests, want none while the replacement Secret remains", *namespaceDeletes)
			}
			if _, err := fixture.dynamic.Resource(namespaceGVR).Get(context.Background(), plan.Namespace, metav1.GetOptions{}); err != nil {
				t.Fatalf("installation namespace %s was removed: %v", plan.Namespace, err)
			}
		})
	}
}

// TestInstallExternal__keepsTheControlPlaneResidualOffTheManagedNamespace pins
// the cluster identity across both sides of an external installation: the
// control-plane residual ring keeps the control-plane namespace, while the
// managed cluster's same-name namespace still rolls back normally.
func TestInstallExternal__keepsTheControlPlaneResidualOffTheManagedNamespace(t *testing.T) {
	plan := externalPlan()
	fixture := newInstallFixture(t)
	fixture.controlPlane = newFakeCluster(t)
	shareControlPlaneSecrets(t, fixture.controlPlane)
	fixture.injections = []Injection{{Point: StepFirstOwner, Hit: 1}}
	cp := fixture.controlPlane.Dynamic.(*dynamicfake.FakeDynamicClient)
	cpNamespaceDeletes := watchNamespaceDeletes(fixture.controlPlane)
	runner := fixture.build(t, plan)
	replacePreviewRingOnCreate(t, cp, plan.Namespace)
	managedNamespaceDeletes := watchNamespaceDeletes(&Cluster{Dynamic: fixture.dynamic, Kube: fixture.kube})

	result, err := runner.InstallExternal(context.Background())
	if err == nil {
		t.Fatalf("the injected run succeeded: %+v", result)
	}
	if result.Completed || result.RolledBack {
		t.Fatalf("result = %+v, want an unrolled-back run for the replaced ring", result)
	}
	if got := previewSecretOf(t, cp, plan.Namespace); string(got.GetUID()) != "replacement-uid" {
		t.Fatalf("control-plane replacement ring UID = %q, want replacement-uid retained", got.GetUID())
	}
	if *cpNamespaceDeletes != 0 {
		t.Fatalf("rollback issued %d control-plane namespace delete requests, want none", *cpNamespaceDeletes)
	}
	if _, err := cp.Resource(namespaceGVR).Get(context.Background(), plan.Namespace, metav1.GetOptions{}); err != nil {
		t.Fatalf("control-plane namespace %s was removed: %v", plan.Namespace, err)
	}
	if got := fixture.objectsOf(t, namespaceGVR, ""); len(got) != 0 {
		t.Fatalf("managed namespace %s survived rollback: %+v", plan.Namespace, got)
	}
	if *managedNamespaceDeletes == 0 {
		t.Fatal("rollback issued no managed namespace delete request")
	}
}
