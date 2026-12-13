//go:build !unix

package main

// processCPU returns the CPU time used by this process, in seconds.
// It is not measured on this platform, so zero is returned.
func processCPU() float64 {
	return 0
}
