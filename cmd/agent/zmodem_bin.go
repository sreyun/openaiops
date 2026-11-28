package main

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
)

// ZMODEM binary headers and data subpackets, parsed to the protocol spec
// (Forsberg, "The ZMODEM Inter Application File Transfer Protocol"):
//
//   - every byte after the "*" ZDLE "A"/"C" prefix is ZDLE-escaped: ZDLE x
//     stands for x^0x40, ZDLE 'l' / 'm' for 0x7f / 0xff;
//   - a header is exactly type + 4 flag bytes + CRC (CRC-16 big-endian for
//     "A", CRC-32 little-endian for "C"), the CRC over type + flags;
//   - data subpackets follow ZFILE / ZSINIT / ZCOMMAND / ZDATA headers: escaped
//     data, ZDLE + frame end (ZCRCE/G/Q/W), then an escaped CRC over the data
//     and the frame-end byte. A ZDATA frame keeps streaming subpackets (ZCRCG /
//     ZCRCQ) with no new header until ZCRCE or ZCRCW.
//
// The previous parser read the header CRC as payload, left subpacket CRCs
// unconsumed, did not unescape and split chunks at arbitrary ZDLE bytes, so
// sz produced files with stray bytes, a zero size and a garbled name.

var (
	errZmCRC             = errors.New("zmodem: CRC mismatch")
	errZmBadFrame        = errors.New("zmodem: malformed frame")
	errZmSubpacketTooBig = errors.New("zmodem: subpacket too long")
)

// zmMaxSubpacket bounds one data subpacket (spec maximum is 1024; generous).
const zmMaxSubpacket = 32 << 10

// zdlByte decodes one ZDLE-escaped byte at data[pos]. end is the frame-end
// type when the pair is ZDLE + ZCRCE/G/Q/W (b is then meaningless), skip is
// true for unescaped XON/XOFF (flow-control noise the receiver must drop), and
// ok is false when data ends mid-sequence.
func zdlByte(data []byte, pos int) (b, end byte, skip bool, next int, ok bool) {
	if pos >= len(data) {
		return 0, 0, false, pos, false
	}
	c := data[pos]
	if c != ZDLE {
		if c == 0x11 || c == 0x13 || c == 0x91 || c == 0x93 {
			return 0, 0, true, pos + 1, true
		}
		return c, 0, false, pos + 1, true
	}
	if pos+1 >= len(data) {
		return 0, 0, false, pos, false
	}
	d := data[pos+1]
	switch d {
	case ZCRCE, ZCRCG, ZCRCQ, ZCRCW:
		return 0, d, false, pos + 2, true
	case 'l':
		return 0x7f, 0, false, pos + 2, true
	case 'm':
		return 0xff, 0, false, pos + 2, true
	}
	return d ^ 0x40, 0, false, pos + 2, true
}

// zmReadEscaped reads n decoded bytes; ok=false when data is incomplete.
func zmReadEscaped(data []byte, pos, n int) (out []byte, next int, ok bool, err error) {
	out = make([]byte, 0, n)
	for len(out) < n {
		b, end, skip, nx, got := zdlByte(data, pos)
		if !got {
			return nil, pos, false, nil
		}
		pos = nx
		if skip {
			continue
		}
		if end != 0 {
			return nil, pos, false, errZmBadFrame
		}
		out = append(out, b)
	}
	return out, pos, true, nil
}

func zmCheckCRC(body, crc []byte, is32 bool) bool {
	if is32 {
		return len(crc) == 4 && crc32.ChecksumIEEE(body) == binary.LittleEndian.Uint32(crc)
	}
	return len(crc) == 2 && crc16Xmodem(body) == binary.BigEndian.Uint16(crc)
}

// parseZmSubpackets parses complete data subpackets from the start of data. It
// stops at the first incomplete subpacket, after a frame-ending one (ZCRCE /
// ZCRCW), or after the first one when single is set. consumed covers complete
// subpackets only; end is the frame-end type of the last one parsed (0: none).
func parseZmSubpackets(data []byte, is32, single bool) (payload []byte, consumed int, end byte, err error) {
	crcLen := 2
	if is32 {
		crcLen = 4
	}
	pos := 0
	for pos < len(data) {
		var sub []byte
		p := pos
		var fe byte
		for fe == 0 {
			b, e, skip, nx, ok := zdlByte(data, p)
			if !ok {
				return payload, consumed, end, nil // incomplete subpacket
			}
			p = nx
			if skip {
				continue
			}
			if e != 0 {
				fe = e
				break
			}
			sub = append(sub, b)
			if len(sub) > zmMaxSubpacket {
				return payload, consumed, end, errZmSubpacketTooBig
			}
		}
		crc, nx, ok, cerr := zmReadEscaped(data, p, crcLen)
		if cerr != nil {
			return payload, consumed, end, cerr
		}
		if !ok {
			return payload, consumed, end, nil
		}
		if !zmCheckCRC(append(append([]byte(nil), sub...), fe), crc, is32) {
			return payload, consumed, end, errZmCRC
		}
		payload = append(payload, sub...)
		pos = nx
		if fe == ZCRCW && pos < len(data) && data[pos] == XON {
			pos++
		}
		consumed, end = pos, fe
		if fe == ZCRCE || fe == ZCRCW || single {
			break
		}
	}
	return payload, consumed, end, nil
}

// parseBinFrame parses a binary header ("*" ZDLE "A" or "C") and the data
// subpackets that belong to it. For ZDATA it returns the complete subpackets
// available so far; More reports that the frame continues (more subpackets
// will follow without a header).
func parseBinFrame(data []byte, is32 bool) (*ZmFrame, int, error) {
	crcLen := 2
	if is32 {
		crcLen = 4
	}
	hdr, pos, ok, err := zmReadEscaped(data, 3, 5+crcLen)
	if err != nil {
		return nil, 0, err
	}
	if !ok {
		return nil, 0, nil
	}
	if !zmCheckCRC(hdr[:5], hdr[5:], is32) {
		return nil, 0, errZmCRC
	}
	f := &ZmFrame{Type: hdr[0], Bin: true, Is32: is32}
	copy(f.Flags[:], hdr[1:5])
	switch f.Type {
	case ZFILE, ZSINIT, zCOMMAND:
		payload, consumed, end, err := parseZmSubpackets(data[pos:], is32, true)
		if err != nil {
			return nil, 0, err
		}
		if end == 0 {
			return nil, 0, nil // wait for the whole subpacket
		}
		f.Data, f.End = payload, end
		pos += consumed
	case ZDATA:
		payload, consumed, end, err := parseZmSubpackets(data[pos:], is32, false)
		if err != nil {
			return nil, 0, err
		}
		f.Data, f.End = payload, end
		f.More = end != ZCRCE && end != ZCRCW
		pos += consumed
	}
	return f, pos, nil
}

// zmPosFlags encodes a file offset as ZP0..ZP3 (little-endian).
func zmPosFlags(off int) [4]byte {
	var f [4]byte
	binary.LittleEndian.PutUint32(f[:], uint32(off))
	return f
}

// zCOMMAND is the ZCOMMAND header type (carries a command subpacket).
const zCOMMAND = 18
