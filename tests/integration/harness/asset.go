package harness

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/tsic404/kosadm/pkg/install"
)

// ServeAssetReadback stands in for the dashboard BFF envtest does not run: it
// creates one ready BFF Pod and publishes the readback ConfigMap once the
// installation has delivered the asset TLS Secret.
func (c *Cluster) ServeAssetReadback(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		written := ""
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			secret, err := c.Kube.CoreV1().Secrets(install.DefaultNamespace).Get(ctx, install.AssetTLSSecretName, metav1.GetOptions{})
			if err != nil {
				continue
			}
			key := string(secret.UID) + "/" + secret.ResourceVersion
			if key == written {
				continue
			}
			pod, err := c.ensureAssetPod(ctx)
			if err != nil {
				continue
			}
			payload, err := json.Marshal(map[string]any{
				"schemaVersion": 1,
				"secret": map[string]any{
					"uid":                string(secret.UID),
					"resourceVersion":    secret.ResourceVersion,
					"asset-cert-version": secret.Annotations[install.AssetCertVersionAnnotation],
					"asset-ca-version":   secret.Annotations[install.AssetCAVersionAnnotation],
				},
				"bffPods": []any{map[string]any{
					"uid": string(pod.UID), "container": "kos-dashboard-bff",
					"mountPath": install.AssetTLSMountPath,
					"filenames": []string{"tls.crt", "tls.key", "ca.crt"},
				}},
				"generatedAt": time.Now().UTC().Format(time.RFC3339),
			})
			if err != nil {
				continue
			}
			config := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: install.AssetReadbackConfigMap, Namespace: install.DefaultNamespace},
				Data:       map[string]string{"readback.json": string(payload)},
			}
			current, err := c.Kube.CoreV1().ConfigMaps(install.DefaultNamespace).Get(ctx, install.AssetReadbackConfigMap, metav1.GetOptions{})
			switch {
			case apierrors.IsNotFound(err):
				_, err = c.Kube.CoreV1().ConfigMaps(install.DefaultNamespace).Create(ctx, config, metav1.CreateOptions{})
			case err == nil:
				config.ResourceVersion = current.ResourceVersion
				_, err = c.Kube.CoreV1().ConfigMaps(install.DefaultNamespace).Update(ctx, config, metav1.UpdateOptions{})
			}
			if err == nil {
				written = key
			}
		}
	}()
}

func (c *Cluster) ensureAssetPod(ctx context.Context) (*corev1.Pod, error) {
	const name = "kos-dashboard-bff"
	accounts := c.Kube.CoreV1().ServiceAccounts(install.DefaultNamespace)
	if _, err := accounts.Get(ctx, "default", metav1.GetOptions{}); apierrors.IsNotFound(err) {
		if _, err := accounts.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: install.DefaultNamespace}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	pods := c.Kube.CoreV1().Pods(install.DefaultNamespace)
	pod, err := pods.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		pod, err = pods.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: install.DefaultNamespace},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "kos-dashboard-bff", Image: "kos-dashboard-bff",
			}}},
		}, metav1.CreateOptions{})
	}
	if err != nil {
		return nil, err
	}
	ready := false
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	if ready {
		return pod, nil
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	return pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
}
