package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aiops-monitor/shared"
)

// r1-1: /proc/diskstats read/write IOPS come from columns 3 and 7.
func TestParseDiskstatsLineColumns(t *testing.T) {
	line := "   8       0 sda 1000 11 20000 300 2000 22 40000 600 7 900 1200 0 0 0 0"
	row, ok := parseDiskstatsLine(line)
	if !ok {
		t.Fatal("not parsed")
	}
	if row.dev != "sda" || row.readIOs != 1000 || row.writeIOs != 2000 || row.readSecs != 20000 || row.writeSecs != 40000 {
		t.Fatalf("row = %+v", row)
	}
	if _, ok := parseDiskstatsLine("8 0 sda 1 2 3"); ok {
		t.Fatal("short line accepted")
	}
}

// r1-6: guest / guest_nice are already part of user / nice and must not be
// added to the total again.
func TestParseProcStatCPULineIgnoresGuest(t *testing.T) {
	idle, total, ok := parseProcStatCPULine("cpu  100 10 50 800 40 0 5 0 70 30")
	if !ok {
		t.Fatal("not parsed")
	}
	if total != 100+10+50+800+40+0+5+0 || idle != 840 {
		t.Fatalf("idle=%d total=%d", idle, total)
	}
	if _, _, ok := parseProcStatCPULine("cpu0 1 2 3 4"); ok {
		t.Fatal("per-cpu line accepted as aggregate")
	}
}

// r1-2: NDIS filter rows and tunnel pseudo-interfaces mirror the adapter's
// counters and must not be summed with it.
func TestSumIfCountersSkipsFilterAndTunnel(t *testing.T) {
	rows := []ifCounterRow{
		{ifType: 6, flags: ifFlagHardware | 0x04, inOctets: 1000, outOctets: 500}, // physical NIC
		{ifType: 6, flags: ifFlagFilter, inOctets: 1000, outOctets: 500},          // WFP native MAC filter
		{ifType: 6, flags: ifFlagFilter, inOctets: 1000, outOctets: 500},          // QoS packet scheduler
		{ifType: ifTypeSoftwareLoopback, inOctets: 99, outOctets: 99},             // loopback
		{ifType: ifTypeTunnel, inOctets: 300, outOctets: 300},                     // Teredo
		{ifType: 6, flags: 0x04, inOctets: 200, outOctets: 100},                   // host vNIC behind a vSwitch
	}
	rx, tx := sumIfCounters(rows)
	if rx != 1000 || tx != 500 {
		t.Fatalf("rx=%d tx=%d, want 1000/500", rx, tx)
	}
	// Without any hardware adapter (VM with a synthetic NIC) the software rows count.
	rx, tx = sumIfCounters([]ifCounterRow{{ifType: 6, inOctets: 7, outOctets: 3}, {ifType: 6, flags: ifFlagFilter, inOctets: 7, outOctets: 3}})
	if rx != 7 || tx != 3 {
		t.Fatalf("software-only rx=%d tx=%d", rx, tx)
	}
}

// r1-4: once full the aggregator evicts in O(1), and max_flows_per_sec caps
// how many decoded records are aggregated.
func TestNetflowRateLimitAndEviction(t *testing.T) {
	nr := newNetflowReceiver(NetFlowConfig{MaxFlowsPerSec: 5}, "h", "fp")
	nr.agg.maxFlows = 3
	for i := 0; i < 20; i++ {
		nr.addFlow(flowRecordForTest(i))
	}
	recs, stats := nr.agg.flush()
	if len(recs) != 3 {
		t.Fatalf("aggregated %d flows, want the 3-flow cap", len(recs))
	}
	if stats.DroppedPackets != 15+2 { // 15 over the rate budget, 2 evicted
		t.Fatalf("dropped=%d want 17", stats.DroppedPackets)
	}
}

// r1-10: v9 templates are keyed by exporter address, so two exporters using
// the same source / template ID do not decode each other's records.
func TestNetflowV9TemplatesPerExporter(t *testing.T) {
	nr := newNetflowReceiver(NetFlowConfig{}, "h", "fp")
	// template 300: IN_BYTES(4)
	tmpl := []byte{0x01, 0x2c, 0x00, 0x01, 0x00, 0x01, 0x00, 0x04}
	nr.exporter = "10.0.0.1"
	nr.parseV9Template(tmpl, 7)
	nr.exporter = "10.0.0.2"
	nr.decodeV9Data(300, []byte{0, 0, 0, 42}, 7)
	if recs, _ := nr.agg.flush(); len(recs) != 0 {
		t.Fatalf("exporter B decoded with exporter A's template: %+v", recs)
	}
	nr.exporter = "10.0.0.1"
	nr.decodeV9Data(300, []byte{0, 0, 0, 42}, 7)
	if recs, _ := nr.agg.flush(); len(recs) != 1 || recs[0].Bytes != 42 {
		t.Fatalf("own template not used: %+v", recs)
	}
}

// r1-7: an authPriv poll accepts only authenticated, encrypted responses from
// the discovered engine.
func TestV3ParseResponseVerifiesAuth(t *testing.T) {
	u := &usmUser{
		name: "monitor", secLevel: 3,
		authProto: "SHA", authPass: []byte("authpassword"),
		privProto: "AES", privPass: []byte("privpassword"),
	}
	e := &engineEntry{id: mustHex("80001f8880")}
	e.deriveKeys(u)
	resp := encodeTLV(pduResponse, concat(encodeInteger(99), encodeInteger(0), encodeInteger(0), encodeTLV(tagSequence, nil)))
	msg, err := u.buildV3Message(e, 42, resp)
	if err != nil {
		t.Fatal(err)
	}
	x := &v3Exchanger{user: u, engine: e}
	p, isReport, err := x.parseResponse(msg)
	if err != nil || isReport || p.requestID != 99 {
		t.Fatalf("valid response rejected: %+v %v %v", p, isReport, err)
	}

	tampered := append([]byte(nil), msg...)
	tampered[len(tampered)-1] ^= 0xff
	if _, _, err := x.parseResponse(tampered); err == nil {
		t.Fatal("tampered response accepted")
	}

	other := &engineEntry{id: mustHex("80001f8899")}
	other.deriveKeys(u)
	if _, _, err := (&v3Exchanger{user: u, engine: other}).parseResponse(msg); err == nil {
		t.Fatal("response from another engine accepted")
	}

	plainUser := &usmUser{name: "monitor", secLevel: 0}
	plain, err := plainUser.buildV3Message(e, 43, resp)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.parseResponse(plain); err == nil {
		t.Fatal("unauthenticated response accepted for an authPriv poll")
	}
}

func flowRecordForTest(i int) shared.FlowRecord {
	return shared.FlowRecord{SrcIP: "10.0.0.1", DstIP: "10.0.0.2", SrcPort: uint16(1000 + i), DstPort: 443, Protocol: 6, Bytes: uint64(100 + i), Packets: 1}
}

// r1-8: a v3 trap below the configured user's security level, or from a user
// outside the whitelist, is dropped.
func TestV3TrapSecurityLevelAndWhitelist(t *testing.T) {
	engineID := []byte{0x80, 0x00, 0x1f, 0x88, 0x05, 0x06, 0x07, 0x08}
	cfgUsers := []SNMPTrapUser{{User: "secu", SecLevel: "authPriv", AuthProto: "SHA", AuthPass: "authpass123", PrivProto: "AES", PrivPass: "privpass123"}}

	downgraded := buildDeviceV3Trap(t, &usmUser{name: "secu", secLevel: 0}, engineID, 1, 1, 9)
	tr := newSNMPTrapReceiver(SNMPConfig{TrapUsers: cfgUsers}, "agent", "fp")
	tr.parseTrap(downgraded, "10.0.0.12", nil)
	if len(tr.batch) != 0 {
		t.Fatal("noAuthNoPriv trap for an authPriv user accepted")
	}

	stranger := buildDeviceV3Trap(t, &usmUser{name: "nobody", secLevel: 0}, engineID, 1, 1, 10)
	tr.parseTrap(stranger, "10.0.0.12", nil)
	if len(tr.batch) != 0 {
		t.Fatal("unknown v3 user accepted although trap_users is a whitelist")
	}

	// Without any whitelist, unauthenticated v3 traps keep working as before.
	open := newSNMPTrapReceiver(SNMPConfig{}, "agent", "fp")
	open.parseTrap(stranger, "10.0.0.12", nil)
	if len(open.batch) != 1 {
		t.Fatalf("open receiver dropped a noAuth v3 trap: %d", len(open.batch))
	}
}

// r1-11: a capped read returns at most maxLines lines and leaves the rest for
// the next cycle instead of skipping it.
func TestReadNewLinesCapKeepsRemainder(t *testing.T) {
	p := filepath.Join(t.TempDir(), "busy.log")
	var sb strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	first, off := readNewLinesCap(p, 0, 20)
	if len(first) != 20 || first[0] != "line 0" || first[19] != "line 19" {
		t.Fatalf("first batch: %d %q", len(first), first)
	}
	rest, off2 := readNewLinesCap(p, off, 0)
	if len(rest) != 30 || rest[0] != "line 20" || rest[29] != "line 49" {
		t.Fatalf("remainder: %d %q", len(rest), rest)
	}
	if fi, _ := os.Stat(p); off2 != fi.Size() {
		t.Fatalf("final offset %d != size %d", off2, fi.Size())
	}
}

// r1-14: UTF-8 SNMP strings stay text; binary values still render as hex.
func TestSNMPIsPrintableUTF8(t *testing.T) {
	if !isPrintable([]byte("机房A-核心交换机")) {
		t.Fatal("UTF-8 Chinese treated as binary")
	}
	if isPrintable([]byte{0x00, 0x1b, 0x21, 0x3c, 0xff, 0xfe}) {
		t.Fatal("MAC address treated as text")
	}
}

// r1-17: the first conntrack poll only records the baseline.
func TestPacketCollectorFirstPollIsBaseline(t *testing.T) {
	pc := &packetCollector{}
	e := conntrackEntry{srcIP: "10.0.0.1", dstIP: "10.0.0.2", srcPort: 1, dstPort: 2, proto: 6, bytes: 5 << 30, packets: 1000}
	if got := pc.diff(map[string]conntrackEntry{"k": e}); len(got) != 0 {
		t.Fatalf("first poll reported lifetime counters: %+v", got)
	}
	e.bytes += 1000
	e.packets += 2
	got := pc.diff(map[string]conntrackEntry{"k": e})
	if len(got) != 1 || got[0].Bytes != 1000 || got[0].Packets != 2 {
		t.Fatalf("delta after baseline: %+v", got)
	}
}

// r1-16: an SNI that sits after a large extension in the second TCP segment is
// still extracted once the ClientHello record is reassembled.
func TestSNIMultiSegmentClientHello(t *testing.T) {
	name := []byte("pq.example.com")
	snl := append([]byte{0x00, byte(len(name) >> 8), byte(len(name))}, name...)
	sniData := append([]byte{byte(len(snl) >> 8), byte(len(snl))}, snl...)
	sniExt := append([]byte{0x00, 0x00, byte(len(sniData) >> 8), byte(len(sniData))}, sniData...)
	pad := make([]byte, 1600) // stands in for an X25519MLKEM768 key share
	padExt := append([]byte{0x00, 0x15, byte(len(pad) >> 8), byte(len(pad))}, pad...)
	exts := append(padExt, sniExt...)
	body := []byte{0x03, 0x03}
	body = append(body, make([]byte, 32)...)
	body = append(body, 0x00, 0x00, 0x02, 0x13, 0x01, 0x01, 0x00, byte(len(exts)>>8), byte(len(exts)))
	body = append(body, exts...)
	hs := append([]byte{0x01, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	rec := append([]byte{0x16, 0x03, 0x01, byte(len(hs) >> 8), byte(len(hs))}, hs...)

	sc := newSNICollector(SNIConfig{}, "h", "fp")
	base := l4Info{proto: 6, srcIP: "10.0.0.5", dstIP: "93.184.216.34", srcPort: 50000, dstPort: 443, seq: 1000}
	seg1, seg2 := base, base
	seg1.payload = rec[:1400]
	seg2.payload = rec[1400:]
	seg2.seq = base.seq + 1400
	if parseTLSClientHelloSNI(seg1.payload) != "" {
		t.Fatal("test setup: SNI must not be visible in the first segment")
	}
	sc.handleL4(seg1)
	sc.handleL4(seg2)
	if _, ok := sc.seen["93.184.216.34|pq.example.com"]; !ok {
		t.Fatalf("SNI not recovered from a two-segment ClientHello: %+v", sc.seen)
	}
	if sc.tls.n.Load() != 0 {
		t.Fatal("reassembly buffer not released")
	}
}

func TestUTF8IncompleteTail(t *testing.T) {
	s := []byte("目") // e7 9b ae
	if utf8IncompleteTail(s) != 0 || utf8IncompleteTail(s[:2]) != 2 || utf8IncompleteTail(s[:1]) != 1 || utf8IncompleteTail([]byte("ab")) != 0 {
		t.Fatal("incomplete tail detection wrong")
	}
}
