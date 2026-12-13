package nfsbench

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"testing"

	xdr "github.com/buildbarn/go-xdr/pkg/runtime"
)

const limit = 256 << 10

// Vary the point at which a peer stops transmitting without changing the
// length prefix. Allocation per failed decode matters even when latency is low.
func BenchmarkOpaque(b *testing.B) {
	for _, tc := range []struct {
		name            string
		size, available int
	}{
		{"Empty", 0, 0}, {"Handle", 8, 8}, {"Odd", 4095, 4095}, {"Below", limit - 1, limit - 1},
		{"At", limit, limit}, {"Above", limit + 1, limit + 1}, {"NoBody", limit, 0}, {"Partial", limit, 64},
	} {
		b.Run(tc.name, func(b *testing.B) {
			wire := make([]byte, 4+(tc.available+3)&^3)
			binary.BigEndian.PutUint32(wire, uint32(tc.size))
			var r bytes.Reader
			b.ReportAllocs()
			for b.Loop() {
				r.Reset(wire)
				got, n, err := xdr.ReadVariableLengthOpaque(&r, limit+1)
				if n != int64(len(wire)) || (tc.available == tc.size && (err != nil || len(got) != tc.size)) ||
					(tc.available != tc.size && (err != io.ErrUnexpectedEOF || got != nil)) {
					b.Fatal(fmt.Errorf("decode size=%d consumed=%d result=%d err=%v", tc.size, n, len(got), err))
				}
			}
		})
	}
}

// Compare bytes allocated at intermediate cut points as well as an empty
// stream. A growth policy can save memory at one boundary and lose at another.
func BenchmarkInterrupted(b *testing.B) {
	for _, received := range []int{0, 64, 511, 512, 513, 2047, 2048, 8191, 8192, 32767, 32768, 131071, 131072, limit - 1} {
		b.Run(fmt.Sprint(received), func(b *testing.B) {
			wire := make([]byte, 4+received)
			binary.BigEndian.PutUint32(wire, limit)
			var r bytes.Reader
			b.ReportAllocs()
			for b.Loop() {
				r.Reset(wire)
				got, n, err := xdr.ReadVariableLengthOpaque(&r, limit)
				if n != int64(len(wire)) || got != nil || err != io.ErrUnexpectedEOF {
					b.Fatalf("cut at %d: result=%d consumed=%d error=%v", received, len(got), n, err)
				}
			}
		})
	}
}
