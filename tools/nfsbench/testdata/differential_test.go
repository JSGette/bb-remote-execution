package nfsbench

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"testing"

	xdr "github.com/buildbarn/go-xdr/pkg/runtime"
	ref "reference.local/xdr/pkg/runtime"
)

var errInterrupted = errors.New("interrupted read")

// No WriterTo shortcut. Produce short reads, including the legal case
// where a reader returns data and an error in the same call.
type fragmented struct {
	data     []byte
	step     int
	terminal error
	together bool
}

func (r *fragmented) Read(p []byte) (int, error) {
	n := copy(p[:min(len(p), r.step)], r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 && (r.together || n == 0) {
		return n, r.terminal
	}
	return n, nil
}

func FuzzOpaque(f *testing.F) {
	for _, size := range []uint32{0, 1, 2, 3, 4, 8, 31, 255, 4096, 32767, limit - 1, limit, limit + 1, 0xffffffff} {
		for mode := byte(0); mode < 8; mode++ {
			f.Add(size, mode, uint16(4095), uint32(7), []byte{0x61, 0, 0xff})
		}
	}
	f.Fuzz(func(t *testing.T, size uint32, mode byte, chunk uint16, cut uint32, pattern []byte) {
		// Allocate bounded local fixtures, including sizes above the fast path.
		if size != ^uint32(0) {
			size %= limit + 4096
		}
		body := min(int64(size), limit+4096)
		wire := make([]byte, 4+((body+3)&^3)+4)
		binary.BigEndian.PutUint32(wire, size)
		data := wire[4 : 4+body]
		if len(pattern) > 0 {
			for n := copy(data, pattern); n < len(data); {
				n += copy(data[n:], data[:n])
			}
		}
		copy(wire[len(wire)-4:], "tail")
		maxSize := uint32(limit + 4096)
		switch mode & 7 {
		case 1:
			if size > 0 {
				maxSize = size - 1
			}
		case 2:
			wire = wire[:int(cut%5)]
		case 3:
			wire = wire[:4+int(cut%uint32(body+1))]
		case 4:
			if size%4 != 0 {
				wire[4+body] = 1
			}
		case 5:
			wire = wire[:len(wire)-5]
		case 6:
			wire = wire[:4]
		case 7:
			maxSize = size
		}
		a := fragmented{data: wire, step: int(chunk) + 1, terminal: io.EOF, together: mode&8 != 0}
		if mode&16 != 0 {
			a.terminal = errInterrupted
		}
		b := a
		want, nw, ew := ref.ReadVariableLengthOpaque(&a, maxSize)
		got, ng, eg := xdr.ReadVariableLengthOpaque(&b, maxSize)
		if !bytes.Equal(want, got) || (want == nil) != (got == nil) || nw != ng ||
			!bytes.Equal(a.data, b.data) || fmt.Sprint(ew) != fmt.Sprint(eg) ||
			errors.Is(ew, io.ErrUnexpectedEOF) != errors.Is(eg, io.ErrUnexpectedEOF) ||
			errors.Is(ew, errInterrupted) != errors.Is(eg, errInterrupted) ||
			errors.Is(ew, io.EOF) != errors.Is(eg, io.EOF) {
			t.Fatalf("size=%d mode=%d: upstream (%d bytes, %d consumed, %v), candidate (%d bytes, %d consumed, %v)", size, mode, len(want), nw, ew, len(got), ng, eg)
		}
	})
}
