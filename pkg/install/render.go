package install

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tsic404/kosd/api"
	"github.com/tsic404/kosd/pkg/credential"
	"github.com/tsic404/kosd/pkg/extension"
	"github.com/tsic404/kosd/pkg/markers"
	"github.com/tsic404/kosd/pkg/windowverification"
	"github.com/tsic404/kosd/pkg/write"

	"github.com/tsic404/kosadm/pkg/previewkeys"
)

// Document is one rendered object and the resource the install writes it
// through.
type Document struct {
	// GVR is the resource the object is served under.
	GVR schema.GroupVersionResource
	// Object is the manifest.
	Object *unstructured.Unstructured
}

// Render turns a plan into the manifests an installation writes into the
// cluster it reconciles (C-54). Object definitions are not rendered here: the
// release ships them as generated CRD manifests and install applies those
// unchanged, so the definitions cannot drift from the API types they describe.
//
// The node agent is rendered for every form into the managed cluster, where the
// nodes are, so the external form delivers it there too. What the external form
// keeps off the managed cluster is the control-plane workload, its service, its
// identity and the credential: those live on the control-plane side
// (RenderControlPlane).
func Render(plan Plan) ([]Document, error) {
	plan, err := plan.Normalize()
	if err != nil {
		return nil, err
	}
	labels := map[string]any{markers.ManagedBy: write.ManagedByValue}
	documents := []Document{
		{
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "namespaces"},
			Object: object("v1", "Namespace", plan.Namespace, "", map[string]any{
				"metadata": map[string]any{"labels": labels},
			}),
		},
		{
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"},
			Object: object("v1", "ServiceAccount", ControlPlaneServiceAccount, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
			}),
		},
		{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
			Object: clusterRole(plan, labels),
		},
		{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
			Object: clusterRoleBinding(plan, labels),
		},
	}
	for _, namespace := range grantNamespaces(plan) {
		documents = append(documents, Document{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
			Object: namespaceRole(plan, namespace, labels),
		})
		documents = append(documents, Document{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
			Object: namespaceRoleBinding(plan, namespace, labels),
		})
	}
	if plan.Mode != ModeExternal {
		// The origin registry and routing document live in the KOS namespace;
		// the external form leaves private routing and asset material out of the
		// managed cluster (ADM-C-54, ADM-C-77).
		documents = append(documents, windowConfigMapDocuments(plan, labels)...)
		documents = append(documents, originIdentityDocuments(plan, labels)...)
		documents = append(documents, assetReadbackDocuments(plan, labels)...)
	}
	// Every form delivers the per-node agent into the cluster it reconciles:
	// the agent runs where the nodes are, which is the managed cluster even
	// when the control plane runs elsewhere (C-54).
	documents = append(documents, nodeAgentDocuments(plan, labels)...)
	// The private entry is rendered wherever the control plane runs it: the
	// external form keeps its control plane in another cluster and reports
	// every declared controller unsupported (ADR-049, KOSD-C-106). The entry
	// material exists before any backend does, because the control plane
	// mounts it before the first late backend appears (KOSD-C-116).
	if plan.Mode != ModeExternal {
		entryDocuments, err := controllerEntryDocuments(plan)
		if err != nil {
			return nil, err
		}
		documents = append(documents, entryDocuments...)
	}
	// The external form keeps the control plane in a separate cluster; the
	// installation identity has no client to the managed cluster's role, so
	// the read-grant controller is rendered only in the single-cluster forms
	// (ADR-046 scopes that form out).
	if plan.Mode != ModeExternal {
		documents = append(documents, controlPlaneDocuments(plan, labels)...)
		documents = append(documents, readGrantControllerDocuments(plan, labels)...)
		documents = append(documents, writeExecutorDocuments(plan, labels)...)
	}
	documents = sortedDocuments(documents)
	return documents, nil
}

// RenderControlPlane turns an external-form plan into the manifests the
// control-plane cluster holds (C-54): its own namespace, the ServiceAccount the
// workload runs as, the workload and its service. The credential to the managed
// cluster is written by the install run, because only the run can mint it.
//
// The cluster also holds the control-plane identity's namespaced Role and
// RoleBinding. The external form keeps the preview key ring in this cluster
// (KOSD-C-140), so the replicas that run here need their own read grant. That
// hosting Role is rendered separately from the in-cluster one: it reads the
// ring by name and holds no credential-record grant, because the hosting
// identity never talks to the credential records.
func RenderControlPlane(plan Plan) ([]Document, error) {
	plan, err := plan.Normalize()
	if err != nil {
		return nil, err
	}
	if plan.Mode != ModeExternal {
		return nil, fmt.Errorf("install form %q keeps its control plane in the cluster it reconciles", plan.Mode)
	}
	labels := map[string]any{markers.ManagedBy: write.ManagedByValue}
	documents := []Document{
		{
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "namespaces"},
			Object: object("v1", "Namespace", plan.Namespace, "", map[string]any{
				"metadata": map[string]any{"labels": labels},
			}),
		},
		{
			// The workload names this identity; ServiceAccount admission
			// refuses a pod whose account does not exist, so the control-plane
			// cluster has to hold it too (C-54).
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"},
			Object: object("v1", "ServiceAccount", ControlPlaneServiceAccount, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
			}),
		},
	}
	documents = append(documents, controlPlaneDocuments(plan, labels)...)
	documents = append(documents,
		Document{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
			Object: hostingNamespaceRole(plan, labels),
		},
		Document{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
			Object: namespaceRoleBinding(plan, plan.Namespace, labels),
		},
	)
	return sortedDocuments(documents), nil
}

// controlPlaneDocuments renders the workload and the service that serves the
// API, wherever the plan puts them.
func controlPlaneDocuments(plan Plan, labels map[string]any) []Document {
	return []Document{
		{
			GVR:    schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			Object: controlPlaneDeployment(plan, labels),
		},
		{
			GVR:    schema.GroupVersionResource{Version: "v1", Resource: "services"},
			Object: controlPlaneService(plan, labels),
		},
	}
}

// readGrantControllerDocuments renders the installation's controller. The
// kernel publishes the groups it serves as a namespaced ConfigMap; this
// controller runs as the installation, writes the object definitions the
// installed components declare and writes the control plane's cluster-scoped
// read grant (ADR-046, KOSD-C-04, KOSD-C-19, KOSD-C-79). It is separate from
// the control plane: the control-plane identity never writes the grant or a
// definition, and a component loaded after the installation is defined and
// authorized without another installer run.
func readGrantControllerDocuments(plan Plan, labels map[string]any) []Document {
	return []Document{
		{
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"},
			Object: object("v1", "ServiceAccount", InstallerServiceAccount, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
			}),
		},
		{
			GVR: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
			Object: object("rbac.authorization.k8s.io/v1", "ClusterRole", InstallerServiceAccount, "", map[string]any{
				"metadata": map[string]any{"labels": labels},
				"rules": []any{
					map[string]any{
						"apiGroups":     []any{"rbac.authorization.k8s.io"},
						"resources":     []any{"clusterroles"},
						"resourceNames": []any{ControlPlaneName},
						"verbs":         []any{"get", "update", "patch", "escalate"},
					},
					// The installation is the writer of the extension object
					// definitions (ADR-046); the control-plane identity gains no
					// cluster-scoped write (KOSD-C-04).
					rule([]string{"apiextensions.k8s.io"}, []string{"customresourcedefinitions"}, []string{"get", "list", "watch", "create", "update", "patch"}),
					// The definitions come from the packages the installed
					// components name, so the controller reads their declarations.
					rule([]string{api.Group}, []string{"systemcomponents"}, []string{"get", "list", "watch"}),
					// The installation also writes the dedicated user-write
					// grants each install instance needs (ADR-048,
					// KOSD-C-103). The API server refuses a role that grants
					// what its writer does not hold unless that writer has
					// escalate on the role; bind is the same shape for the
					// binding. Neither rule gives the installation the
					// extension write itself, and the control plane identity
					// gains no such rule.
					// bind and escalate are judged on the role a binding
					// references, never on the binding itself (ADR-051,
					// KOSD-C-115), so the two binding rules carry neither.
					rule([]string{"rbac.authorization.k8s.io"}, []string{"clusterroles"},
						[]string{"get", "list", "watch", "create", "update", "patch", "delete", "bind", "escalate"}),
					rule([]string{"rbac.authorization.k8s.io"}, []string{"clusterrolebindings"},
						[]string{"get", "list", "watch", "create", "update", "patch", "delete"}),
					rule([]string{"rbac.authorization.k8s.io"}, []string{"roles"},
						[]string{"get", "list", "watch", "create", "update", "patch", "delete", "bind", "escalate"}),
					rule([]string{"rbac.authorization.k8s.io"}, []string{"rolebindings"},
						[]string{"get", "list", "watch", "create", "update", "patch", "delete"}),
					// The installation checks a backend account's effective
					// permissions before it registers the backend, and the kernel
					// reports the controller ready only when they cover the
					// declaration (KOSD-C-107, KOSD-C-110).
					rule([]string{"authorization.k8s.io"}, []string{"subjectaccessreviews"}, []string{"create"}),
				},
			}),
		},
		{
			GVR: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
			Object: object("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", InstallerServiceAccount, "", map[string]any{
				"metadata": map[string]any{"labels": labels},
				"roleRef": map[string]any{
					"apiGroup": "rbac.authorization.k8s.io",
					"kind":     "ClusterRole",
					"name":     InstallerServiceAccount,
				},
				"subjects": []any{map[string]any{
					"kind":      "ServiceAccount",
					"name":      InstallerServiceAccount,
					"namespace": plan.Namespace,
				}},
			}),
		},
		{
			GVR: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
			Object: object("rbac.authorization.k8s.io/v1", "Role", InstallerServiceAccount, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
				// The installation identity applies the controller backends it
				// renders into its own namespace (ADR-051, KOSD-C-115). The
				// namespace scopes every rule below; namespaced classes get
				// their Role in the approved namespaces from the cluster-scoped
				// rule above.
				"rules": []any{
					// Three documents, read and written by name. The handoff the
					// read-grant controller reads is one of them, so no rule
					// grants list or watch over the namespace's ConfigMaps.
					namedRule([]string{""}, []string{"configmaps"}, []string{"get", "update", "patch"},
						[]string{ControllerRuntimeConfigMap, CredentialBindingConfigMap, extension.ReadGroupsConfigMap}),
					rule([]string{""}, []string{"services", "serviceaccounts"}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
					// No list or watch on Secrets: the installation reads and
					// deletes the certificates it issued by name (ADR-051).
					rule([]string{""}, []string{"secrets"}, []string{"get", "create", "update", "patch", "delete"}),
					rule([]string{"apps"}, []string{"deployments"}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
				},
			}),
		},
		{
			GVR: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
			Object: object("rbac.authorization.k8s.io/v1", "RoleBinding", InstallerServiceAccount, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
				"roleRef": map[string]any{
					"apiGroup": "rbac.authorization.k8s.io",
					"kind":     "Role",
					"name":     InstallerServiceAccount,
				},
				"subjects": []any{map[string]any{
					"kind":      "ServiceAccount",
					"name":      InstallerServiceAccount,
					"namespace": plan.Namespace,
				}},
			}),
		},
		{
			GVR:    schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			Object: readGrantControllerDeployment(plan, labels),
		},
	}
}

// readGrantControllerDeployment runs the control-plane image in the authorize
// mode. The image carries the controller; the service account carries the
// definition and grant writes, and the package directory is mounted read-only
// because the definitions are built from the installed components' packages
// (ADR-046).
func readGrantControllerDeployment(plan Plan, labels map[string]any) *unstructured.Unstructured {
	selector := map[string]any{"app": InstallerServiceAccount}
	return object("apps/v1", "Deployment", InstallerServiceAccount, plan.Namespace, map[string]any{
		"metadata": map[string]any{"labels": labels},
		"spec": map[string]any{
			"replicas": int64(1),
			// A replacement stops the old authorize-reads workload before the
			// new one starts (KOSD-C-111, KOSD-C-127).
			"strategy": map[string]any{"type": "Recreate"},
			"selector": map[string]any{"matchLabels": selector},
			"template": map[string]any{
				"metadata": map[string]any{"labels": selector},
				"spec": map[string]any{
					"serviceAccountName": InstallerServiceAccount,
					"containers": []any{map[string]any{
						"name":    InstallerServiceAccount,
						"image":   plan.Image,
						"command": []any{"/usr/local/bin/kos-control-plane", "authorize-reads"},
						"args":    installerArguments(plan),
						"volumeMounts": []any{map[string]any{
							"name": PackageVolume, "mountPath": PackageDirectory, "readOnly": true,
						}},
					}},
					"volumes": []any{map[string]any{
						"name": PackageVolume,
						"hostPath": map[string]any{
							"path": PackageDirectory,
							"type": "DirectoryOrCreate",
						},
					}},
				},
			},
		},
	})
}

// grantNamespaces lists the namespaces the installation may write namespaced
// permissions in: its own and the namespaces the applications declared. C-04
// allocates that write, and the granted role is bound to the control-plane
// identity only, so it never carries cluster-scoped rights.
func grantNamespaces(plan Plan) []string {
	namespaces := append([]string{plan.Namespace}, plan.Applications...)
	sort.Strings(namespaces)
	return namespaces
}

// sortedDocuments orders by render order, then namespace and name, so the
// output is deterministic.
func sortedDocuments(documents []Document) []Document {
	sort.SliceStable(documents, func(left, right int) bool {
		if renderOrder(documents[left]) != renderOrder(documents[right]) {
			return renderOrder(documents[left]) < renderOrder(documents[right])
		}
		if documents[left].Object.GetNamespace() != documents[right].Object.GetNamespace() {
			return documents[left].Object.GetNamespace() < documents[right].Object.GetNamespace()
		}
		return documents[left].Object.GetName() < documents[right].Object.GetName()
	})
	return documents
}

// renderOrder keeps namespaces and permissions ahead of the workload, so an
// interrupted install never leaves a deployment whose namespace is missing.
func renderOrder(document Document) int {
	switch document.GVR.Resource {
	case "namespaces":
		return 0
	case "serviceaccounts":
		return 1
	case "clusterroles":
		return 2
	case "clusterrolebindings":
		return 3
	case "roles":
		return 4
	case "rolebindings":
		return 5
	case "deployments", "daemonsets":
		return 6
	default:
		return 7
	}
}

// object builds a document around metadata and the fields a caller adds.
func object(apiVersion, kind, name, namespace string, fields map[string]any) *unstructured.Unstructured {
	manifest := map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
	}
	metadata := map[string]any{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	manifest["metadata"] = metadata
	for key, value := range fields {
		if key == "metadata" {
			for metadataKey, metadataValue := range value.(map[string]any) {
				metadata[metadataKey] = metadataValue
			}
			continue
		}
		manifest[key] = value
	}
	return &unstructured.Unstructured{Object: manifest}
}

// clusterRole grants the control plane its cluster-scoped reach: the kernel
// objects it reconciles and read access to the cluster facts a projection
// shows. Cluster-scoped writes belong to the install path, never to the
// control plane (C-04), with one exception: the reference gate. Its single
// validating webhook configuration is created once the gate is ready and
// removed before the gate stops, so the process that runs the gate has to
// write it (KOSD-C-97, KOSD-C-98, KOSD-C-99). The grant is exactly that one
// resource; no other cluster-scoped object, and no mutating or conversion
// configuration, comes with it. Events are cluster-wide because the overview
// and detail pages read them across namespaces (C-64); services and ingresses
// are cluster-wide because the endpoint reconciler's startup rebuild lists
// every route object to release the ones a removed endpoint left behind
// (C-43, C-44).
func clusterRole(plan Plan, labels map[string]any) *unstructured.Unstructured {
	rules := []any{
		rule([]string{api.Group}, []string{"*"}, []string{"*"}),
		rule([]string{""}, []string{
			"events", "namespaces", "nodes", "persistentvolumes", "serviceaccounts", "services",
		}, []string{"get", "list", "watch"}),
		rule([]string{"apiextensions.k8s.io"}, []string{"customresourcedefinitions"}, []string{"get", "list", "watch"}),
		rule([]string{"storage.k8s.io"}, []string{"storageclasses"}, []string{"get", "list", "watch"}),
		rule([]string{"networking.k8s.io"}, []string{"ingressclasses", "ingresses"}, []string{"get", "list", "watch"}),
		rule([]string{"rbac.authorization.k8s.io"}, []string{"clusterroles", "clusterrolebindings"}, []string{"get", "list", "watch"}),
		// The reference gate: the control plane writes the admission
		// configuration that orders reference introduction when the gate
		// becomes ready and stops (KOSD-C-97, KOSD-C-98, KOSD-C-99).
		rule([]string{"admissionregistration.k8s.io"}, []string{"validatingwebhookconfigurations"},
			[]string{"get", "list", "watch", "create", "update", "patch", "delete"}),
	}
	if len(plan.ExtensionGroups) > 0 {
		// The installation is the only writer of the extension read grant;
		// the control plane gets reads on exactly the groups the installed
		// classes declare (KOSD-C-04, KOSD-C-79).
		rules = append(rules, rule(plan.ExtensionGroups, []string{"*"}, []string{"get", "list", "watch"}))
	}
	return object("rbac.authorization.k8s.io/v1", "ClusterRole", ControlPlaneName, "", map[string]any{
		"metadata": map[string]any{"labels": labels},
		"rules":    rules,
	})
}

// namespaceRole grants the control plane the namespaced writes C-04 allocates
// to its reconcilers inside one granted namespace: rendered workloads,
// ServiceAccounts, the Roles and RoleBindings they render, the route objects,
// claims, action records and backups. It never grants
// cluster-scoped kinds, because a Role cannot, and it is bound only to the
// control-plane identity.
func namespaceRole(plan Plan, namespace string, labels map[string]any) *unstructured.Unstructured {
	return namespaceRoleWith(plan, namespace, labels, false)
}

// hostingNamespaceRole renders the control-plane Role of the cluster that
// hosts the external control plane. Its identity reads the preview key ring
// by name (KOSD-C-140) and nothing else in Secrets: the credential records are
// read and written through the managed-cluster identity, so the hosting Role
// carries neither get nor update nor patch on them.
func hostingNamespaceRole(plan Plan, labels map[string]any) *unstructured.Unstructured {
	return namespaceRoleWith(plan, plan.Namespace, labels, true)
}

func namespaceRoleWith(plan Plan, namespace string, labels map[string]any, hosting bool) *unstructured.Unstructured {
	rules := []any{
		rule([]string{""}, []string{
			"configmaps", "endpoints", "events", "persistentvolumeclaims", "pods", "pods/log",
			"serviceaccounts", "services",
		}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
		// The terminal executor opens a session into one container through
		// the exec subresource (ADR-043); that subresource needs its own
		// grant, and a session only creates one (KOSD-C-90).
		rule([]string{""}, []string{"pods/exec"}, []string{"create"}),
		rule([]string{"apps"}, []string{"deployments", "statefulsets", "daemonsets", "replicasets"}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
		rule([]string{"batch"}, []string{"jobs", "cronjobs"}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
		rule([]string{"networking.k8s.io"}, []string{"ingresses"}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
		rule([]string{"discovery.k8s.io"}, []string{"endpointslices"}, []string{"get", "list", "watch"}),
		rule([]string{"policy"}, []string{"poddisruptionbudgets"}, []string{"get", "list", "watch"}),
		rule([]string{""}, []string{"limitranges"}, []string{"get", "list", "watch"}),
		rule([]string{"rbac.authorization.k8s.io"}, []string{"roles", "rolebindings"}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
	}
	if namespace == plan.Namespace {
		// The runtime origin identity is split into its own ServiceAccount
		// (KOSD-C-115); this role keeps only read access to the routing
		// document, which the observer consumes (KOSD-C-130).
		rules = append(rules,
			namedRule([]string{""}, []string{"configmaps"}, []string{"get"}, []string{WindowRoutingConfigMap}),
		)
		// The control-plane replicas read the installation's preview key ring
		// by name and their own credentials, and write only the two named
		// records they own here (KOSD-C-140, KOSD-C-14, KOSD-C-114). RBAC
		// cannot restrict create by resource name, and create on any Secret
		// would let a replica provision a missing key ring, so no create is
		// granted: the installer pre-creates the two credential records and is
		// the only provisioner of the ring.
		rules = append(rules,
			namedRule([]string{""}, []string{"secrets"}, []string{"get"},
				[]string{previewkeys.SecretName}),
		)
		if !hosting {
			rules = append(rules,
				namedRule([]string{""}, []string{"secrets"}, []string{"get", "update", "patch"},
					[]string{credential.CredentialSecret, credential.AttemptLedger}),
			)
		}
	} else {
		// The application reconciler renders every object of a declared
		// namespace, Secrets included (KOSD-C-04).
		rules = append(rules,
			rule([]string{""}, []string{"secrets"}, []string{"get", "list", "watch", "create", "update", "patch", "delete"}),
		)
	}
	return object("rbac.authorization.k8s.io/v1", "Role", ControlPlaneName, namespace, map[string]any{
		"metadata": map[string]any{"labels": labels},
		"rules":    rules,
	})
}

// namespaceRoleBinding binds the control plane identity to its namespaced role.
func namespaceRoleBinding(plan Plan, namespace string, labels map[string]any) *unstructured.Unstructured {
	return object("rbac.authorization.k8s.io/v1", "RoleBinding", ControlPlaneName, namespace, map[string]any{
		"metadata": map[string]any{"labels": labels},
		"roleRef": map[string]any{
			"apiGroup": "rbac.authorization.k8s.io",
			"kind":     "Role",
			"name":     ControlPlaneName,
		},
		"subjects": []any{map[string]any{
			"kind":      "ServiceAccount",
			"name":      ControlPlaneServiceAccount,
			"namespace": plan.Namespace,
		}},
	})
}

// rule builds one policy rule.
func rule(groups, resources, verbs []string) map[string]any {
	return map[string]any{"apiGroups": anySlice(groups), "resources": anySlice(resources), "verbs": anySlice(verbs)}
}

// namedRule is rule restricted to the given object names. An API server cannot
// authorize a named request by label, so the names are the boundary.
func namedRule(groups, resources, verbs, names []string) map[string]any {
	built := rule(groups, resources, verbs)
	built["resourceNames"] = anySlice(names)
	return built
}

// anySlice converts a string slice to the []any an unstructured object holds.
func anySlice(values []string) []any {
	converted := make([]any, 0, len(values))
	for _, value := range values {
		converted = append(converted, value)
	}
	return converted
}

// clusterRoleBinding binds the control plane identity to its role.
func clusterRoleBinding(plan Plan, labels map[string]any) *unstructured.Unstructured {
	return object("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", ControlPlaneName, "", map[string]any{
		"metadata": map[string]any{"labels": labels},
		"roleRef": map[string]any{
			"apiGroup": "rbac.authorization.k8s.io",
			"kind":     "ClusterRole",
			"name":     ControlPlaneName,
		},
		"subjects": []any{map[string]any{
			"kind":      "ServiceAccount",
			"name":      ControlPlaneServiceAccount,
			"namespace": plan.Namespace,
		}},
	})
}

// controlPlaneDeployment renders the single control-plane replica. C-54 and
// F13 permit no second replica, so the count is not a plan value. The external
// form mounts the credential to the managed cluster: the secret is written by
// the install run and never leaves the control-plane cluster (C-14). Every form
// mounts the package directory, so an operator delivers an extension artifact
// by dropping it on the host (C-17), and the audit directory, because the
// process reads the API server's audit log beside the database.
//
// An installation that seeded a database mounts that file's directory: the
// process serves the file the install wrote, so the credential it prints signs
// in (C-54, C-63). That mount is a hostPath, which reads one node's
// filesystem, so the workload is pinned to the node holding the file. A plan
// that seeded none keeps the image's own database: it renders no delivery, so
// no claim has to be provisioned before the workload can start.
//
// Every form carries the terminal executor and the backup root. ADR-043 puts
// Pod session execution on the control plane, so the workload always names the
// kubernetes executor; the node assertion stays off, because root@node can
// read the control plane's credentials and KOSD-C-93 refuses what it cannot
// isolate. The backup root is another hostPath: the worker reaches the volume
// data it copies and writes its runs under it, and the init container hands it
// to the account the workload runs as (KOSD-C-41, KOSD-C-42).
func controlPlaneDeployment(plan Plan, labels map[string]any) *unstructured.Unstructured {
	selector := map[string]any{"app": ControlPlaneName}
	mounts := []any{}
	volumes := []any{}
	args := []any{
		"-packages", PackageDirectory,
		"-namespace", plan.Namespace,
		"-webhook-address", ReferenceAdmissionAddress,
		"-webhook-service", plan.Namespace + "/" + ControlPlaneName + ":" + strconv.Itoa(ReferenceAdmissionPort),
		"-audit-log", AuditLogPath,
		"-extension-writer-url", "http://" + WriteExecutorName + "." + plan.Namespace + ".svc:" + strconv.Itoa(WriteExecutorPort),
		// Pod session execution runs on the control plane (ADR-043): without
		// an executor the process answers every session with
		// terminal_executor_unavailable (KOSD-C-90, KOSD-C-93).
		"-terminal-executor", TerminalExecutorKubernetes,
	}
	if plan.Mode == ModeExternal {
		// The process reads its kubeconfig from the -kubeconfig flag and falls
		// back to the control-plane cluster's in-cluster configuration when it
		// is empty, so the external form has to name the mounted credential
		// explicitly; an environment variable alone leaves the workload on the
		// cluster that only schedules it (KOSD-C-54).
		args = append(args, "-kubeconfig", "/etc/kos/managed/"+ManagedCredentialKey)
	}
	// The database mount comes first: its directory may be a parent of the
	// package directory, and a parent mounted after its child would hide it.
	pinnedNode := ""
	if plan.Database != nil {
		directory := filepath.Dir(plan.Database.Path)
		mounts = append(mounts, map[string]any{
			"name":      DatabaseVolume,
			"mountPath": directory,
		})
		volumes = append(volumes, map[string]any{
			"name": DatabaseVolume,
			"hostPath": map[string]any{
				"path": directory,
				"type": "Directory",
			},
		})
		args = append(args, "-database", plan.Database.Path)
		// The hostPath reads the node the pod lands on, so the workload is
		// pinned to the exact node that holds the file. The pin names the node
		// by its identity: a hostname label would break on a node whose name
		// differs from its label, which is exactly the node it must reach.
		pinnedNode = plan.Database.Node
	}
	// The backup root is mounted after the database and before the package
	// directory: the worker reads the volume data under it and writes its runs
	// there, and a root that is a parent of the package directory has to be
	// mounted first for the read-only package mount to stay reachable
	// (KOSD-C-41, KOSD-C-42).
	mounts = append(mounts, map[string]any{
		"name":      BackupVolume,
		"mountPath": plan.BackupRoot,
	})
	volumes = append(volumes, map[string]any{
		"name": BackupVolume,
		"hostPath": map[string]any{
			"path": plan.BackupRoot,
			"type": "DirectoryOrCreate",
		},
	})
	if plan.BackupImage != "" {
		args = append(args, "-backup-image", plan.BackupImage)
	}
	args = append(args, "-backup-root", plan.BackupRoot)
	if plan.Mode != ModeExternal {
		// The private single-use credential entry serves in every single-cluster
		// form: it is the only way a late controller backend reaches the control
		// plane, and the install command pre-creates the material before any
		// backend exists (KOSD-C-112 to KOSD-C-116). The external form runs no
		// backend, so it carries neither the entry nor its material.
		args = append(args,
			"-credential-address", ":"+strconv.Itoa(CredentialPort),
			"-credential-cert-file", "/var/run/kos/credential/tls.crt",
			"-credential-key-file", "/var/run/kos/credential/tls.key",
			"-credential-client-ca-file", "/var/run/kos/credential-ca/ca.crt",
		)
		mounts = append(mounts,
			map[string]any{
				"name":      "credential-server",
				"mountPath": "/var/run/kos/credential",
				"readOnly":  true,
			},
			map[string]any{
				"name":      "credential-client-ca",
				"mountPath": "/var/run/kos/credential-ca",
				"readOnly":  true,
			},
		)
		volumes = append(volumes,
			map[string]any{
				"name": "credential-server",
				"secret": map[string]any{
					"secretName": CredentialServerSecret,
					"items": []any{
						map[string]any{"key": CredentialClientCertKey, "path": "tls.crt"},
						map[string]any{"key": CredentialClientKeyKey, "path": "tls.key"},
					},
				},
			},
			map[string]any{
				"name": "credential-client-ca",
				"secret": map[string]any{
					"secretName": CredentialClientCASecret,
					"items": []any{
						map[string]any{"key": CredentialClientCAKey, "path": "ca.crt"},
					},
				},
			},
		)
		// The private per-request window-token check is separate from the
		// credential channel: its own entry, registration and identity
		// (KOSD-C-131). The external form runs no own backend, so it carries
		// neither the entry nor its material.
		args = append(args,
			"-window-verification-address", ":"+strconv.Itoa(windowverification.Port),
			"-window-verification-cert-file", windowverification.ClientMountPath+"/tls.crt",
			"-window-verification-key-file", windowverification.ClientMountPath+"/tls.key",
			"-window-verification-client-ca-file", "/var/run/kos/window-verification-ca/ca.crt",
		)
		mounts = append(mounts,
			map[string]any{
				"name":      "window-verification-server",
				"mountPath": windowverification.ClientMountPath,
				"readOnly":  true,
			},
			map[string]any{
				"name":      "window-verification-client-ca",
				"mountPath": "/var/run/kos/window-verification-ca",
				"readOnly":  true,
			},
		)
		volumes = append(volumes,
			map[string]any{
				"name": "window-verification-server",
				"secret": map[string]any{
					"secretName": windowverification.ServerSecret,
					"items": []any{
						map[string]any{"key": windowverification.ServerCertKey, "path": "tls.crt"},
						map[string]any{"key": windowverification.ServerKeyKey, "path": "tls.key"},
					},
				},
			},
			map[string]any{
				"name": "window-verification-client-ca",
				"secret": map[string]any{
					"secretName": windowverification.ClientCASecret,
					"items": []any{
						map[string]any{"key": windowverification.ClientCAKey, "path": "ca.crt"},
					},
				},
			},
		)
	}
	mounts = append(mounts,
		map[string]any{
			"name":      PackageVolume,
			"mountPath": PackageDirectory,
			"readOnly":  true,
		},
		map[string]any{
			"name":      AuditVolume,
			"mountPath": AuditDirectory,
			"readOnly":  true,
		},
	)
	volumes = append(volumes,
		map[string]any{
			"name": PackageVolume,
			"hostPath": map[string]any{
				"path": PackageDirectory,
				"type": "DirectoryOrCreate",
			},
		},
		map[string]any{
			"name": AuditVolume,
			"hostPath": map[string]any{
				"path": AuditDirectory,
				"type": "DirectoryOrCreate",
			},
		},
	)
	container := map[string]any{
		"name":  ControlPlaneName,
		"image": plan.Image,
		"ports": []any{
			map[string]any{"containerPort": int64(8080)},
			map[string]any{"containerPort": int64(ReferenceAdmissionPort)},
		},
		"args": args,
	}
	if plan.Database != nil {
		container["securityContext"] = map[string]any{
			"runAsUser":  plan.Database.Owner.UID,
			"runAsGroup": plan.Database.Owner.GID,
		}
	}
	env := []any{}
	if plan.Mode == ModeExternal {
		mounts = append(mounts, map[string]any{
			"name":      "managed-credential",
			"mountPath": "/etc/kos/managed",
			"readOnly":  true,
		})
		env = append(env, map[string]any{
			"name":  "KUBECONFIG",
			"value": "/etc/kos/managed/" + ManagedCredentialKey,
		})
		volumes = append(volumes, map[string]any{
			"name":   "managed-credential",
			"secret": map[string]any{"secretName": ManagedCredentialSecret},
		})
	}
	if plan.ConsoleOrigin != "" {
		env = append(env, map[string]any{
			"name":  ConsoleOriginEnv,
			"value": plan.ConsoleOrigin,
		})
	}
	if len(env) > 0 {
		container["env"] = env
	}
	tokenOwner := fmt.Sprintf("%d:%d", ControlPlaneGroup, ControlPlaneGroup)
	if plan.Database != nil {
		tokenOwner = fmt.Sprintf("%d:%d", plan.Database.Owner.UID, plan.Database.Owner.GID)
	}
	container["volumeMounts"] = mounts
	podSpec := map[string]any{
		"serviceAccountName": ControlPlaneServiceAccount,
		"securityContext":    map[string]any{"fsGroup": ControlPlaneGroup},
		"initContainers": []any{map[string]any{
			// fsGroup does not change a hostPath's owner, so the kubelet would
			// leave the backup directory owned by root, and the unprivileged
			// process could not write a backup run. The init container hands it
			// to the account the workload runs as before it starts
			// (KOSD-C-41).
			"name":  "prepare-host-directories",
			"image": plan.Image,
			"command": []any{"/bin/sh", "-c",
				"mkdir -p " + plan.BackupRoot + " && chown " + tokenOwner + " " + plan.BackupRoot +
					" && chmod 0755 " + plan.BackupRoot},
			"securityContext": map[string]any{"runAsUser": int64(0)},
			"volumeMounts": []any{
				map[string]any{
					"name":      BackupVolume,
					"mountPath": plan.BackupRoot,
				},
			},
		}},
		"containers": []any{container},
		"volumes":    volumes,
	}
	if pinnedNode != "" {
		// A required node affinity selects the node by its name through the
		// scheduler. A nodeName field would bind the pod without the scheduler,
		// and a drain would then evict it and have the replacement placed back
		// on the node being taken out (KOSD-C-65).
		podSpec["affinity"] = map[string]any{
			"nodeAffinity": map[string]any{
				"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
					"nodeSelectorTerms": []any{map[string]any{
						"matchFields": []any{map[string]any{
							"key":      "metadata.name",
							"operator": "In",
							"values":   []any{pinnedNode},
						}},
					}},
				},
			},
		}
	}
	return object("apps/v1", "Deployment", ControlPlaneName, plan.Namespace, map[string]any{
		"metadata": map[string]any{"labels": labels},
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{"matchLabels": selector},
			"strategy": map[string]any{"type": "Recreate"},
			"template": map[string]any{
				"metadata": map[string]any{"labels": selector},
				"spec":     podSpec,
			},
		},
	})
}

// controlPlaneService exposes the control-plane API and its reference admission
// webhook inside the cluster.
func controlPlaneService(plan Plan, labels map[string]any) *unstructured.Unstructured {
	ports := []any{
		map[string]any{
			"name":       "http",
			"port":       int64(8080),
			"targetPort": int64(8080),
		},
		map[string]any{
			"name":       "reference-admission",
			"port":       int64(ReferenceAdmissionPort),
			"targetPort": int64(ReferenceAdmissionPort),
		},
	}
	if plan.Mode != ModeExternal {
		// The private single-use credential entry is reachable in every
		// single-cluster form, because a backend may appear after the install
		// rendered it (KOSD-C-112 to KOSD-C-116). The external form runs no
		// backend and exposes no entry.
		ports = append(ports, map[string]any{
			"name":       "channel-credential",
			"port":       int64(CredentialPort),
			"targetPort": int64(CredentialPort),
		})
		ports = append(ports, map[string]any{
			"name":       "window-verification",
			"port":       int64(windowverification.Port),
			"targetPort": int64(windowverification.Port),
		})
	}
	return object("v1", "Service", ControlPlaneName, plan.Namespace, map[string]any{
		"metadata": map[string]any{"labels": labels},
		"spec": map[string]any{
			"selector": map[string]any{"app": ControlPlaneName},
			"ports":    ports,
		},
	})
}

// nodeAgentDocuments renders the per-node agent the installation delivers
// (C-54): one instance per node, the identity it runs as, and the one class it
// may write. The agent writes the device fact named after its host, so it is
// granted the kernel device class and nothing else.
func nodeAgentDocuments(plan Plan, labels map[string]any) []Document {
	return []Document{
		{
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"},
			Object: object("v1", "ServiceAccount", NodeAgentServiceAccount, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
			}),
		},
		{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
			Object: nodeAgentClusterRole(labels),
		},
		{
			GVR:    schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
			Object: nodeAgentClusterRoleBinding(plan, labels),
		},
		{
			GVR:    schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "daemonsets"},
			Object: nodeAgentDaemonSet(plan, labels),
		},
	}
}

// nodeAgentClusterRole grants the agent its device facts and nothing else: the
// agent writes the NodeDevice named after its host and no other object (C-04,
// C-37). The name rule is the agent's own; RBAC cannot scope a write to one
// object name.
func nodeAgentClusterRole(labels map[string]any) *unstructured.Unstructured {
	return object("rbac.authorization.k8s.io/v1", "ClusterRole", NodeAgentName, "", map[string]any{
		"metadata": map[string]any{"labels": labels},
		"rules": []any{
			rule([]string{api.Group}, []string{"nodedevices"}, []string{"get", "create", "update", "patch"}),
		},
	})
}

// nodeAgentClusterRoleBinding binds the node-agent identity to its role.
func nodeAgentClusterRoleBinding(plan Plan, labels map[string]any) *unstructured.Unstructured {
	return object("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", NodeAgentName, "", map[string]any{
		"metadata": map[string]any{"labels": labels},
		"roleRef": map[string]any{
			"apiGroup": "rbac.authorization.k8s.io",
			"kind":     "ClusterRole",
			"name":     NodeAgentName,
		},
		"subjects": []any{map[string]any{
			"kind":      "ServiceAccount",
			"name":      NodeAgentServiceAccount,
			"namespace": plan.Namespace,
		}},
	})
}

// nodeAgentDaemonSet renders one agent per node. The agent names its device
// fact after the host it runs on, so the pod shares the host network — that is
// what makes os.Hostname report the node's name instead of the pod's — and
// reads the host's device tree read-only. It tolerates every taint, because a
// node without an agent would report no device facts (C-54).
func nodeAgentDaemonSet(plan Plan, labels map[string]any) *unstructured.Unstructured {
	selector := map[string]any{"app": NodeAgentName}
	return object("apps/v1", "DaemonSet", NodeAgentName, plan.Namespace, map[string]any{
		"metadata": map[string]any{"labels": labels},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": selector},
			"template": map[string]any{
				"metadata": map[string]any{"labels": selector},
				"spec": map[string]any{
					"serviceAccountName": NodeAgentServiceAccount,
					"hostNetwork":        true,
					"dnsPolicy":          "ClusterFirstWithHostNet",
					"tolerations":        []any{map[string]any{"operator": "Exists"}},
					"containers": []any{map[string]any{
						"name":  NodeAgentName,
						"image": plan.NodeAgentImage,
						"args":  []any{"-sysfs=/host/sys"},
						"securityContext": map[string]any{
							"readOnlyRootFilesystem":   true,
							"allowPrivilegeEscalation": false,
						},
						"volumeMounts": []any{map[string]any{
							"name":      "sysfs",
							"mountPath": "/host/sys",
							"readOnly":  true,
						}},
					}},
					"volumes": []any{map[string]any{
						"name":     "sysfs",
						"hostPath": map[string]any{"path": "/sys"},
					}},
				},
			},
		},
	})
}

// installerArguments names every approved application namespace so the
// installation's controller scopes the extension write grants to them
// (ADM-C-54, KOSD-C-103).
func installerArguments(plan Plan) []any {
	args := []any{"--namespace", plan.Namespace, "--packages", PackageDirectory,
		"--executor-namespace", plan.Namespace}
	for _, application := range plan.Applications {
		args = append(args, "--application", application)
	}
	if plan.ApprovalArgument != "" {
		args = append(args, "-shared-class-delete-approvals="+plan.ApprovalArgument)
	}
	return args
}

// writeExecutorDocuments renders the independent identity that submits
// extension-class user writes (ADR-048): its account, the two cluster facts it
// reads (the installed components and the caller's token review), the workload
// and the service the control plane calls. The workload reads the control-plane
// database and the package directory read-only: it verifies sessions and
// declarations itself, and it holds no other cluster write.
func writeExecutorDocuments(plan Plan, labels map[string]any) []Document {
	documents := []Document{
		{
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"},
			Object: object("v1", "ServiceAccount", WriteExecutorServiceAccount, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
			}),
		},
		{
			GVR: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
			Object: object("rbac.authorization.k8s.io/v1", "ClusterRole", WriteExecutorServiceAccount, "", map[string]any{
				"metadata": map[string]any{"labels": labels},
				"rules": []any{
					// The executor authenticates the control plane as its caller.
					rule([]string{"authentication.k8s.io"}, []string{"tokenreviews"}, []string{"create"}),
					// It reads the installed components to verify the
					// declaration and install instance a write is bound to.
					rule([]string{api.Group}, []string{"systemcomponents"}, []string{"get", "list", "watch"}),
				},
			}),
		},
		{
			GVR: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
			Object: object("rbac.authorization.k8s.io/v1", "ClusterRoleBinding", WriteExecutorServiceAccount, "", map[string]any{
				"metadata": map[string]any{"labels": labels},
				"roleRef": map[string]any{
					"apiGroup": "rbac.authorization.k8s.io",
					"kind":     "ClusterRole",
					"name":     WriteExecutorServiceAccount,
				},
				"subjects": []any{map[string]any{
					"kind":      "ServiceAccount",
					"name":      WriteExecutorServiceAccount,
					"namespace": plan.Namespace,
				}},
			}),
		},
		{
			GVR:    schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
			Object: writeExecutorDeployment(plan, labels),
		},
		{
			GVR: schema.GroupVersionResource{Version: "v1", Resource: "services"},
			Object: object("v1", "Service", WriteExecutorName, plan.Namespace, map[string]any{
				"metadata": map[string]any{"labels": labels},
				"spec": map[string]any{
					"selector": map[string]any{"app": WriteExecutorName},
					"ports": []any{map[string]any{
						"name":       "http",
						"port":       int64(WriteExecutorPort),
						"targetPort": int64(WriteExecutorPort),
					}},
				},
			}),
		},
	}
	return documents
}

// writeExecutorDeployment runs the executor mode of the control-plane image.
// The database volume is mounted read-only because the executor verifies
// sessions and must not be able to create one (KOSD-C-104); the package volume
// supplies the declarations it verifies (KOSD-C-103).
func writeExecutorDeployment(plan Plan, labels map[string]any) *unstructured.Unstructured {
	selector := map[string]any{"app": WriteExecutorName}
	args := []any{
		"write-executor",
		"--namespace", plan.Namespace,
		"--packages", PackageDirectory,
		"--address", ":" + strconv.Itoa(WriteExecutorPort),
		"--caller-account", "system:serviceaccount:" + plan.Namespace + ":" + ControlPlaneServiceAccount,
	}
	mounts := []any{map[string]any{
		"name": PackageVolume, "mountPath": PackageDirectory, "readOnly": true,
	}}
	volumes := []any{map[string]any{
		"name": PackageVolume,
		"hostPath": map[string]any{
			"path": PackageDirectory,
			"type": "DirectoryOrCreate",
		},
	}}
	if plan.Database != nil {
		directory := filepath.Dir(plan.Database.Path)
		args = append(args, "--database", plan.Database.Path)
		mounts = append(mounts, map[string]any{
			"name": DatabaseVolume, "mountPath": directory, "readOnly": true,
		})
		volumes = append(volumes, map[string]any{
			"name": DatabaseVolume,
			"hostPath": map[string]any{
				"path": directory,
				"type": "Directory",
			},
		})
	}
	for _, application := range plan.Applications {
		args = append(args, "--application", application)
	}
	container := map[string]any{
		"name":         WriteExecutorName,
		"image":        plan.Image,
		"command":      []any{"/usr/local/bin/kos-control-plane"},
		"args":         args,
		"volumeMounts": mounts,
		"ports":        []any{map[string]any{"containerPort": int64(WriteExecutorPort)}},
	}
	if plan.Database != nil {
		container["securityContext"] = map[string]any{
			"runAsUser":  plan.Database.Owner.UID,
			"runAsGroup": plan.Database.Owner.GID,
		}
	}
	podSpec := map[string]any{
		"serviceAccountName": WriteExecutorServiceAccount,
		"containers":         []any{container},
		"volumes":            volumes,
	}
	if plan.Database != nil && plan.Database.Node != "" {
		podSpec["affinity"] = map[string]any{
			"nodeAffinity": map[string]any{
				"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
					"nodeSelectorTerms": []any{map[string]any{
						"matchFields": []any{map[string]any{
							"key":      "metadata.name",
							"operator": "In",
							"values":   []any{plan.Database.Node},
						}},
					}},
				},
			},
		}
	}
	return object("apps/v1", "Deployment", WriteExecutorName, plan.Namespace, map[string]any{
		"metadata": map[string]any{"labels": labels},
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{"matchLabels": selector},
			"strategy": map[string]any{"type": "Recreate"},
			"template": map[string]any{
				"metadata": map[string]any{"labels": selector},
				"spec":     podSpec,
			},
		},
	})
}
