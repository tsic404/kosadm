// Command releasepair builds, uploads, verifies and registers the official
// CLI—control-plane release pair (ADM-C-74).
package main

import (
	"os"

	"github.com/tsic404/kosadm/pkg/releasepair"
)

func main() {
	os.Exit(releasepair.RunCommand(os.Args[1:], releasepair.DefaultCommandIO()))
}
