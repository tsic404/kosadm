package install

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/windowrouting"
	"github.com/tsic404/kosd/pkg/write"
)

const (
	AssetTLSSecretName                   = "kos-dashboard-assets-tls"
	AssetServiceName                     = "kos-dashboard-assets"
	AssetReadbackConfigMap               = "kos-dashboard-assets-tls-readback"
	AssetReadbackServiceAccount          = "kos-dashboard-assets-readback"
	AssetTLSMountPath                    = "/run/kos-dashboard/assets-tls/"
	AssetCertVersionAnnotation           = "kos.tsic.top/asset-cert-version"
	AssetCAVersionAnnotation             = "kos.tsic.top/asset-ca-version"
	AssetUpstreamVersionAnnotation       = "kos.tsic.top/asset-upstream-version"
	AssetIngressConfigVersionAnnotation  = "kos.tsic.top/ingress-config-version"
	AssetDeliveryPhaseReadbackPending    = "asset_readback_pending"
	AssetDeliveryPhaseRouteCommitPending = "asset_route_commit_pending"
	AssetDeliveryPhaseRouteCommitted     = "asset_route_committed"
	AssetDeliveryPhaseReadbackFailed     = "asset_readback_failed"
)

var (
	assetSecretGVR = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
)

// AssetTLSDelivery is the operation WAL's sole carrier of asset TLS state.
type AssetTLSDelivery struct {
	Phase                   string        `json:"phase"`
	CertVersion             string        `json:"certVersion"`
	CAVersion               string        `json:"caVersion"`
	SecretUID               string        `json:"secretUid"`
	SecretResourceVersion   string        `json:"secretResourceVersion"`
	PreviousRoute           RouteSnapshot `json:"previousRoute"`
	ReadbackUID             string        `json:"readbackUid"`
	ReadbackResourceVersion string        `json:"readbackResourceVersion"`
	ReadyPodUIDs            []string      `json:"readyPodUids"`
	RouteUID                string        `json:"routeUid"`
	RouteResourceVersion    string        `json:"routeResourceVersion"`
}

type RouteSnapshot struct {
	State           string            `json:"state"`
	UID             string            `json:"uid"`
	ResourceVersion string            `json:"resourceVersion"`
	Data            map[string]string `json:"data"`
	Annotations     map[string]string `json:"annotations"`
	NonOwnedDigest  string            `json:"nonOwnedDigest"`
}

func assetReadbackDocuments(plan Plan, labels map[string]any) []Document {
	role := map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role",
		"metadata": map[string]any{"name": AssetReadbackServiceAccount, "namespace": plan.Namespace, "labels": labels},
		"rules": []any{
			namedRule([]string{""}, []string{"secrets"}, []string{"get"}, []string{AssetTLSSecretName}),
			namedRule([]string{""}, []string{"services"}, []string{"get"}, []string{AssetServiceName}),
			rule([]string{"discovery.k8s.io"}, []string{"endpointslices"}, []string{"get", "list", "watch"}),
			rule([]string{""}, []string{"pods"}, []string{"get"}),
			rule([]string{""}, []string{"configmaps"}, []string{"create"}),
			namedRule([]string{""}, []string{"configmaps"}, []string{"get", "update", "patch"}, []string{AssetReadbackConfigMap}),
		},
	}
	binding := map[string]any{
		"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
		"metadata": map[string]any{"name": AssetReadbackServiceAccount, "namespace": plan.Namespace, "labels": labels},
		"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": AssetReadbackServiceAccount},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": AssetReadbackServiceAccount, "namespace": plan.Namespace}},
	}
	sa := map[string]any{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": map[string]any{"name": AssetReadbackServiceAccount, "namespace": plan.Namespace, "labels": labels}}
	return []Document{
		{GVR: serviceAccountGVR, Object: &unstructured.Unstructured{Object: sa}},
		{GVR: roleGVR, Object: &unstructured.Unstructured{Object: role}},
		{GVR: roleBindingGVR, Object: &unstructured.Unstructured{Object: binding}},
	}
}

type generatedAssetMaterial struct {
	certPEM, keyPEM, caPEM []byte
	certVersion, caVersion string
}

func generateAssetMaterial(namespace string) (generatedAssetMaterial, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return generatedAssetMaterial{}, err
	}
	now := time.Now().UTC()
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kos-internal-ca"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		return generatedAssetMaterial{}, err
	}
	serviceDNS := AssetServiceName + "." + namespace + ".svc.cluster.local"
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return generatedAssetMaterial{}, err
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: serviceDNS},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{serviceDNS},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caTemplate, &leafKey.PublicKey, caKey)
	if err != nil {
		return generatedAssetMaterial{}, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return generatedAssetMaterial{}, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if _, err := x509.ParseCertificate(leafDER); err != nil {
		return generatedAssetMaterial{}, err
	}
	return generatedAssetMaterial{certPEM: certPEM, keyPEM: keyPEM, caPEM: caPEM, certVersion: hashBytes(append(append([]byte{}, certPEM...), keyPEM...)), caVersion: hashBytes(caPEM)}, nil
}

func hashBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func (i *Installer) deliverAssetTLS(ctx context.Context) error {
	if !i.config.AssetTLS || i.plan.Mode == ModeExternal || i.store == nil {
		return nil
	}
	dynamicClient := i.config.Dynamic
	previous, err := i.snapshotRoute(ctx)
	if err != nil {
		return err
	}
	i.store.Operation.TLSDelivery = AssetTLSDelivery{Phase: AssetDeliveryPhaseReadbackPending, PreviousRoute: previous}
	if err := i.store.persistOperation(); err != nil {
		return err
	}
	material, err := generateAssetMaterial(i.plan.Namespace)
	if err != nil {
		return fmt.Errorf("generate asset TLS material: %w", err)
	}
	annotations := map[string]any{
		AssetCertVersionAnnotation: material.certVersion, AssetCAVersionAnnotation: material.caVersion,
		InstallationUIDAnnotation: i.store.InstallationUID,
	}
	data := map[string]any{
		"tls.crt": base64.StdEncoding.EncodeToString(material.certPEM),
		"tls.key": base64.StdEncoding.EncodeToString(material.keyPEM),
		"ca.crt":  base64.StdEncoding.EncodeToString(material.caPEM),
	}
	resource := dynamicClient.Resource(assetSecretGVR).Namespace(i.plan.Namespace)
	live, err := resource.Get(ctx, AssetTLSSecretName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		object := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"name": AssetTLSSecretName, "namespace": i.plan.Namespace, "annotations": annotations, "labels": map[string]any{markers.ManagedBy: write.ManagedByValue}},
			"type":     "kubernetes.io/tls", "data": data,
		}}
		created, uid, createErr := i.ensureDynamic(ctx, i.managed(), assetSecretGVR, object)
		if createErr != nil {
			return createErr
		}
		if created {
			i.created = append(i.created, createdObject{gvr: assetSecretGVR, namespace: i.plan.Namespace, name: AssetTLSSecretName, uid: uid})
		}
		live, err = resource.Get(ctx, AssetTLSSecretName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read delivered asset TLS Secret: %w", err)
		}
	case err != nil:
		return fmt.Errorf("read asset TLS Secret: %w", err)
	default:
		liveAnnotations := live.GetAnnotations()
		liveData, _, _ := unstructured.NestedStringMap(live.Object, "data")
		if liveAnnotations[InstallationUIDAnnotation] != i.store.InstallationUID || liveAnnotations[AssetCertVersionAnnotation] != material.certVersion || liveAnnotations[AssetCAVersionAnnotation] != material.caVersion || liveData["tls.crt"] != data["tls.crt"] {
			updated := live.DeepCopy()
			updated.SetAnnotations(mergeStringMap(liveAnnotations, map[string]string{
				AssetCertVersionAnnotation: material.certVersion, AssetCAVersionAnnotation: material.caVersion, InstallationUIDAnnotation: i.store.InstallationUID,
			}))
			_ = unstructured.SetNestedMap(updated.Object, data, "data")
			updated, err = resource.Update(ctx, updated, metav1.UpdateOptions{FieldManager: "kos-installer"})
			if err != nil {
				return fmt.Errorf("update asset TLS Secret: %w", err)
			}
			live = updated
		}
	}
	i.store.Operation.TLSDelivery.CertVersion = material.certVersion
	i.store.Operation.TLSDelivery.CAVersion = material.caVersion
	i.store.Operation.TLSDelivery.SecretUID = string(live.GetUID())
	i.store.Operation.TLSDelivery.SecretResourceVersion = live.GetResourceVersion()
	if err := i.store.persistOperation(); err != nil {
		return err
	}
	timeout := i.config.AssetReadbackTimeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	poll := i.config.AssetReadbackPoll
	if poll <= 0 {
		poll = time.Second
	}
	readback, err := i.waitAssetReadback(ctx, live, timeout, poll)
	if err != nil {
		i.store.Operation.TLSDelivery.Phase = AssetDeliveryPhaseReadbackFailed
		_ = i.store.persistOperation()
		return fmt.Errorf("AssetTLSReadbackFailed: %w", err)
	}
	i.store.Operation.TLSDelivery.ReadbackUID = string(readback.GetUID())
	i.store.Operation.TLSDelivery.ReadbackResourceVersion = readback.GetResourceVersion()
	i.store.Operation.TLSDelivery.ReadyPodUIDs = readbackPodUIDs(readback)
	i.store.Operation.TLSDelivery.Phase = AssetDeliveryPhaseRouteCommitPending
	if err := i.store.persistOperation(); err != nil {
		return err
	}
	if err := i.commitAssetRoute(ctx, material); err != nil {
		return err
	}
	i.store.Operation.TLSDelivery.Phase = AssetDeliveryPhaseRouteCommitted
	return i.store.persistOperation()
}

func (i *Installer) snapshotRoute(ctx context.Context) (RouteSnapshot, error) {
	live, err := i.config.Dynamic.Resource(stateConfigMapGVR).Namespace(i.plan.Namespace).Get(ctx, WindowRoutingConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return RouteSnapshot{State: "absent"}, nil
	}
	if err != nil {
		return RouteSnapshot{}, fmt.Errorf("read route ConfigMap: %w", err)
	}
	data, _, _ := unstructured.NestedStringMap(live.Object, "data")
	snapshot := RouteSnapshot{State: "present", UID: string(live.GetUID()), ResourceVersion: live.GetResourceVersion(), Data: map[string]string{}, Annotations: map[string]string{}}
	controlledData := []string{windowrouting.AssetUpstreamKey, windowrouting.AssetUpstreamCAKey, windowrouting.IngressClassNameKey, windowrouting.IngressProfilesKey}
	controlledAnnotations := []string{AssetUpstreamVersionAnnotation, AssetCAVersionAnnotation, AssetIngressConfigVersionAnnotation}
	for _, key := range controlledData {
		if value, ok := data[key]; ok {
			snapshot.Data[key] = value
		}
	}
	for _, key := range controlledAnnotations {
		if value := live.GetAnnotations()[key]; value != "" {
			snapshot.Annotations[key] = value
		}
	}
	nonOwned := map[string]string{}
	for key, value := range data {
		if key != windowrouting.AssetUpstreamKey && key != windowrouting.AssetUpstreamCAKey && key != windowrouting.IngressClassNameKey && key != windowrouting.IngressProfilesKey {
			nonOwned[key] = value
		}
	}
	raw, _ := json.Marshal(nonOwned)
	snapshot.NonOwnedDigest = hashBytes(raw)
	return snapshot, nil
}

func readbackPodUIDs(config *unstructured.Unstructured) []string {
	raw, _, _ := unstructured.NestedString(config.Object, "data", "readback.json")
	var decoded map[string]any
	if json.Unmarshal([]byte(raw), &decoded) != nil {
		return nil
	}
	pods, _ := decoded["bffPods"].([]any)
	uids := make([]string, 0, len(pods))
	for _, pod := range pods {
		entry, _ := pod.(map[string]any)
		if uid, ok := entry["uid"].(string); ok {
			uids = append(uids, uid)
		}
	}
	sort.Strings(uids)
	return uids
}

func (i *Installer) waitAssetReadback(ctx context.Context, secret *unstructured.Unstructured, timeout, poll time.Duration) (*unstructured.Unstructured, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		config, err := i.config.Dynamic.Resource(stateConfigMapGVR).Namespace(i.plan.Namespace).Get(ctx, AssetReadbackConfigMap, metav1.GetOptions{})
		if err == nil {
			if verifyErr := i.verifyAssetReadback(ctx, config, secret); verifyErr == nil {
				return config, nil
			} else {
				lastErr = verifyErr
			}
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read asset TLS readback: %w", err)
		} else {
			lastErr = errors.New("readback ConfigMap is not present")
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("asset TLS readback did not match within %s: %v", timeout, lastErr)
		}
		if err := sleepContext(ctx, poll); err != nil {
			return nil, err
		}
	}
}

func (i *Installer) verifyAssetReadback(ctx context.Context, config, secret *unstructured.Unstructured) error {
	data, _, _ := unstructured.NestedStringMap(config.Object, "data")
	raw, found := data["readback.json"]
	if !found || len(data) != 1 {
		return errors.New("readback ConfigMap has no readback.json key")
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return fmt.Errorf("decode readback.json: %w", err)
	}
	if number, _ := decoded["schemaVersion"].(float64); int(number) != 1 {
		return errors.New("readback.json schemaVersion is not 1")
	}
	secretEntry, _ := decoded["secret"].(map[string]any)
	if stringField(secretEntry, "uid") != string(secret.GetUID()) || stringField(secretEntry, "resourceVersion") != secret.GetResourceVersion() {
		return errors.New("readback Secret UID/resourceVersion does not match the live Secret")
	}
	annotations := secret.GetAnnotations()
	if stringField(secretEntry, "asset-cert-version") != annotations[AssetCertVersionAnnotation] || stringField(secretEntry, "asset-ca-version") != annotations[AssetCAVersionAnnotation] {
		return errors.New("readback asset versions do not match the live Secret")
	}
	pods, _ := decoded["bffPods"].([]any)
	if len(pods) == 0 {
		return errors.New("readback proves no ready BFF Pod")
	}
	for _, rawPod := range pods {
		entry, _ := rawPod.(map[string]any)
		uid := stringField(entry, "uid")
		container := stringField(entry, "container")
		mountPath := stringField(entry, "mountPath")
		if uid == "" || container == "" || mountPath != AssetTLSMountPath {
			return errors.New("readback BFF Pod entry is incomplete or has the wrong mount path")
		}
		filenames := stringSliceField(entry, "filenames")
		sort.Strings(filenames)
		if strings.Join(filenames, ",") != "ca.crt,tls.crt,tls.key" {
			return errors.New("readback BFF Pod file set is not exactly tls.crt, tls.key, ca.crt")
		}
		podList, err := i.config.Kube.CoreV1().Pods(i.plan.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list BFF Pods: %w", err)
		}
		var pod *corev1.Pod
		for index := range podList.Items {
			if string(podList.Items[index].UID) == uid {
				pod = &podList.Items[index]
				break
			}
		}
		if pod == nil {
			return errors.New("readback BFF Pod is not a live Pod with that UID")
		}
		if !assetPodReady(pod) {
			return errors.New("readback BFF Pod is not ready")
		}
		foundContainer := false
		for _, item := range pod.Spec.Containers {
			if item.Name == container {
				foundContainer = true
			}
		}
		if !foundContainer {
			return errors.New("readback BFF container is absent from its Pod")
		}
	}
	return nil
}

func (i *Installer) commitAssetRoute(ctx context.Context, material generatedAssetMaterial) error {
	desired := map[string]string{
		windowrouting.AssetUpstreamKey:   "https://" + AssetServiceName + "." + i.plan.Namespace + ".svc.cluster.local:8443",
		windowrouting.AssetUpstreamCAKey: string(material.caPEM),
	}
	desiredAnnotations := map[string]string{
		AssetUpstreamVersionAnnotation: hashBytes([]byte(desired[windowrouting.AssetUpstreamKey] + "|" + material.certVersion)),
		AssetCAVersionAnnotation:       material.caVersion,
	}
	resource := i.config.Dynamic.Resource(stateConfigMapGVR).Namespace(i.plan.Namespace)
	desired[windowrouting.IngressClassNameKey] = i.store.Operation.TLSDelivery.PreviousRoute.Data[windowrouting.IngressClassNameKey]
	desired[windowrouting.IngressProfilesKey] = i.store.Operation.TLSDelivery.PreviousRoute.Data[windowrouting.IngressProfilesKey]
	desiredAnnotations[AssetIngressConfigVersionAnnotation] = hashBytes([]byte(desired[windowrouting.IngressClassNameKey] + desired[windowrouting.IngressProfilesKey]))
	var updated *unstructured.Unstructured
	for attempt := 0; attempt < 3; attempt++ {
		live, err := resource.Get(ctx, WindowRoutingConfigMap, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read route ConfigMap before CAS: %w", err)
		}
		next := live.DeepCopy()
		data, _, _ := unstructured.NestedStringMap(next.Object, "data")
		if data == nil {
			data = map[string]string{}
		}
		for key, value := range desired {
			if value == "" {
				delete(data, key)
			} else {
				data[key] = value
			}
		}
		_ = unstructured.SetNestedStringMap(next.Object, data, "data")
		annotations := map[string]string{}
		for key, value := range next.GetAnnotations() {
			annotations[key] = value
		}
		for key, value := range desiredAnnotations {
			annotations[key] = value
		}
		next.SetAnnotations(annotations)
		updated, err = resource.Update(ctx, next, metav1.UpdateOptions{FieldManager: "kos-installer"})
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("CAS update route ConfigMap: %w", err)
		}
		break
	}
	if updated == nil {
		return errors.New("route ConfigMap CAS update did not succeed")
	}
	readBack, err := resource.Get(ctx, WindowRoutingConfigMap, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read back route ConfigMap: %w", err)
	}
	data, _, _ := unstructured.NestedStringMap(readBack.Object, "data")
	for key, value := range desired {
		if data[key] != value {
			return fmt.Errorf("route ConfigMap field %s does not match the candidate value after CAS", key)
		}
	}
	for key, value := range desiredAnnotations {
		if readBack.GetAnnotations()[key] != value {
			return fmt.Errorf("route ConfigMap annotation %s does not match the candidate value after CAS", key)
		}
	}
	i.store.Operation.TLSDelivery.RouteUID = string(readBack.GetUID())
	i.store.Operation.TLSDelivery.RouteResourceVersion = readBack.GetResourceVersion()
	return nil
}

func mergeStringMap(base map[string]string, overlay map[string]string) map[string]string {
	result := map[string]string{}
	for key, value := range base {
		result[key] = value
	}
	for key, value := range overlay {
		result[key] = value
	}
	return result
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	value, _ := m[key].(string)
	return value
}

func stringSliceField(m map[string]any, key string) []string {
	raw, _ := m[key].([]any)
	result := make([]string, 0, len(raw))
	for _, item := range raw {
		if value, ok := item.(string); ok {
			result = append(result, value)
		}
	}
	return result
}

func assetPodReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == "Ready" {
			return condition.Status == "True"
		}
	}
	return false
}

var _ = dynamic.Interface(nil)
