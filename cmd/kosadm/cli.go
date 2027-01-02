package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/tsic404/kosd/pkg/identity"
	"k8s.io/client-go/rest"

	"github.com/tsic404/kosadm/pkg/install"
)

// cli is one command invocation. Every effect the commands have outside their
// own packages goes through a field, so a case can run the real command over
// clients it built: the default fields are the production functions, and
// nothing here is mutable package state.
type cli struct {
	loadConfig   func(string) (*rest.Config, error)
	newClients   func(*rest.Config) (clients, error)
	definitions  func(string) (install.DefinitionSource, error)
	awaitCluster func(context.Context, string, time.Duration) (*rest.Config, error)
	openAccounts func(context.Context, string) (*identity.Service, func(), error)
	// capabilityIndex resolves the control-plane capability index the command
	// verifies an upgrade target against; nil reads the embedded index.
	capabilityIndex func() install.CapabilityIndex
	// capabilityDocument resolves the raw embedded capability index bytes
	// capability-index writes; nil reads the embedded document.
	capabilityDocument func() ([]byte, error)
	assetTLS           bool
	// now supplies the clock of the key-ring commands; nil reads the wall clock.
	now func() time.Time
}

// newCLI wires the production functions.
func newCLI() *cli {
	return &cli{
		loadConfig:         loadConfig,
		newClients:         newClients,
		definitions:        definitions,
		awaitCluster:       awaitCluster,
		openAccounts:       openAccounts,
		capabilityIndex:    install.EmbeddedCapabilityIndex,
		capabilityDocument: install.EmbeddedCapabilityIndexDocument,
		assetTLS:           true,
		now:                time.Now,
	}
}

// clock is the command's clock, defaulting to the wall clock.
func (c *cli) clock() func() time.Time {
	if c.now != nil {
		return c.now
	}
	return time.Now
}

// capability is the capability index an upgrade verifies its target against.
func (c *cli) capability() install.CapabilityIndex {
	if c.capabilityIndex != nil {
		return c.capabilityIndex()
	}
	return install.EmbeddedCapabilityIndex()
}

// main runs one command line and returns the process exit code.
func (c *cli) main(args []string, stdout, stderr io.Writer) int {
	if err := c.run(args, stdout); err != nil {
		fmt.Fprintln(stderr, "kosadm:", err)
		code := 1
		var coded exitError
		if errors.As(err, &coded) {
			code = coded.code
		}
		return code
	}
	return 0
}
