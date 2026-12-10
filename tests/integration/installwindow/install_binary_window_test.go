// Package installwindow exercises the formal install window through the built
// binary: the command reads the API server's own audit log, keeps the 60 second
// contract value, and every installer write to an unlabelled object fails the
// judgment naming the object and the requester (ADM-AC-9, KOSD-C-15).
package installwindow

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosadm/tests/integration/harness"
	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/markers"
)

const (
	installNamespace = "kos-system"
	windowNamespace  = "default"
)

// binary builds the command once per run.
func binary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kosadm")
	build := exec.Command("go", "build", "-o", path, "./cmd/kosadm")
	build.Dir = harness.RepoRoot(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the command: %v\n%s", err, output)
	}
	return path
}

// kubeconfigFile writes the envtest admin credentials as a kubeconfig.
func kubeconfigFile(t *testing.T, cluster *harness.Cluster) string {
	t.Helper()
	const name = "envtest"
	encoded, err := clientcmd.Write(clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{name: {
			Server:                   cluster.Config.Host,
			CertificateAuthorityData: cluster.Config.CAData,
		}},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{name: {
			ClientCertificateData: cluster.Config.CertData,
			ClientKeyData:         cluster.Config.KeyData,
		}},
		Contexts:       map[string]*clientcmdapi.Context{name: {Cluster: name, AuthInfo: name}},
		CurrentContext: name,
	})
	if err != nil {
		t.Fatalf("render a kubeconfig: %v", err)
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatalf("write the kubeconfig: %v", err)
	}
	return path
}

// nodeAgent marks the agent DaemonSet ready before the run: envtest runs no
// controller, and the installer leaves an existing workload as it is.
func nodeAgent(t *testing.T, cluster *harness.Cluster) {
	t.Helper()
	namespaces := cluster.Dynamic.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"})
	if _, err := namespaces.Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": installNamespace},
	}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("create the installation namespace: %v", err)
	}
	resource := cluster.Dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"}).Namespace(installNamespace)
	agent, err := resource.Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   map[string]any{"name": install.NodeAgentName, "namespace": installNamespace},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": install.NodeAgentName}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": install.NodeAgentName}},
				"spec":     map[string]any{"containers": []any{map[string]any{"name": "agent", "image": "agent"}}},
			},
		},
	}}, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		agent, err = resource.Get(context.Background(), install.NodeAgentName, metav1.GetOptions{})
	}
	if err != nil {
		t.Fatalf("seed the node agent: %v", err)
	}
	generation, _, _ := unstructured.NestedInt64(agent.Object, "metadata", "generation")
	agent.Object["status"] = map[string]any{
		"observedGeneration":     generation,
		"desiredNumberScheduled": int64(1),
		"numberReady":            int64(1),
	}
	if _, err := resource.UpdateStatus(context.Background(), agent, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("mark the node agent ready: %v", err)
	}
}

// command builds the install command for one window.
func command(t *testing.T, bin, kubeconfig, definitions, database, audit string) *exec.Cmd {
	t.Helper()
	return exec.Command(bin, "install",
		"--kubeconfig", kubeconfig,
		"--definitions", definitions,
		"--identity-database", database,
		"--audit-log", audit,
		"--namespace", installNamespace,
		"--application", windowNamespace,
		"--node-agent-timeout", "30s",
		"--settle-timeout", "30s")
}

// TestInstallBinaryWindow__CleanAndVolumeAndExtensionPass pins the formal pass
// cases: the built command measures the API server audit log under the default
// 60 second window and reports passed for a clean cluster and for a cluster
// that receives a reconciled volume and extension.
func TestInstallBinaryWindow__CleanAndVolumeAndExtensionPass(t *testing.T) {
	if testing.Short() {
		t.Skip("the formal window waits the contract value")
	}
	bin := binary(t)
	cluster := harness.StartAudited(t)
	cluster.RegisterNode(t, "db-node", harness.HostShortName(t))
	nodeAgent(t, cluster)
	definitions := harness.CRDDirectory(t)
	kubeconfig := kubeconfigFile(t, cluster)

	for _, name := range []string{"clean", "volume-and-extension"} {
		t.Run(name, func(t *testing.T) {
			if name == "volume-and-extension" {
				seedReconciledVolumeAndApplication(t, cluster)
			}
			database := filepath.Join(t.TempDir(), "kos.db")
			var stdout strings.Builder
			run := command(t, bin, kubeconfig, definitions, database, cluster.AuditLogPath)
			run.Stdout = &stdout
			run.Stderr = &stdout
			if err := run.Run(); err != nil {
				t.Fatalf("install = %v\n%s", err, stdout.String())
			}
			if !strings.Contains(stdout.String(), "Install window: passed") {
				t.Fatalf("output = %s\nwant a passed window", stdout.String())
			}
			if strings.Contains(stdout.String(), "unmeasured") {
				t.Fatalf("output = %s\nwant a measured window", stdout.String())
			}
		})
	}
}

// seedReconciledVolumeAndApplication writes the kernel objects a running
// controller would have settled, with the conditions the window waits for.
func seedReconciledVolumeAndApplication(t *testing.T, cluster *harness.Cluster) {
	t.Helper()
	conditions := []any{map[string]any{
		"type": "Reconciled", "status": "True",
		"reason": "Settled", "message": "the controller finished the object",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	}}
	volume := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "Volume",
		"metadata": map[string]any{
			"name": "data", "namespace": windowNamespace,
			"labels": map[string]any{markers.ManagedBy: "kosd"},
		},
		"spec":   map[string]any{"mobility": "node-local"},
		"status": map[string]any{"node": "db-node", "conditions": conditions},
	}}
	cluster.Create(t, volume)
	application := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/v1beta1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name": "shop", "namespace": windowNamespace,
			"labels": map[string]any{markers.ManagedBy: "kosd"},
		},
		"spec":   map[string]any{"namespace": windowNamespace, "volumes": []any{"data"}},
		"status": map[string]any{"conditions": conditions},
	}}
	cluster.Create(t, application)
}

// waitStarted waits until the command has opened its window. The test seeds a
// namespace and a workload before the run, so their audit lines predate the
// window; the installer's own service account is the first write only the
// command makes, and every write after it lies inside the window.
func waitStarted(t *testing.T, cluster *harness.Cluster) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		data, err := os.ReadFile(cluster.AuditLogPath)
		if err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.Contains(line, `"resource":"serviceaccounts"`) &&
					strings.Contains(line, `"namespace":"kos-system"`) &&
					strings.Contains(line, `"verb":"create"`) {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the install never opened its window")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestInstallBinaryWindow__InstallerWritesFailNamingObjectAndRequester pins the
// three negative cases through the built command: a create, update and delete
// the installation identity performs in kube-system each fails the window and
// the report names the object and the requester.
func TestInstallBinaryWindow__InstallerWritesFailNamingObjectAndRequester(t *testing.T) {
	bin := binary(t)
	windowObject := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	const name = "installer-write"

	for _, verb := range []string{"create", "update", "delete"} {
		t.Run(verb, func(t *testing.T) {
			cluster := harness.StartAudited(t)
			cluster.RegisterNode(t, "db-node", harness.HostShortName(t))
			nodeAgent(t, cluster)
			definitions := harness.CRDDirectory(t)
			kubeconfig := kubeconfigFile(t, cluster)
			if verb != "create" {
				if _, err := cluster.Dynamic.Resource(windowObject).Namespace("kube-system").
					Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
						"apiVersion": "v1", "kind": "ConfigMap",
						"metadata": map[string]any{"name": name, "namespace": "kube-system"},
					}}, metav1.CreateOptions{}); err != nil {
					t.Fatalf("seed the object: %v", err)
				}
			}
			database := filepath.Join(t.TempDir(), "kos.db")
			var stdout strings.Builder
			run := command(t, bin, kubeconfig, definitions, database, cluster.AuditLogPath)
			run.Stdout = &stdout
			run.Stderr = &stdout
			if err := run.Start(); err != nil {
				t.Fatalf("start the command: %v", err)
			}
			waitStarted(t, cluster)
			var err error
			switch verb {
			case "create":
				_, err = cluster.Dynamic.Resource(windowObject).Namespace("kube-system").
					Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
						"apiVersion": "v1", "kind": "ConfigMap",
						"metadata": map[string]any{"name": name, "namespace": "kube-system"},
					}}, metav1.CreateOptions{})
			case "update":
				object, getErr := cluster.Dynamic.Resource(windowObject).Namespace("kube-system").
					Get(context.Background(), name, metav1.GetOptions{})
				if getErr != nil {
					t.Fatalf("read the object: %v", getErr)
				}
				object.Object["data"] = map[string]any{"origin": "installer"}
				_, err = cluster.Dynamic.Resource(windowObject).Namespace("kube-system").
					Update(context.Background(), object, metav1.UpdateOptions{})
			default:
				err = cluster.Dynamic.Resource(windowObject).Namespace("kube-system").
					Delete(context.Background(), name, metav1.DeleteOptions{})
			}
			if err != nil {
				t.Fatalf("perform the %s: %v", verb, err)
			}
			if err := run.Wait(); err != nil {
				t.Fatalf("install = %v\n%s", err, stdout.String())
			}
			if !strings.Contains(stdout.String(), "Install window: failed: 1 violation(s)") {
				t.Fatalf("output = %s\nwant one violation", stdout.String())
			}
			violation := stdout.String()
			if !strings.Contains(violation, "ConfigMap") || !strings.Contains(violation, "kube-system") ||
				!strings.Contains(violation, name) {
				t.Fatalf("output = %s\nwant the object named", violation)
			}
			// The window must name this subtest's own verb: a create judged as
			// a delete proves the wrong write was audited.
			if want := verb + ` by "admin"`; !strings.Contains(violation, want) {
				t.Fatalf("output = %s\nwant %q: the audited verb and its requester", violation, want)
			}
		})
	}
}
