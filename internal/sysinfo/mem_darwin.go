//go:build darwin

package sysinfo

import (
	"bufio"
	"bytes"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func readMemory() (Memory, error) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return Memory{}, err
	}
	pageSize := uint64(unix.Getpagesize())
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return Memory{Total: total}, err
	}
	// Available ≈ free + inactive + speculative + purgeable pages; this
	// mirrors what Activity Monitor treats as reclaimable.
	var pages uint64
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch key {
		case "Pages free", "Pages inactive", "Pages speculative", "Pages purgeable":
			n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(val), "."), 10, 64)
			if err == nil {
				pages += n
			}
		}
	}
	return Memory{Total: total, Available: pages * pageSize}, nil
}
