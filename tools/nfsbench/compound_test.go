package nfsbench

import (
	"encoding/binary"
	"testing"

	n "github.com/buildbarn/go-xdr/pkg/protocols/nfsv4"
)

// Fuzz valid NFS transactions, keeping RPC framing, session and slot state
// consistent. Only completed calls are replayed. Each WRITE is checked
// against the client's private image by a subsequent READ.
func FuzzCompound(f *testing.F) {
	for _, size := range []uint32{0, 7, 4093, 32768, limit - 1, limit, limit + 1, maxIO} {
		var trace []byte
		for _, flags := range []byte{0, 1, 2, 3, 7, 15} {
			trace = binary.BigEndian.AppendUint32(trace, size)
			trace = append(trace, flags)
		}
		f.Add(trace)
	}
	f.Fuzz(func(t *testing.T, trace []byte) {
		if len(trace) < 5 {
			return
		}
		cs := clients(t, 2)
		var seq [2]uint32
		for i := 0; i < min(len(trace)/5, 12); i++ {
			size := int(binary.BigEndian.Uint32(trace) % (maxIO + 1))
			flags := trace[4]
			trace = trace[5:]
			slot := flags & 1
			c := cs[slot]
			seq[slot]++
			id := seq[slot]
			if flags&2 == 0 {
				write := c.encode(t, n.OP_WRITE, size, 0, false)
				if err := c.exchange(write, id); err != nil {
					t.Fatal(err)
				}
				for j := range size {
					c.data[maxIO+j] = byte(j + size + int(slot) + 17)
				}
				seq[slot]++
				id = seq[slot]
			}
			off := maxIO
			if flags&8 != 0 && flags&2 != 0 {
				off = 2*maxIO - int(flags>>4)
			}
			read := c.encode(t, n.OP_READ, size, off, true)
			if err := c.exchange(read, id); err != nil {
				t.Fatal(err)
			}
			if flags&4 != 0 {
				if err := c.exchange(read, id); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}
