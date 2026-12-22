package main

import (
	"fmt"
	"os"
)

// proposeMain implements the guest's `devm propose` and returns the exit
// code. It refuses whatever the args: the guest holds only the approved
// config under /opt/devm, so there is no edited copy to propose. Config is
// edited on the Mac.
func proposeMain(_ []string) int {
	fmt.Fprintln(os.Stderr, "devm propose: edit devm.yaml on the Mac and run devm reconcile there; the guest has no copy to propose from")
	return 1
}
