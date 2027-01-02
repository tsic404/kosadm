package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tsic404/kosadm/pkg/install"
	"github.com/tsic404/kosadm/pkg/previewkeys"
)

// instancePreviewKeysUsage prints the key-ring command surface.
func instancePreviewKeysUsage(w io.Writer) {
	fmt.Fprint(w, `kosadm instance-preview-keys rotates and retires the instance preview keys.

Usage:
  kosadm instance-preview-keys rotate <active-key-id> [--namespace <ns>] [--kubeconfig <path>]
  kosadm instance-preview-keys retire <key-id>        [--namespace <ns>] [--kubeconfig <path>]

rotate adds a new active key, keeps the previous key for verification and
records its earliest retirement time. Resending the previous ID after an
interrupted switch only records the missing retirement time.

retire removes an old key once its earliest retirement time has arrived. It
refuses a key that is still active, has no recorded time or is not due yet.
Before retiring, confirm that the installer and the current kosd process
handling issuance or confirmation each have a UTC clock error of at most one
second; if a rotation spans a process replacement, both the old and new
processes must satisfy this constraint. If that is not confirmed, do not
retire. The operator's local clock does not establish this.

Neither command prints key material; the output names only key IDs, the Secret
version and the retirement time.
`)
}

// runInstancePreviewKeys dispatches the key-ring actions.
func (c *cli) runInstancePreviewKeys(args []string, out io.Writer) error {
	if len(args) == 0 {
		instancePreviewKeysUsage(os.Stderr)
		return exitError{message: "instance-preview-keys needs an action: rotate or retire", code: 2}
	}
	switch args[0] {
	case "rotate":
		return c.runInstancePreviewKeysAction("rotate", args[1:], out)
	case "retire":
		return c.runInstancePreviewKeysAction("retire", args[1:], out)
	case "help", "-h", "--help":
		instancePreviewKeysUsage(out)
		return nil
	default:
		instancePreviewKeysUsage(os.Stderr)
		return exitError{message: fmt.Sprintf("unknown instance-preview-keys action %q", args[0]), code: 2}
	}
}

// runInstancePreviewKeysAction runs one action over the control-plane cluster.
func (c *cli) runInstancePreviewKeysAction(action string, args []string, out io.Writer) error {
	set := flag.NewFlagSet("instance-preview-keys "+action, flag.ContinueOnError)
	set.SetOutput(os.Stderr)
	set.Usage = func() { instancePreviewKeysUsage(out) }
	kubeconfig := set.String("kubeconfig", "",
		"kubeconfig of the control-plane cluster; empty reads KUBECONFIG and ~/.kube/config")
	namespace := set.String("namespace", install.DefaultNamespace,
		"control-plane namespace that holds the preview key Secret")
	// The documented command shape puts the key ID before --namespace, so flags
	// are reordered ahead of the positional argument before parsing.
	if err := set.Parse(reorderFlags(set, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return exitError{message: err.Error(), code: 2}
	}
	if set.NArg() != 1 || strings.TrimSpace(set.Arg(0)) == "" {
		return exitError{message: fmt.Sprintf("instance-preview-keys %s needs exactly one key ID", action), code: 2}
	}
	keyID := strings.TrimSpace(set.Arg(0))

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

	switch action {
	case "rotate":
		result, err := previewkeys.Rotate(ctx, clusterClients.dynamic, *namespace, keyID, c.clock())
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "active: %s\n", result.Active)
		fmt.Fprintf(out, "previous: %s\n", result.Previous)
		fmt.Fprintf(out, "secretUID: %s\n", result.SecretUID)
		fmt.Fprintf(out, "secretVersion: %s\n", result.SecretVersion)
		fmt.Fprintf(out, "retireAfter: %s\n", result.RetireAfter.UTC().Format(time.RFC3339))
		return nil
	case "retire":
		result, err := previewkeys.Retire(ctx, clusterClients.dynamic, *namespace, keyID, c.clock())
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "retired: %s\n", result.Retired)
		fmt.Fprintf(out, "active: %s\n", result.Active)
		fmt.Fprintf(out, "secretUID: %s\n", result.SecretUID)
		fmt.Fprintf(out, "secretVersion: %s\n", result.SecretVersion)
		return nil
	default:
		return exitError{message: fmt.Sprintf("unknown instance-preview-keys action %q", action), code: 2}
	}
}

// reorderFlags moves every flag (and its value) ahead of positional arguments
// so the standard parser accepts the documented "<id> --namespace <ns>" form.
// A "--" separator is kept so a generated key ID that starts with "-" reaches
// FlagSet.Parse as a positional argument instead of an unknown flag.
func reorderFlags(set *flag.FlagSet, args []string) []string {
	flags := make([]string, 0, len(args))
	positionals := make([]string, 0, len(args))
	terminated := false
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if argument == "--" {
			positionals = append(positionals, args[index+1:]...)
			terminated = true
			break
		}
		if len(argument) < 2 || argument[0] != '-' {
			positionals = append(positionals, argument)
			continue
		}
		flags = append(flags, argument)
		name := argument[1:]
		if strings.HasPrefix(name, "-") {
			name = name[1:]
		}
		if strings.Contains(name, "=") {
			continue
		}
		defined := set.Lookup(name)
		if defined == nil {
			continue
		}
		if boolean, ok := defined.Value.(booleanFlag); ok && boolean.IsBoolFlag() {
			continue
		}
		if index+1 < len(args) {
			index++
			flags = append(flags, args[index])
		}
	}
	if terminated {
		flags = append(flags, "--")
	}
	return append(flags, positionals...)
}
