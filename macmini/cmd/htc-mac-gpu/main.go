// Command htc-mac-gpu finds the GPUs of an Apple-silicon Mac through Metal
// and describes them to HTCondor as condor_gpu_discovery does, with the
// same options. With -monitor it is the GPUs' monitor instead, as
// condor_gpu_utilization is: it reports the GPUs' busy time and memory in
// use from the IORegistry, which every user may read.
package main

import "os"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, gpus, monitor))
}
