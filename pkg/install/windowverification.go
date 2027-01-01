package install

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/api/v1beta1"
	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/windowverification"
)

// WindowVerificationRequest is the four-value approval KOSD-C-131 requires.
type WindowVerificationRequest struct {
	SystemComponentUID string
	PackageDigest      string
	AppID              string
	ApplicationUID     string
}

// WindowVerificationResult reports what one approval or revocation wrote.
type WindowVerificationResult struct {
	EnableID             string
	ApplicationNamespace string
	ApplicationName      string
	ServiceAccount       string
	ServiceAccountUID    string
	ClientSecret         string
	CertificateSHA256    string
	VerificationAddress  string
}

// ApproveWindowVerification verifies the four values against the current
// activation and the target backend workload, then writes the registration
// and the backend's dedicated client identity. Only an effective registration
// is reported: the registration document is read back before returning.
func ApproveWindowVerification(ctx context.Context, kube kubernetes.Interface, client dynamic.Interface, namespace string, request WindowVerificationRequest) (WindowVerificationResult, error) {
	if err := validateWindowVerificationRequest(request); err != nil {
		return WindowVerificationResult{}, err
	}
	component, err := activeSystemComponent(ctx, client, request)
	if err != nil {
		return WindowVerificationResult{}, err
	}
	application, err := applicationByUID(ctx, client, request.ApplicationUID)
	if err != nil {
		return WindowVerificationResult{}, err
	}
	if err := activeOriginClaim(ctx, kube, namespace, request); err != nil {
		return WindowVerificationResult{}, err
	}
	serviceAccount, serviceAccountUID, err := backendServiceAccount(ctx, kube, application, request)
	if err != nil {
		return WindowVerificationResult{}, err
	}
	registration, err := kube.CoreV1().ConfigMaps(namespace).Get(ctx, windowverification.BindingsConfigMap, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return WindowVerificationResult{}, fmt.Errorf("window-verification registration document %s is missing", windowverification.BindingsConfigMap)
		}
		return WindowVerificationResult{}, fmt.Errorf("read window-verification registrations: %w", err)
	}
	bindings, err := decodeBindings(registration)
	if err != nil {
		return WindowVerificationResult{}, err
	}
	authority, err := readAuthority(ctx, kube, namespace)
	if err != nil {
		return WindowVerificationResult{}, err
	}
	servingCertPEM, err := readServingCertificate(ctx, kube, namespace)
	if err != nil {
		return WindowVerificationResult{}, err
	}
	enableID := request.SystemComponentUID + "/" + request.ApplicationUID
	updated, clientCertificate, fingerprint, err := windowverification.Approve(bindings, authority, windowverification.ApprovalInput{
		Install:              namespace,
		EnableID:             enableID,
		SystemComponentUID:   request.SystemComponentUID,
		PackageDigest:        request.PackageDigest,
		AppID:                request.AppID,
		ApplicationUID:       request.ApplicationUID,
		ApplicationNamespace: application.GetNamespace(),
		ApplicationName:      application.GetName(),
		ServiceAccount:       serviceAccount,
		ServiceAccountUID:    serviceAccountUID,
	})
	if err != nil {
		return WindowVerificationResult{}, fmt.Errorf("issue the window-verification client identity: %w", err)
	}
	address := windowverification.VerificationAddress(namespace)
	clientSecret := windowverification.ClientSecretName(request.AppID)
	if err := writeClientSecret(ctx, kube, namespace, application.GetNamespace(), application.GetName(), clientSecret, clientCertificate, servingCertPEM, address); err != nil {
		return WindowVerificationResult{}, err
	}
	if err := writeBindings(ctx, kube, namespace, registration, updated); err != nil {
		return WindowVerificationResult{}, err
	}
	if err := confirmBinding(ctx, kube, namespace, request, true, fingerprint); err != nil {
		return WindowVerificationResult{}, err
	}
	result := WindowVerificationResult{
		EnableID:             enableID,
		ApplicationNamespace: application.GetNamespace(),
		ApplicationName:      application.GetName(),
		ServiceAccount:       serviceAccount,
		ServiceAccountUID:    serviceAccountUID,
		ClientSecret:         application.GetNamespace() + "/" + clientSecret,
		CertificateSHA256:    fingerprint,
		VerificationAddress:  address,
	}
	if err := recordWindowVerificationEvent(ctx, kube, component.GetName(), string(component.GetUID()), "WindowVerificationApproved", fmt.Sprintf(
		"approved window verification for app %s application %s component %s enable %s certificate %s package %s service account %s (%s) address %s",
		request.AppID, request.ApplicationUID, request.SystemComponentUID, enableID, fingerprint, request.PackageDigest, serviceAccount, serviceAccountUID, address)); err != nil {
		return WindowVerificationResult{}, err
	}
	return result, nil
}

// RevokeWindowVerification withdraws the registration of one component and
// application, removes the delivered client key and confirms the withdrawal
// from the registration document before reporting success.
func RevokeWindowVerification(ctx context.Context, kube kubernetes.Interface, client dynamic.Interface, namespace string, request WindowVerificationRequest) (WindowVerificationResult, error) {
	if err := validateWindowVerificationRequest(request); err != nil {
		return WindowVerificationResult{}, err
	}
	registration, err := kube.CoreV1().ConfigMaps(namespace).Get(ctx, windowverification.BindingsConfigMap, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return WindowVerificationResult{}, fmt.Errorf("window-verification registration document %s is missing", windowverification.BindingsConfigMap)
		}
		return WindowVerificationResult{}, fmt.Errorf("read window-verification registrations: %w", err)
	}
	bindings, err := decodeBindings(registration)
	if err != nil {
		return WindowVerificationResult{}, err
	}
	matching, found := findBinding(bindings, request)
	if !found {
		return WindowVerificationResult{}, fmt.Errorf("no window-verification registration matches component %s, package %s, app %s and application %s", request.SystemComponentUID, request.PackageDigest, request.AppID, request.ApplicationUID)
	}
	updated, _ := windowverification.Revoke(bindings, request.SystemComponentUID, request.AppID)
	if err := writeBindings(ctx, kube, namespace, registration, updated); err != nil {
		return WindowVerificationResult{}, err
	}
	if err := kube.CoreV1().Secrets(matching.ApplicationNamespace).Delete(ctx, windowverification.ClientSecretName(request.AppID), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return WindowVerificationResult{}, fmt.Errorf("delete the window-verification client secret %s/%s: %w", matching.ApplicationNamespace, windowverification.ClientSecretName(request.AppID), err)
	}
	if err := confirmBinding(ctx, kube, namespace, request, false, ""); err != nil {
		return WindowVerificationResult{}, err
	}
	result := WindowVerificationResult{
		EnableID:             matching.EnableID,
		ApplicationNamespace: matching.ApplicationNamespace,
		ApplicationName:      matching.ApplicationName,
		ServiceAccount:       matching.ServiceAccount,
		ServiceAccountUID:    matching.ServiceAccountUID,
		ClientSecret:         matching.ApplicationNamespace + "/" + windowverification.ClientSecretName(request.AppID),
	}
	componentName := matching.SystemComponentUID
	if component, err := componentByUID(ctx, client, request.SystemComponentUID); err == nil {
		componentName = component.GetName()
	}
	if err := recordWindowVerificationEvent(ctx, kube, componentName, request.SystemComponentUID, "WindowVerificationRevoked", fmt.Sprintf(
		"revoked window verification for app %s application %s component %s enable %s package %s client secret %s",
		request.AppID, request.ApplicationUID, request.SystemComponentUID, matching.EnableID, request.PackageDigest, result.ClientSecret)); err != nil {
		return WindowVerificationResult{}, err
	}
	return result, nil
}

// validateWindowVerificationRequest refuses an incomplete four-value request
// before any cluster state is read (KOSD-C-131).
func validateWindowVerificationRequest(request WindowVerificationRequest) error {
	if request.SystemComponentUID == "" {
		return fmt.Errorf("system-component-uid is required")
	}
	if !validDigestText(request.PackageDigest) {
		return fmt.Errorf("package-digest %q is not sha256:<64 hex>", request.PackageDigest)
	}
	if request.AppID == "" {
		return fmt.Errorf("app-id is required")
	}
	if request.ApplicationUID == "" {
		return fmt.Errorf("application-uid is required")
	}
	return nil
}

// activeSystemComponent resolves the component UID and checks the component is
// live and carries the requested package digest.
func activeSystemComponent(ctx context.Context, client dynamic.Interface, request WindowVerificationRequest) (*unstructured.Unstructured, error) {
	component, err := componentByUID(ctx, client, request.SystemComponentUID)
	if err != nil {
		return nil, err
	}
	if component.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("system component %s is being deleted", component.GetName())
	}
	phase, _, err := unstructured.NestedString(component.Object, "status", "phase")
	if err != nil {
		return nil, fmt.Errorf("read the phase of system component %s: %w", component.GetName(), err)
	}
	switch phase {
	case extension.PhaseReady, extension.PhaseDegraded, extension.PhaseInstalled:
	default:
		return nil, fmt.Errorf("system component %s is not active (phase %q)", component.GetName(), phase)
	}
	disabled, _, err := unstructured.NestedFieldNoCopy(component.Object, "spec", "disable")
	if err != nil {
		return nil, fmt.Errorf("read the disable mark of system component %s: %w", component.GetName(), err)
	}
	if disabled == true {
		return nil, fmt.Errorf("system component %s is disabled", component.GetName())
	}
	digest, _, err := unstructured.NestedString(component.Object, "spec", "package", "digest")
	if err != nil || digest != request.PackageDigest {
		return nil, fmt.Errorf("system component %s carries package digest %q, want %q", component.GetName(), digest, request.PackageDigest)
	}
	return component, nil
}

// componentByUID finds one SystemComponent by UID without relying on its name.
func componentByUID(ctx context.Context, client dynamic.Interface, uid string) (*unstructured.Unstructured, error) {
	plural, ok := api.ResourceName("SystemComponent")
	if !ok {
		return nil, fmt.Errorf("the kernel defines no SystemComponent resource")
	}
	list, err := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: v1beta1.GroupVersion.Version, Resource: plural}).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list system components: %w", err)
	}
	for index := range list.Items {
		if string(list.Items[index].GetUID()) == uid {
			return &list.Items[index], nil
		}
	}
	return nil, fmt.Errorf("no system component has UID %s", uid)
}

// applicationByUID finds the target Application across namespaces.
func applicationByUID(ctx context.Context, client dynamic.Interface, uid string) (*unstructured.Unstructured, error) {
	plural, ok := api.ResourceName("Application")
	if !ok {
		return nil, fmt.Errorf("the kernel defines no Application resource")
	}
	list, err := client.Resource(schema.GroupVersionResource{Group: api.Group, Version: v1beta1.GroupVersion.Version, Resource: plural}).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list applications: %w", err)
	}
	for index := range list.Items {
		if string(list.Items[index].GetUID()) == uid {
			if list.Items[index].GetDeletionTimestamp() != nil {
				return nil, fmt.Errorf("application %s/%s is being deleted", list.Items[index].GetNamespace(), list.Items[index].GetName())
			}
			return &list.Items[index], nil
		}
	}
	return nil, fmt.Errorf("no application has UID %s", uid)
}

// activeOriginClaim requires one current activation claim to bind all four
// values: component UID, package digest, App.id and Application UID.
func activeOriginClaim(ctx context.Context, kube kubernetes.Interface, namespace string, request WindowVerificationRequest) error {
	claims, err := (windowverification.ConfigMapClaims{Kube: kube, Namespace: namespace}).Claims(ctx)
	if err != nil {
		return err
	}
	for _, claim := range claims {
		if claim.State != "active" || claim.ComponentUID != request.SystemComponentUID ||
			claim.PackageDigest != request.PackageDigest || claim.AppID != request.AppID {
			continue
		}
		if claim.Binding == nil || claim.Binding.ApplicationUID != request.ApplicationUID {
			continue
		}
		return nil
	}
	return fmt.Errorf("no active origin claim binds component %s, package %s, app %s and application %s", request.SystemComponentUID, request.PackageDigest, request.AppID, request.ApplicationUID)
}

// backendServiceAccount checks the target Application owns a backend
// Deployment and that the Deployment's dedicated ServiceAccount is owned by
// the same Application, returning the ServiceAccount name and UID.
func backendServiceAccount(ctx context.Context, kube kubernetes.Interface, application *unstructured.Unstructured, request WindowVerificationRequest) (string, string, error) {
	namespace := application.GetNamespace()
	deployments, err := kube.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", "", fmt.Errorf("list backend deployments in %s: %w", namespace, err)
	}
	name := ""
	for index := range deployments.Items {
		deployment := &deployments.Items[index]
		if deployment.Labels[markers.OwnerUID] != request.ApplicationUID {
			continue
		}
		if deployment.Spec.Template.Spec.ServiceAccountName == "" {
			return "", "", fmt.Errorf("backend deployment %s/%s names no dedicated service account", namespace, deployment.Name)
		}
		if name != "" && name != deployment.Spec.Template.Spec.ServiceAccountName {
			return "", "", fmt.Errorf("backend deployments of application %s use different service accounts (%s and %s)", request.ApplicationUID, name, deployment.Spec.Template.Spec.ServiceAccountName)
		}
		name = deployment.Spec.Template.Spec.ServiceAccountName
	}
	if name == "" {
		return "", "", fmt.Errorf("application %s/%s owns no backend deployment", namespace, application.GetName())
	}
	serviceAccount, err := kube.CoreV1().ServiceAccounts(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("read backend service account %s/%s: %w", namespace, name, err)
	}
	if serviceAccount.Labels[markers.OwnerUID] != request.ApplicationUID {
		return "", "", fmt.Errorf("service account %s/%s is not owned by application %s", namespace, name, request.ApplicationUID)
	}
	if serviceAccount.UID == "" {
		return "", "", fmt.Errorf("service account %s/%s has no UID", namespace, name)
	}
	if serviceAccount.Name == "default" {
		return "", "", fmt.Errorf("service account %s/%s is the shared default account, not a dedicated backend identity", namespace, name)
	}
	return name, string(serviceAccount.UID), nil
}

// decodeBindings decodes the registration document's binding array.
func decodeBindings(document *corev1.ConfigMap) ([]windowverification.Binding, error) {
	raw := document.Data[windowverification.BindingsKey]
	if raw == "" {
		return nil, nil
	}
	var bindings []windowverification.Binding
	if err := json.Unmarshal([]byte(raw), &bindings); err != nil {
		return nil, fmt.Errorf("decode window-verification registrations: %w", err)
	}
	return bindings, nil
}

// readAuthority loads the installation authority that signs backend client
// certificates.
func readAuthority(ctx context.Context, kube kubernetes.Interface, namespace string) (windowverification.Certificate, error) {
	secret, err := kube.CoreV1().Secrets(namespace).Get(ctx, windowverification.ClientCASecret, metav1.GetOptions{})
	if err != nil {
		return windowverification.Certificate{}, fmt.Errorf("read the window-verification authority %s/%s: %w", namespace, windowverification.ClientCASecret, err)
	}
	certPEM := secret.Data[windowverification.ClientCAKey]
	keyPEM := secret.Data[windowverification.ClientCAKeyKey]
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return windowverification.Certificate{}, fmt.Errorf("the window-verification authority %s/%s holds no %s/%s", namespace, windowverification.ClientCASecret, windowverification.ClientCAKey, windowverification.ClientCAKeyKey)
	}
	return windowverification.CertificateFromPEM(certPEM, keyPEM)
}

// readServingCertificate loads the control plane's serving certificate PEM that
// the approved backend trusts when it calls the private HTTPS address.
func readServingCertificate(ctx context.Context, kube kubernetes.Interface, namespace string) ([]byte, error) {
	secret, err := kube.CoreV1().Secrets(namespace).Get(ctx, windowverification.ServerSecret, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read the window-verification serving certificate %s/%s: %w", namespace, windowverification.ServerSecret, err)
	}
	certPEM := secret.Data[windowverification.ServerCertKey]
	if len(certPEM) == 0 {
		return nil, fmt.Errorf("the window-verification serving certificate %s/%s holds no %s", namespace, windowverification.ServerSecret, windowverification.ServerCertKey)
	}
	return certPEM, nil
}

// writeClientSecret delivers the dedicated client identity, the control plane's
// serving certificate and the private HTTPS address to the approved backend's
// namespace. Only the corresponding backend mounts this Secret.
func writeClientSecret(ctx context.Context, kube kubernetes.Interface, namespace, applicationNamespace, applicationName, name string, certificate windowverification.Certificate, servingCertPEM []byte, address string) error {
	secrets := kube.CoreV1().Secrets(applicationNamespace)
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: applicationNamespace,
			Labels:    map[string]string{markers.ManagedBy: "kosadm", "kos.tsic.top/install-id": namespace},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			windowverification.ClientCertKey: certificate.CertPEM,
			windowverification.ClientKeyKey:  certificate.KeyPEM,
			windowverification.ClientCAKey:   servingCertPEM,
			windowverification.AddressKey:    []byte(address),
		},
	}
	current, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, err := secrets.Create(ctx, desired, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("create the window-verification client secret %s/%s: %w", applicationNamespace, name, err)
		}
	} else if err != nil {
		return fmt.Errorf("read the window-verification client secret %s/%s: %w", applicationNamespace, name, err)
	} else {
		desired.ResourceVersion = current.ResourceVersion
		if _, err := secrets.Update(ctx, desired, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("update the window-verification client secret %s/%s: %w", applicationNamespace, name, err)
		}
	}
	stored, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("confirm the window-verification client secret %s/%s: %w", applicationNamespace, name, err)
	}
	if len(stored.Data[windowverification.ClientCertKey]) == 0 || len(stored.Data[windowverification.ClientKeyKey]) == 0 || len(stored.Data[windowverification.ClientCAKey]) == 0 {
		return fmt.Errorf("the window-verification client secret %s/%s is not effective", applicationNamespace, name)
	}
	return nil
}

// writeBindings replaces the registration document's binding array.
func writeBindings(ctx context.Context, kube kubernetes.Interface, namespace string, document *corev1.ConfigMap, bindings []windowverification.Binding) error {
	encoded, err := json.Marshal(bindings)
	if err != nil {
		return fmt.Errorf("encode window-verification registrations: %w", err)
	}
	updated := document.DeepCopy()
	if updated.Data == nil {
		updated.Data = map[string]string{}
	}
	updated.Data[windowverification.BindingsKey] = string(encoded)
	if _, err := kube.CoreV1().ConfigMaps(namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("write window-verification registrations: %w", err)
	}
	return nil
}

// findBinding returns the registration entry carrying all four values.
func findBinding(bindings []windowverification.Binding, request WindowVerificationRequest) (windowverification.Binding, bool) {
	for _, binding := range bindings {
		if binding.SystemComponentUID == request.SystemComponentUID && binding.PackageDigest == request.PackageDigest &&
			binding.AppID == request.AppID && binding.ApplicationUID == request.ApplicationUID {
			return binding, true
		}
	}
	return windowverification.Binding{}, false
}

// confirmBinding reads the registration document back and checks the effective
// state: approved means enabled with the expected certificate fingerprint,
// revoked means disabled with no certificate fingerprint.
func confirmBinding(ctx context.Context, kube kubernetes.Interface, namespace string, request WindowVerificationRequest, approved bool, fingerprint string) error {
	document, err := kube.CoreV1().ConfigMaps(namespace).Get(ctx, windowverification.BindingsConfigMap, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read back window-verification registrations: %w", err)
	}
	bindings, err := decodeBindings(document)
	if err != nil {
		return err
	}
	binding, found := findBinding(bindings, request)
	if !found {
		return fmt.Errorf("the window-verification registration is not effective: no matching entry after write")
	}
	if approved {
		if !binding.Enabled || binding.CertificateSHA256 != fingerprint {
			return fmt.Errorf("the window-verification registration is not effective: enabled=%t certificate=%q want %q", binding.Enabled, binding.CertificateSHA256, fingerprint)
		}
		return nil
	}
	if binding.Enabled || binding.CertificateSHA256 != "" {
		return fmt.Errorf("the window-verification registration is still effective: enabled=%t certificate=%q", binding.Enabled, binding.CertificateSHA256)
	}
	return nil
}

// recordWindowVerificationEvent writes an installation-identity audit event.
// It records the object, enablement, certificate identity and result, and
// never a private key or a token (KOSD-C-131). SystemComponent is
// cluster-scoped, so the event lives in the default namespace where Kubernetes
// accepts an empty involvedObject.namespace.
func recordWindowVerificationEvent(ctx context.Context, kube kubernetes.Interface, componentName, componentUID, reason, message string) error {
	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("kosadm-window-verification-%d", time.Now().UnixNano()),
			Namespace: metav1.NamespaceDefault,
		},
		InvolvedObject: corev1.ObjectReference{
			APIVersion: api.Group + "/" + v1beta1.GroupVersion.Version,
			Kind:       "SystemComponent",
			Name:       componentName,
			UID:        types.UID(componentUID),
		},
		Reason:  reason,
		Message: message,
		Type:    corev1.EventTypeNormal,
		Source: corev1.EventSource{
			Component: "kosadm/installation",
		},
		FirstTimestamp: metav1.Now(),
		LastTimestamp:  metav1.Now(),
		Count:          1,
	}
	if _, err := kube.CoreV1().Events(metav1.NamespaceDefault).Create(ctx, event, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("record the window-verification audit event: %w", err)
	}
	return nil
}
