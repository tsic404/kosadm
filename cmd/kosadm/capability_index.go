package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/tsic404/kosadm/pkg/install"
)

// runCapabilityIndex writes the embedded capability index raw bytes without
// contacting a cluster, reading installation inputs or touching the network
// (ADM-C-73). The bytes are the document the command judges against, so they
// are written unchanged: no re-marshalling, reordering or appended newline.
func (c *cli) runCapabilityIndex(args []string, out io.Writer) error {
	set := flag.NewFlagSet("capability-index", flag.ContinueOnError)
	set.SetOutput(os.Stderr)
	output := set.String("output", "",
		"output format; json writes the embedded index raw bytes")
	if err := set.Parse(args); err != nil {
		return exitError{message: err.Error(), code: 2}
	}
	if set.NArg() > 0 {
		return exitError{message: fmt.Sprintf("capability-index accepts no arguments, got %q", set.Args()), code: 2}
	}
	if *output != "json" {
		return exitError{message: "--output is required and must be json: capability-index only writes the embedded index as raw bytes", code: 2}
	}
	document, err := c.capabilityDocumentValue()
	if err != nil {
		return exitError{message: fmt.Sprintf("%s: %v", install.CapabilityIndexUnavailable, err), code: 1}
	}
	if _, err := out.Write(document); err != nil {
		return fmt.Errorf("write capability index: %w", err)
	}
	return nil
}

// capabilityDocumentValue returns the embedded index bytes through the command
// field, falling back to the production embed when it was not wired.
func (c *cli) capabilityDocumentValue() ([]byte, error) {
	if c.capabilityDocument != nil {
		return c.capabilityDocument()
	}
	return install.EmbeddedCapabilityIndexDocument()
}
