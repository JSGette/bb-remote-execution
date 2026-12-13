package nfsbench

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	v "github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual"
	s "github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual/nfsv4"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/random"
	n "github.com/buildbarn/go-xdr/pkg/protocols/nfsv4"
	"github.com/buildbarn/go-xdr/pkg/rpcserver"
)

type root struct{ v.Directory }

func (root) VirtualGetAttributes(_ context.Context, _ v.AttributesMask, a *v.Attributes) {
	a.SetFileHandle([]byte{0})
}

type file struct {
	v.Leaf
	data []byte
}

func (f file) VirtualGetAttributes(_ context.Context, _ v.AttributesMask, a *v.Attributes) {
	a.SetFileType(filesystem.FileTypeRegularFile).SetIsInNamedAttributeDirectory(false).SetChangeID(1).SetSizeBytes(uint64(len(f.data))).SetInodeNumber(1).SetPermissions(v.PermissionsRead).SetLinkCount(1)
}
func (file) VirtualOpenSelf(context.Context, v.ShareMask, *v.OpenExistingOptions, v.AttributesMask, *v.Attributes) v.Status {
	return v.StatusOK
}
func (file) VirtualClose(v.ShareMask) {}
func (f file) VirtualRead(_ context.Context, b []byte, off uint64) (int, bool, v.Status) {
	n := copy(b, f.data[off:])
	return n, int(off)+n == len(f.data), v.StatusOK
}
func (f file) VirtualWrite(_ context.Context, b []byte, off uint64) (int, v.Status) {
	return copy(f.data[off:], b), v.StatusOK
}

const maxIO = 512 << 10

type client struct {
	sid  n.Sessionid4
	slot uint32
	c    net.Conn
	out  []byte
	data []byte
}

func clients(t testing.TB, count int) []*client {
	t.Helper()
	cs := make([]*client, count)
	for i := range cs {
		data := make([]byte, maxIO*2)
		for j := range data {
			data[j] = byte(j*13 + i*31)
		}
		cs[i] = &client{slot: uint32(i), out: make([]byte, maxIO+4096), data: data}
	}
	// The client maintains a separate expected image for readback checks.
	files := make([]file, count)
	for i, c := range cs {
		files[i] = file{data: bytes.Clone(c.data)}
	}
	pool := s.NewOpenedFilesPool(func(r io.ByteReader) (v.DirectoryChild, v.Status) {
		id, err := r.ReadByte()
		if err != nil || int(id) >= count {
			return v.DirectoryChild{}, v.StatusErrStale
		}
		return v.DirectoryChild{}.FromLeaf(files[id]), v.StatusOK
	})
	attrs := n.ChannelAttrs4{CaMaxrequestsize: 2 << 20, CaMaxresponsesize: 2 << 20, CaMaxresponsesizeCached: 1 << 20, CaMaxoperations: 1000, CaMaxrequests: 100}
	p := s.NewMetricsProgram(s.NewNFS41Program(root{}, pool, n.ServerOwner4{}, nil, &attrs, random.NewFastSingleThreadedGenerator(), n.Verifier4{}, clock.SystemClock, time.Minute, time.Minute, path.LocalFormat, nil))
	call := func(op n.NfsArgop4) n.NfsResop4 {
		r, e := p.NfsV4Nfsproc4Compound(context.Background(), &n.Compound4args{Minorversion: 1, Argarray: []n.NfsArgop4{op}})
		if e != nil || r.Status != n.NFS4_OK {
			t.Fatal(e, r)
		}
		return r.Resarray[0]
	}
	ex := call(&n.NfsArgop4_OP_EXCHANGE_ID{OpexchangeId: n.ExchangeId4args{EiaClientowner: n.ClientOwner4{CoOwnerid: []byte("bench")}, EiaStateProtect: &n.StateProtect4A_SP4_NONE{}}}).(*n.NfsResop4_OP_EXCHANGE_ID).OpexchangeId.(*n.ExchangeId4res_NFS4_OK).EirResok4
	sid := call(&n.NfsArgop4_OP_CREATE_SESSION{OpcreateSession: n.CreateSession4args{CsaClientid: ex.EirClientid, CsaSequence: ex.EirSequenceid, CsaForeChanAttrs: attrs}}).(*n.NfsResop4_OP_CREATE_SESSION).OpcreateSession.(*n.CreateSession4res_NFS4_OK).CsrResok4.CsrSessionid
	server := rpcserver.NewServer(map[uint32]rpcserver.Service{100003: n.NewNfs4ProgramService(p)}, rpcserver.AllowAuthenticator)

	dir, err := os.MkdirTemp("", "n41-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	addr := dir + "/s"
	l, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for _, cl := range cs {
		cl.sid = sid
		cl.c, err = net.Dial("unix", addr)
		if err != nil {
			t.Fatal(err)
		}
		peer, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			defer peer.Close()
			done <- server.HandleConnection(peer, peer)
		}()
		t.Cleanup(func() {
			cl.c.Close()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
		if err := cl.c.SetDeadline(time.Now().Add(2 * time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	return cs
}

type call struct {
	op     n.NfsOpnum4
	size   int
	wire   []byte
	offset int
}

func (cl *client) encode(t testing.TB, op n.NfsOpnum4, size, offset int, cache bool) call {
	var last n.NfsArgop4
	switch op {
	case n.OP_GETATTR:
		last = &n.NfsArgop4_OP_GETATTR{Opgetattr: n.Getattr4args{AttrRequest: n.Bitmap4{1<<1 | 1<<3 | 1<<4 | 1<<20, 1<<1 | 1<<3 | 1<<4 | 1<<5 | 1<<15 | 1<<20 | 1<<21}}}
	case n.OP_READ:
		last = &n.NfsArgop4_OP_READ{Opread: n.Read4args{Count: uint32(size), Offset: uint64(offset)}}
	case n.OP_WRITE:
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i + size + int(cl.slot) + 17)
		}
		last = &n.NfsArgop4_OP_WRITE{Opwrite: n.Write4args{Data: data, Offset: maxIO}}
	default:
		t.Fatal("unexpected op")
	}
	req := n.Compound4args{Minorversion: 1, Argarray: []n.NfsArgop4{
		&n.NfsArgop4_OP_SEQUENCE{Opsequence: n.Sequence4args{SaSessionid: cl.sid, SaSlotid: cl.slot, SaHighestSlotid: cl.slot, SaCachethis: cache}},
		&n.NfsArgop4_OP_PUTFH{Opputfh: n.Putfh4args{Object: []byte{byte(cl.slot), 1, 2, 3, 4, 5, 6, 7}}}, last}}
	msg := bytes.NewBuffer(appendWords(nil, 0, 1, 0, 2, 100003, 4, 1, 0, 0, 0, 0))
	if _, err := req.WriteTo(msg); err != nil {
		t.Fatal(err)
	}
	wire := msg.Bytes()
	binary.BigEndian.PutUint32(wire, 0x80000000|uint32(len(wire)-4))
	return call{op, size, wire, offset}
}

// Fixed AUTH_NONE, empty NFS tag, SEQUENCE + PUTFH + one operation.
// Verify the payload without allocating a second decoded copy in the timer.
func (cl *client) exchange(req call, seq uint32) error {
	be := binary.BigEndian
	be.PutUint32(req.wire[4:], seq)
	be.PutUint32(req.wire[76:], seq)
	if _, err := cl.c.Write(req.wire); err != nil {
		return err
	}
	if _, err := io.ReadFull(cl.c, cl.out[:4]); err != nil {
		return err
	}
	marker := be.Uint32(cl.out)
	length := marker & 0x7fffffff
	if marker>>31 == 0 || length < 96 || length > uint32(len(cl.out)) {
		return fmt.Errorf("invalid reply marker %x", marker)
	}
	p := cl.out[:length]
	if _, err := io.ReadFull(cl.c, p); err != nil {
		return err
	}
	if be.Uint32(p) != seq || be.Uint32(p[20:]) != 0 || be.Uint32(p[24:]) != 0 || be.Uint32(p[32:]) != 3 ||
		!bytes.Equal(p[44:60], cl.sid[:]) || be.Uint32(p[60:]) != seq || be.Uint32(p[64:]) != cl.slot ||
		be.Uint32(p[88:]) != uint32(req.op) || be.Uint32(p[92:]) != 0 {
		return fmt.Errorf("invalid compound, seq %d slot %d: %x", seq, cl.slot, p[:96])
	}
	switch req.op {
	case n.OP_READ:
		size := min(req.size, len(cl.data)-req.offset)
		padded := (size + 3) &^ 3
		if len(p) != 104+padded || int(be.Uint32(p[100:])) != size ||
			(be.Uint32(p[96:]) != 0) != (req.offset+size == len(cl.data)) ||
			!bytes.Equal(p[104:104+size], cl.data[req.offset:req.offset+size]) {
			return fmt.Errorf("READ mismatched slot %d size %d", cl.slot, size)
		}
		for _, c := range p[104+size:] {
			if c != 0 {
				return fmt.Errorf("nonzero read padding")
			}
		}
	case n.OP_WRITE:
		if len(p) != 112 || int(be.Uint32(p[96:])) != req.size {
			return fmt.Errorf("WRITE count mismatch")
		}
	}
	return nil
}

// Test a cached retry after a different slot has recycled same-size buffers.
// Include non-aligned reads at EOF and full write/readback checks.
func TestReplay(t *testing.T) {
	c := clients(t, 2)
	for i, size := range []int{4096, 32768, 131072, limit, limit + 1, maxIO} {
		seq := uint32(3*i + 1)
		first := c[0].encode(t, n.OP_READ, size, 0, true)
		other := c[1].encode(t, n.OP_READ, size, 0, true)
		if err := c[0].exchange(first, seq); err != nil {
			t.Fatal(err)
		}
		if err := c[1].exchange(other, uint32(2*i+1)); err != nil {
			t.Fatal(err)
		}
		if err := c[0].exchange(first, seq); err != nil {
			t.Fatal(err)
		}
		if err := c[1].exchange(c[1].encode(t, n.OP_READ, size, 2*maxIO-13, false), uint32(2*i+2)); err != nil {
			t.Fatal(err)
		}
		if err := c[0].exchange(c[0].encode(t, n.OP_WRITE, size, 0, false), seq+1); err != nil {
			t.Fatal(err)
		}
		for j := range size {
			c[0].data[maxIO+j] = byte(j + size + 17)
		}
		if err := c[0].exchange(c[0].encode(t, n.OP_READ, size, maxIO, false), seq+2); err != nil {
			t.Fatal(err)
		}
	}
}

// Generate a complete deterministic trace before timing. Each variant
// replays exactly the same per-slot sequence in a given round.
func trace(t testing.TB, cl *client, name string) []call {
	seed, err := strconv.ParseUint("0"+os.Getenv("NFS_SEED"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(seed, uint64(cl.slot)+1))
	writes := map[int]call{}
	calls := make([]call, 256)
	for i := range calls {
		op, size := n.OP_READ, 32768
		switch name {
		case "Getattr":
			op = n.OP_GETATTR
		case "Read32K", "Read32Kx4":
		case "Read128K":
			size = 128 << 10
		case "Write32K":
			op = n.OP_WRITE
		case "Write128K":
			op, size = n.OP_WRITE, 128<<10
		case "Alternating":
			size = 32768 + (i%2)*4
		case "Jitter":
			size = 32768 + rng.IntN(4097) - 2048
		case "Large":
			size = 512 << 10
		case "Metadata", "Mixed", "Mixed4":
			meta, read := 30, 50
			if name == "Metadata" {
				meta, read = 90, 8
			}
			roll := rng.IntN(100)
			if roll < meta {
				op = n.OP_GETATTR
			} else if roll >= meta+read {
				op = n.OP_WRITE
			}
			sizes := [...]int{1, 31, 1024, 4093, 4096, 8192, 16384, 32768, 65536, 131072, limit - 1, limit, limit + 1, maxIO}
			size = sizes[rng.IntN(len(sizes))]
			if rng.IntN(4) == 0 {
				size = 1 + rng.IntN(limit)
			}
		default:
			t.Fatalf("bad trace: %s", name)
		}
		// Reads stay in the immutable first half. Repeated writes of the
		// same size can share a pre-encoded buffer within a serial stream.
		off := min(rng.IntN(2048), maxIO-size)
		if op == n.OP_WRITE {
			if _, ok := writes[size]; !ok {
				writes[size] = cl.encode(t, op, size, 0, false)
			}
			calls[i] = writes[size]
		} else {
			calls[i] = cl.encode(t, op, size, off, false)
		}
	}
	return calls
}

func BenchmarkRPC(b *testing.B) {
	for _, name := range []string{"Getattr", "Read32K", "Read128K", "Write32K", "Write128K", "Alternating", "Jitter", "Large", "Metadata", "Mixed", "Mixed4", "Read32Kx4"} {
		b.Run(name, func(b *testing.B) {
			concurrency := 1
			if name == "Mixed4" || name == "Read32Kx4" {
				concurrency = 4
			}
			cs := clients(b, concurrency)
			traces := make([][]call, concurrency)
			for i, cl := range cs {
				traces[i] = trace(b, cl, name)
			}
			b.ReportAllocs()
			b.ResetTimer()
			var wg sync.WaitGroup
			for i, cl := range cs {
				wg.Go(func() {
					for j, k := i, 0; j < b.N; j, k = j+concurrency, k+1 {
						if err := cl.exchange(traces[i][k%len(traces[i])], uint32(k+1)); err != nil {
							b.Error(err)
							return
						}
					}
				})
			}
			wg.Wait()
			b.StopTimer()
		})
	}
}
