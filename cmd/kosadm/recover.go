package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/tsic404/kosadm/pkg/install"
)

func (c *cli) runInstallRecover(args []string, out io.Writer) error {
	set := flag.NewFlagSet("install recover", flag.ContinueOnError)
	set.SetOutput(os.Stderr)
	kubeconfig := set.String("kubeconfig", "", "kubeconfig of the installation's cluster")
	operationID := set.String("operation-id", "", "operation UUID recorded in the installation state root")
	stateRoot := set.String("state-root", "", "absolute installation state root; empty resolves the standard state root")
	if err := set.Parse(args); err != nil {
		return exitError{message: err.Error(), code: 2}
	}
	if *operationID == "" {
		return exitError{message: "--operation-id is required", code: 2}
	}
	ctx, stop := signalContext()
	defer stop()
	config, err := c.loadConfig(*kubeconfig)
	if err != nil {
		return err
	}
	clients, err := c.newClients(config)
	if err != nil {
		return err
	}
	result, err := install.Recover(ctx, install.RecoverConfig{
		OperationID: *operationID,
		StateRoot:   *stateRoot,
		Dynamic:     clients.dynamic,
	})
	for _, action := range result.Actions {
		fmt.Fprintf(out, "Action: %s\n", action)
	}
	fmt.Fprintf(out, "Operation: %s\n", result.OperationID)
	fmt.Fprintf(out, "Installation: %s\n", result.InstallationUID)
	fmt.Fprintf(out, "Phase: %s\n", result.Phase)
	fmt.Fprintf(out, "State: %s\n", result.State)
	return err
}
