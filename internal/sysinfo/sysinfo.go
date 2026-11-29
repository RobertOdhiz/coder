// Package sysinfo reports host memory and CPU so coder can size model
// settings to leave headroom for the user's other applications.
package sysinfo

import "runtime"

// Memory is a snapshot of physical memory in bytes.
type Memory struct {
	Total     uint64
	Available uint64
}

// CPUs returns the number of logical CPUs.
func CPUs() int { return runtime.NumCPU() }

// ReadMemory returns the current memory snapshot. On unsupported platforms
// or on failure it returns zero values and an error; callers should fall
// back to conservative defaults.
func ReadMemory() (Memory, error) { return readMemory() }

// GiB formats bytes as gibibytes.
func GiB(b uint64) float64 { return float64(b) / (1 << 30) }
