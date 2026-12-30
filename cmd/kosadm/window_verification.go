package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/tsic404/kosadm/pkg/install"
)

// runWindowVerification approves or revokes one backend's private per-request
// window-token check. Both operations require exactly the four values the
// design names, with no defaults (KOSD-C-131).
func (c *cli) runWindowVerification(args []string, out io.Writer) error {
	if len(args) == 0 {
		return exitError{message: "window-verification needs approve or revoke", code: 2}
	}
	action := args[0]
	if action != "approve" && action != "revoke" {
		return exitError{message: fmt.Sprintf("window-verification action %q is not approve or revoke", action), code: 2}
	}
	set := flag.NewFlagSet("window-verification "+action, flag.ContinueOnError)
	set.SetOutput(os.Stderr)
	kubeconfig := set.String("kubeconfig", "",
		"kubeconfig of the cluster to change; empty reads KUBECONFIG and ~/.kube/config")
	namespace := set.String("namespace", install.DefaultNamespace,
		"namespace the installation created for itself")
	if err := set.Parse(args[1:]); err != nil {
		return exitError{message: err.Error(), code: 2}
	}
	positionals := set.Args()
	if len(positionals) != 4 {
		return exitError{message: fmt.Sprintf("window-verification %s needs exactly 4 arguments: <system-component-uid> <package-digest> <app-id> <application-uid>; got %d", action, len(positionals)), code: 2}
	}
	request := install.WindowVerificationRequest{
		SystemComponentUID: positionals[0],
		PackageDigest:      positionals[1],
		AppID:              positionals[2],
		ApplicationUID:     positionals[3],
	}
	config, err := c.loadConfig(*kubeconfig)
	if err != nil {
		return err
	}
	clusterClients, err := c.newClients(config)
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	if action == "revoke" {
		result, err := install.RevokeWindowVerification(ctx, clusterClients.kube, clusterClients.dynamic, *namespace, request)
		if err != nil {
			return err
		}
		writeWindowVerificationResult(out, "Revoked", request, result)
		return nil
	}
	result, err := install.ApproveWindowVerification(ctx, clusterClients.kube, clusterClients.dynamic, *namespace, request)
	if err != nil {
		return err
	}
	writeWindowVerificationResult(out, "Approved", request, result)
	return nil
}

// writeWindowVerificationResult prints the effective registration so an
// operator can check the binding and the issued identity.
func writeWindowVerificationResult(out io.Writer, verb string, request install.WindowVerificationRequest, result install.WindowVerificationResult) {
	fmt.Fprintf(out, "%s window verification\n", verb)
	fmt.Fprintf(out, "  system component: %s\n", request.SystemComponentUID)
	fmt.Fprintf(out, "  package digest: %s\n", request.PackageDigest)
	fmt.Fprintf(out, "  app: %s\n", request.AppID)
	fmt.Fprintf(out, "  application: %s/%s (%s)\n", result.ApplicationNamespace, result.ApplicationName, request.ApplicationUID)
	fmt.Fprintf(out, "  enable: %s\n", result.EnableID)
	if result.ServiceAccount != "" {
		fmt.Fprintf(out, "  service account: %s (%s)\n", result.ServiceAccount, result.ServiceAccountUID)
	}
	if result.CertificateSHA256 != "" {
		fmt.Fprintf(out, "  certificate: %s\n", result.CertificateSHA256)
	}
	fmt.Fprintf(out, "  client secret: %s\n", result.ClientSecret)
	if result.VerificationAddress != "" {
		fmt.Fprintf(out, "  verification address: %s\n", result.VerificationAddress)
	}
}
