// Command render-volumes prints the guest volume mount script for the
// JSON list of render.VolumeMount on stdin, for the e2e contract test
// that runs it in a real guest.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/mdubb86/devm/internal/render"
)

func main() {
	dec := json.NewDecoder(os.Stdin)
	dec.DisallowUnknownFields()
	var mounts []render.VolumeMount
	if err := dec.Decode(&mounts); err != nil {
		fmt.Fprintf(os.Stderr, "render-volumes: read mounts from stdin: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(render.VolumeMountScript(mounts))
}
