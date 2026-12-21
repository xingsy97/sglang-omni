//go:build linux

package macx

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

func procMemory(pid int) (ProcMemory, error) {
	if pid <= 0 {
		return ProcMemory{}, fmt.Errorf("macx: invalid pid %d", pid)
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return ProcMemory{}, err
	}
	defer f.Close()

	var rssKB, anonKB, swapKB int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "VmRSS:"):
			rssKB = parseProcKB(line)
		case strings.HasPrefix(line, "RssAnon:"):
			anonKB = parseProcKB(line)
		case strings.HasPrefix(line, "VmSwap:"):
			swapKB = parseProcKB(line)
		}
	}
	if err := sc.Err(); err != nil {
		return ProcMemory{}, err
	}
	resident := rssKB * 1024
	footprint := (anonKB + swapKB) * 1024
	if footprint < resident {
		footprint = resident
	}
	return ProcMemory{Footprint: footprint, Resident: resident}, nil
}

func readSystemMemory() (SystemMemory, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return SystemMemory{}, err
	}
	defer f.Close()

	var totalKB, availKB, swapTotalKB, swapFreeKB int64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			totalKB = parseProcKB(line)
		case strings.HasPrefix(line, "MemAvailable:"):
			availKB = parseProcKB(line)
		case strings.HasPrefix(line, "SwapTotal:"):
			swapTotalKB = parseProcKB(line)
		case strings.HasPrefix(line, "SwapFree:"):
			swapFreeKB = parseProcKB(line)
		}
	}
	if err := sc.Err(); err != nil {
		return SystemMemory{}, err
	}
	availPct := 0
	if totalKB > 0 {
		availPct = int(availKB * 100 / totalKB)
	}
	pressure := "normal"
	switch {
	case availPct <= 10:
		pressure = "critical"
	case availPct <= 25:
		pressure = "warning"
	}
	swapUsedKB := max(swapTotalKB-swapFreeKB, 0)
	swapins, swapouts := readVMStatSwap()
	return SystemMemory{
		Pressure:         pressure,
		AvailablePercent: availPct,
		SwapTotalBytes:   swapTotalKB * 1024,
		SwapUsedBytes:    swapUsedKB * 1024,
		Swapins:          swapins,
		Swapouts:         swapouts,
	}, nil
}

func readVMStatSwap() (in, out int64) {
	f, err := os.Open("/proc/vmstat")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "pswpin":
			in, _ = strconv.ParseInt(fields[1], 10, 64)
		case "pswpout":
			out, _ = strconv.ParseInt(fields[1], 10, 64)
		}
	}
	return in, out
}

func parseProcKB(line string) int64 {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	n, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return n
}
