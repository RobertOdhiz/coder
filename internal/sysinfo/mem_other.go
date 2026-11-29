//go:build !darwin && !linux && !windows

package sysinfo

import "errors"

func readMemory() (Memory, error) { return Memory{}, errors.New("memory detection unsupported") }
