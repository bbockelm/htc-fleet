// Command render-installer writes install.ps1 for one fleet, as htc-fleetd
// would serve it, for the Windows workflow:
//
//	render-installer -service URL -keys FILE -msi URL -sha256 SUM [-loopback-msi] > install.ps1
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/bbockelm/htc-fleet/installer"
)

func main() {
	service := flag.String("service", "", "the fleet's address")
	keys := flag.String("keys", "", "a file with a release key on each line")
	msi := flag.String("msi", "", "where the MSI is")
	sum := flag.String("sha256", "", "the MSI's SHA-256")
	loopback := flag.Bool("loopback-msi", false, "allow an http://127.0.0.1 MSI address, for CI")
	flag.Parse()
	data, err := os.ReadFile(*keys)
	if err != nil {
		fail(err)
	}
	out, err := installer.RenderWindows(installer.WindowsParams{ServiceURL: *service, ReleaseKeys: strings.Fields(string(data)),
		MSI: installer.Build{URL: *msi, SHA256: *sum}, LoopbackMSI: *loopback})
	if err != nil {
		fail(err)
	}
	if _, err := os.Stdout.Write(out); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "render-installer:", err)
	os.Exit(1)
}
