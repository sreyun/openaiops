package main

import (
	"strconv"
	"strings"
)

// parseProcStatCPULine parses the aggregate "cpu" line of /proc/stat into idle
// and total jiffies. Only user..steal (fields 1-8) form the total: guest and
// guest_nice (fields 9-10) are already folded into user / nice by the kernel
// (account_guest_time), so summing them double-counted guest time and overstated
// CPU on KVM / Proxmox hosts. idle = idle + iowait.
func parseProcStatCPULine(line string) (idle, total uint64, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, false
	}
	for i := 1; i < len(fields) && i <= 8; i++ {
		v, err := strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			continue
		}
		total += v
		if i == 4 || i == 5 {
			idle += v
		}
	}
	return idle, total, true
}

// diskstatsRow is one /proc/diskstats line (Documentation/admin-guide/iostats.rst):
// 0 major, 1 minor, 2 name, 3 reads completed, 4 reads merged, 5 sectors read,
// 6 ms reading, 7 writes completed, 8 writes merged, 9 sectors written,
// 10 ms writing, 11 I/Os in progress, 12 ms doing I/O, ...
type diskstatsRow struct {
	dev                 string
	readIOs, writeIOs   uint64
	readSecs, writeSecs uint64
}

// parseDiskstatsLine parses one /proc/diskstats line. Read / write IOPS come
// from columns 3 and 7; the old code read 7 (writes) as reads and 11 (the
// in-flight gauge) as writes.
func parseDiskstatsLine(line string) (diskstatsRow, bool) {
	fields := strings.Fields(line)
	if len(fields) < 14 {
		return diskstatsRow{}, false
	}
	u := func(i int) uint64 {
		v, _ := strconv.ParseUint(fields[i], 10, 64)
		return v
	}
	return diskstatsRow{
		dev:       fields[2],
		readIOs:   u(3),
		readSecs:  u(5),
		writeIOs:  u(7),
		writeSecs: u(9),
	}, true
}

// utf8IncompleteTail returns the length (1-3) of a trailing byte sequence that
// is a valid but incomplete UTF-8 character, or 0.
func utf8IncompleteTail(b []byte) int {
	for k := 1; k <= 3 && k <= len(b); k++ {
		lead := b[len(b)-k]
		if lead&0xC0 == 0x80 { // continuation byte: keep looking for the lead
			continue
		}
		need := 0
		switch {
		case lead&0xE0 == 0xC0:
			need = 2
		case lead&0xF0 == 0xE0:
			need = 3
		case lead&0xF8 == 0xF0:
			need = 4
		default:
			return 0 // ASCII or invalid lead: nothing incomplete at the end
		}
		if k < need {
			return k
		}
		return 0
	}
	return 0
}

// ifCounterRow is the part of a Windows MIB_IF_ROW2 that network totals need.
type ifCounterRow struct {
	ifType    uint32
	flags     uint8 // InterfaceAndOperStatusFlags
	inOctets  uint64
	outOctets uint64
}

const (
	ifFlagHardware = 0x01 // HardwareInterface
	ifFlagFilter   = 0x02 // FilterInterface (NDIS LWF / WFP / QoS filter module)

	ifTypeSoftwareLoopback = 24
	ifTypeTunnel           = 131
)

// sumIfCounters totals the byte counters of the interfaces that carry distinct
// traffic. GetIfTable2 also returns one row per NDIS filter module bound to an
// adapter (WFP native/802.3 MAC layer, QoS packet scheduler, ...) that mirrors
// the adapter's counters; summing them counted the same bytes 3-4 times. Tunnel
// pseudo-interfaces (Teredo / ISATAP / 6to4) re-count traffic of the underlying
// adapter as well. When hardware adapters with traffic exist, only those are
// summed (virtual switch host vNICs duplicate what crosses the physical NIC).
func sumIfCounters(rows []ifCounterRow) (rx, tx uint64) {
	hwSeen := false
	for _, r := range rows {
		if r.flags&ifFlagHardware != 0 && r.flags&ifFlagFilter == 0 && (r.inOctets|r.outOctets) != 0 {
			hwSeen = true
			break
		}
	}
	for _, r := range rows {
		if r.ifType == ifTypeSoftwareLoopback || r.ifType == ifTypeTunnel || r.flags&ifFlagFilter != 0 {
			continue
		}
		if hwSeen && r.flags&ifFlagHardware == 0 {
			continue
		}
		rx += r.inOctets
		tx += r.outOctets
	}
	return rx, tx
}
