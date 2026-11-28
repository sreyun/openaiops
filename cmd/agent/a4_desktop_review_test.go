package main

import (
	"errors"
	"io"
	"testing"
	"time"
)

type failingAdvInput struct{ recInput }

func (f *failingAdvInput) SendCAD() error        { return errors.New("sas denied") }
func (f *failingAdvInput) TypeText(string) error { return errors.New("no input desktop") }
func (f *failingAdvInput) DeskInputMeta() deskInputMeta {
	return deskInputMeta{Desktop: "Winlogon", InputDesktopOK: true}
}

// r1-12 / r1-6: actions get the real injection result through the pump, and
// the desktop-state query runs on the pump goroutine.
func TestDeskInputPumpActionsReportErrors(t *testing.T) {
	inp := newDeskInputPump(&failingAdvInput{})
	defer inp.Close()
	adv, ok := inp.(deskAdvancedInput)
	if !ok {
		t.Fatal("advanced input lost by the pump")
	}
	if err := adv.SendCAD(); err == nil {
		t.Fatal("SendCAD failure reported as success")
	}
	if err := deskDoTypeText(inp, "secret", false); err == nil {
		t.Fatal("type_text failure reported as success")
	}
	if m := adv.DeskInputMeta(); m.Desktop != "Winlogon" || !m.InputDesktopOK {
		t.Fatalf("meta = %+v", m)
	}
}

// zmEsc ZDLE-escapes b the way lrzsz does (ZDLE, XON/XOFF, DLE, CR after @).
func zmEsc(b []byte) []byte {
	var out []byte
	for _, c := range b {
		switch c {
		case ZDLE, 0x10, 0x11, 0x13, 0x90, 0x91, 0x93, 0x0d, 0x8d:
			out = append(out, ZDLE, c^0x40)
		case 0x7f:
			out = append(out, ZDLE, 'l')
		case 0xff:
			out = append(out, ZDLE, 'm')
		default:
			out = append(out, c)
		}
	}
	return out
}

func zmBinHeader16(typ byte, flags [4]byte) []byte {
	h := append([]byte{typ}, flags[:]...)
	crc := crc16Xmodem(h)
	return append(append([]byte{ZPAD, ZDLE, ZBIN}, zmEsc(h)...), zmEsc([]byte{byte(crc >> 8), byte(crc)})...)
}

func zmSub16(data []byte, end byte) []byte {
	crc := crc16Xmodem(append(append([]byte(nil), data...), end))
	return append(append(zmEsc(data), ZDLE, end), zmEsc([]byte{byte(crc >> 8), byte(crc)})...)
}

// r1-4: binary ZFILE / ZDATA frames are unescaped, CRC-checked and fully
// consumed; streamed subpackets parse across arbitrary chunk boundaries.
func TestZmodemBinaryFramesToSpec(t *testing.T) {
	if crc16Xmodem([]byte("123456789")) != 0x31C3 {
		t.Fatal("crc16 XMODEM check value")
	}
	info := []byte("report.txt\x0012 14726354123 100644 0\x00")
	zfile := append(zmBinHeader16(ZFILE, [4]byte{}), zmSub16(info, ZCRCW)...)
	f, n, err := parseZmFrame(zfile)
	if err != nil || f == nil || n != len(zfile) {
		t.Fatalf("ZFILE: f=%v n=%d/%d err=%v", f, n, len(zfile), err)
	}
	zi := parseZFileInfo(f.Data)
	if zi.Name != "report.txt" || zi.Size != 12 || zi.Mode != 0o100644 {
		t.Fatalf("ZFILE info = %+v", zi)
	}

	payload := []byte{'h', 'e', 'l', 'l', 'o', ZDLE, 0x11, 0x7f, 0xff, '\r'}
	stream := append(zmBinHeader16(ZDATA, [4]byte{}), zmSub16(payload[:6], ZCRCG)...)
	stream = append(stream, zmSub16(payload[6:], ZCRCE)...)
	f, n, err = parseZmFrame(stream)
	if err != nil || f == nil || n != len(stream) || string(f.Data) != string(payload) || f.More {
		t.Fatalf("ZDATA: n=%d/%d data=%q more=%v err=%v", n, len(stream), f.Data, f.More, err)
	}

	// Chunk boundary inside the second subpacket: the first one is delivered,
	// the rest waits; then the continuation completes the frame.
	cut := len(stream) - 3
	f, n, err = parseZmFrame(stream[:cut])
	if err != nil || f == nil || string(f.Data) != string(payload[:6]) || !f.More {
		t.Fatalf("partial ZDATA: data=%q more=%v err=%v", f.Data, f.More, err)
	}
	rest, m, end, err := parseZmSubpackets(stream[n:], false, false)
	if err != nil || m != len(stream)-n || end != ZCRCE || string(rest) != string(payload[6:]) {
		t.Fatalf("continuation: %q m=%d end=%c err=%v", rest, m, end, err)
	}

	bad := append([]byte(nil), zfile...)
	bad[len(bad)-1] ^= 0x01
	if _, _, err := parseZmFrame(bad); err == nil {
		t.Fatal("corrupt subpacket CRC accepted")
	}
}

// r1-11: a silent stream is closed after the idle interval; data resets it.
func TestDeadlineReaderIdleTimeout(t *testing.T) {
	pr, pw := io.Pipe()
	d := newDeadlineReader(pr, 150*time.Millisecond)
	defer d.Close()
	go func() {
		time.Sleep(80 * time.Millisecond)
		_, _ = pw.Write([]byte("x")) // keeps it alive past the first window
	}()
	buf := make([]byte, 8)
	if n, err := d.Read(buf); n != 1 || err != nil {
		t.Fatalf("first read: %d %v", n, err)
	}
	start := time.Now()
	if _, err := d.Read(buf); err == nil {
		t.Fatal("idle stream never timed out")
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("timeout took %s", el)
	}
}
