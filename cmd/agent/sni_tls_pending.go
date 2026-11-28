package main

import (
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Multi-segment TLS ClientHello reassembly for native SNI extraction.
//
// A ClientHello carrying a post-quantum key share (X25519MLKEM768, default in
// current browsers) is ~1.8 KB, larger than one TCP segment, and browsers
// permute the extension order, so server_name often sits in the second segment.
// Parsing only the first segment lost the SNI for that traffic. When a segment
// starts a handshake record that is longer than the segment, it is buffered per
// connection and in-order follow-up segments are appended until the record is
// complete. Bounded in count, size and age.

const (
	tlsPendingMax     = 1024            // connections buffered at once
	tlsPendingMaxSize = 16 << 10        // largest record buffered (bytes)
	tlsPendingTTL     = 5 * time.Second // give up on an incomplete record
)

type tlsPending struct {
	buf     []byte
	want    int    // full record length incl. the 5-byte header
	nextSeq uint32 // expected sequence number of the next segment
	at      time.Time
}

type tlsReassembler struct {
	mu   sync.Mutex
	pend map[string]*tlsPending
	n    atomic.Int32 // len(pend), readable without the lock (fast path)
	now  func() time.Time
}

func newTLSReassembler() *tlsReassembler {
	return &tlsReassembler{pend: map[string]*tlsPending{}, now: time.Now}
}

func tlsFlowKey(info l4Info) string {
	return info.srcIP + ":" + strconv.Itoa(int(info.srcPort)) + ">" + info.dstIP + ":" + strconv.Itoa(int(info.dstPort))
}

// feed takes one TCP segment whose own payload did not yield an SNI and returns
// a reassembled ClientHello record once one completes, else nil. A segment that
// starts a handshake record longer than itself opens a buffer.
func (r *tlsReassembler) feed(info l4Info) []byte {
	p := info.payload
	if len(p) == 0 || (r.n.Load() == 0 && p[0] != 0x16) {
		return nil // fast path: nothing buffered and not a handshake record
	}
	key := tlsFlowKey(info)
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if pd, ok := r.pend[key]; ok {
		if now.Sub(pd.at) > tlsPendingTTL || info.seq != pd.nextSeq {
			if info.seq+uint32(len(p)) == pd.nextSeq {
				return nil // retransmission of the buffered segment
			}
			r.del(key)
		} else {
			pd.buf = append(pd.buf, p...)
			pd.nextSeq += uint32(len(p))
			if len(pd.buf) >= pd.want {
				r.del(key)
				return pd.buf[:pd.want]
			}
			if len(pd.buf) > tlsPendingMaxSize+5 {
				r.del(key)
			}
			return nil
		}
	}
	if len(p) <= 5 || p[0] != 0x16 {
		return nil
	}
	want := 5 + (int(p[3])<<8 | int(p[4]))
	if want <= len(p) || want > tlsPendingMaxSize+5 {
		return nil // complete (already parsed by the caller) or implausibly large
	}
	if len(r.pend) >= tlsPendingMax {
		for k, v := range r.pend {
			if now.Sub(v.at) > tlsPendingTTL {
				r.del(k)
			}
		}
		if len(r.pend) >= tlsPendingMax {
			return nil
		}
	}
	r.pend[key] = &tlsPending{
		buf:     append(make([]byte, 0, want), p...),
		want:    want,
		nextSeq: info.seq + uint32(len(p)),
		at:      now,
	}
	r.n.Store(int32(len(r.pend)))
	return nil
}

func (r *tlsReassembler) del(key string) {
	delete(r.pend, key)
	r.n.Store(int32(len(r.pend)))
}
