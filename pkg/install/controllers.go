package install

import (
	"fmt"

	"github.com/tsic404/kosd/pkg/approval"
	"github.com/tsic404/kosd/pkg/controllerbackend"
)

// The installation-owned objects of ADR-049 are rendered by kosd's
// controllerbackend package, which the resident installation loop calls too
// (ADR-051): there is one rendering, not one per producer. These aliases keep
// the names the rest of the installation reads without duplicating a value.
const (
	// ControllerRuntimeConfigMap is the registration document the kernel reads.
	ControllerRuntimeConfigMap = controllerbackend.ControllerRuntimeConfigMap
	// ControllerRuntimeConfigKey is its JSON array key.
	ControllerRuntimeConfigKey = controllerbackend.ControllerRuntimeConfigKey
	// CredentialBindingConfigMap is the approval document the private entry
	// reads (KOSD-C-113).
	CredentialBindingConfigMap = controllerbackend.CredentialBindingConfigMap
	// CredentialBindingConfigKey is its JSON array key.
	CredentialBindingConfigKey = controllerbackend.CredentialBindingConfigKey
	// CredentialClientCASecret carries the certificate authority the private
	// entry verifies backend client certificates with.
	CredentialClientCASecret = controllerbackend.CredentialClientCASecret
	// CredentialClientCAKey is the Secret key carrying the PEM bundle.
	CredentialClientCAKey = controllerbackend.CredentialClientCAKey
	// CredentialClientCertKey and CredentialClientKeyKey are the backend's
	// client certificate and key, mounted only into its workload.
	CredentialClientCertKey = controllerbackend.CredentialClientCertKey
	CredentialClientKeyKey  = controllerbackend.CredentialClientKeyKey
	// CredentialServerSecret is the control plane's serving certificate for the
	// private entry; the backend verifies it with control-plane-ca.
	CredentialServerSecret = controllerbackend.CredentialServerSecret
	// KernelClientSecret is the kernel's client certificate for the backend's
	// /reconcile endpoint; the backend trusts it with --client-ca.
	KernelClientSecret = controllerbackend.KernelClientSecret
	// CredentialPort is where the control plane serves the private entry.
	CredentialPort = controllerbackend.CredentialPort
	// ControllerBackendLabel marks every object the installation renders for a
	// controller backend, so uninstall revokes them together (KOSD-C-111).
	ControllerBackendLabel = controllerbackend.ControllerBackendLabel
	// InstallLabel names the install instance every rendered object belongs
	// to. Revocation selects by it, so the same instance's install-command
	// objects are revoked together and another instance keeps its own
	// (KOSD-C-115).
	InstallLabel = controllerbackend.InstallLabel
	// ControlPlaneName is the control-plane workload and its service. The
	// backend dials its private entry through it.
	ControlPlaneName = controllerbackend.ControlPlaneName
)

// ControllerBackend is one installation-approved extension controller backend
// (ADR-049, KOSD-C-106).
type ControllerBackend = controllerbackend.Backend

// ControllerClass is one object class a controller declares.
type ControllerClass = controllerbackend.Class

// controllerEntryDocuments renders the private-entry material for an
// installation that approves no backend: the three credential Secrets and both
// registration documents, with empty registration arrays. The install command
// pre-creates it so the control plane can mount the entry before the first
// late backend appears (KOSD-C-116); the resident loop is the only producer of
// backend objects (ADR-051).
func controllerEntryDocuments(plan Plan) ([]Document, error) {
	spec := controllerbackend.Spec{
		Namespace:    plan.Namespace,
		Install:      plan.Namespace,
		Applications: plan.Applications,
	}
	if plan.ApprovalLedgerInit != nil {
		data, err := approval.LedgerData(*plan.ApprovalLedgerInit)
		if err != nil {
			return nil, fmt.Errorf("render the initial approval ledger: %w", err)
		}
		data[approval.DiagnosticsKey] = "[]"
		spec.ApprovalData = data
	}
	rendered, err := controllerbackend.Documents(spec)
	if err != nil {
		return nil, fmt.Errorf("render the controller credential entry: %w", err)
	}
	documents := make([]Document, 0, len(rendered))
	for _, document := range rendered {
		documents = append(documents, Document{GVR: document.GVR, Object: document.Object})
	}
	return documents, nil
}
