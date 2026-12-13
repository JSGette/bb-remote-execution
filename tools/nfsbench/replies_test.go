package nfsbench

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/buildbarn/go-xdr/pkg/protocols/rpcv2"
	"github.com/buildbarn/go-xdr/pkg/rpcserver"
)

// The first argument controls a synthetic RPC verifier. Keep the final
// record length constant while moving the boundary between header and body.
type echoVerifier struct{}

func (echoVerifier) Authenticate(ctx context.Context, _ *rpcv2.OpaqueAuth, v *rpcv2.OpaqueAuth) (context.Context, rpcv2.OpaqueAuth, rpcv2.AuthStat) {
	return ctx, *v, rpcv2.AUTH_OK
}

func replyServer() *rpcserver.Server {
	return rpcserver.NewServer(map[uint32]rpcserver.Service{
		1: func(_ context.Context, size, pattern uint32, r io.ReadCloser, newValue func(int) io.Writer) (rpcv2.AcceptedReplyData, error) {
			if err := r.Close(); err != nil {
				return nil, err
			}
			w := newValue(int(size))
			p := bytes.Repeat([]byte{byte(pattern)}, int(size))
			// Exercise multiple writes, including a split inside an XDR word.
			mid := len(p) / 3
			if _, err := w.Write(p[:mid]); err != nil {
				return nil, err
			}
			_, err := w.Write(p[mid:])
			return &rpcv2.AcceptedReplyData_SUCCESS{}, err
		},
	}, echoVerifier{})
}

type cutWriter struct{ n int }

func (w cutWriter) Write(p []byte) (int, error) { return min(w.n, len(p)-1), io.ErrClosedPipe }

func appendWords(b []byte, words ...uint32) []byte {
	for _, w := range words {
		b = binary.BigEndian.AppendUint32(b, w)
	}
	return b
}

func verifyRecord(s *rpcserver.Server, total, vsize int, id uint32, disconnect bool) error {
	// 4 marker bytes, a 24-byte accepted reply, then verifier data and payload.
	vsize = min(vsize, total-28)
	size := total - 28 - vsize
	verifier := bytes.Repeat([]byte{byte(id + 73)}, vsize)
	req := appendWords(nil, 0x80000000|uint32(40+vsize), id, 0, 2, 1, uint32(size), id, 0, 0, 1, uint32(vsize))
	req = append(req, verifier...)
	if disconnect {
		if err := s.HandleConnection(bytes.NewReader(req), cutWriter{total / 2}); !errors.Is(err, io.ErrClosedPipe) {
			return fmt.Errorf("partial write returned %v", err)
		}
		return nil
	}
	var out bytes.Buffer
	if err := s.HandleConnection(bytes.NewReader(req), &out); err != nil {
		return err
	}
	want := appendWords(nil, 0x80000000|uint32(total-4), id, 1, 0, 1, uint32(vsize))
	want = appendWords(append(want, verifier...), 0)
	want = append(want, bytes.Repeat([]byte{byte(id)}, size)...)
	if !bytes.Equal(out.Bytes(), want) {
		return fmt.Errorf("mismatched reply xid=%d total=%d verifier=%d received=%d", id, total, vsize, out.Len())
	}
	return nil
}

func FuzzReplyReuse(f *testing.F) {
	for _, total := range []uint32{28, 4092, 4096, 4100, 32768, 260<<10 - 4, 260 << 10, 260<<10 + 4} {
		f.Add(total, uint32(32768), byte(8), true)
	}
	f.Fuzz(func(t *testing.T, a, b uint32, width byte, fail bool) {
		s := replyServer()
		for i, val := range []uint32{a, a, b, b, a, a} {
			total := max(28, int(val%(300<<10))&^3)
			if err := verifyRecord(s, total, (i%2)*int(width%101)*4, uint32(1000+i), fail && i == 2); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestConcurrentReplies(t *testing.T) {
	s := replyServer()
	var wg sync.WaitGroup
	for j := range 8 {
		wg.Go(func() {
			for i := range 100 {
				if err := verifyRecord(s, []int{4096, 32768, 32768, 32768, 260 << 10}[i%5], 4*((i+j)%50), uint32(j*100+i), i%13 == 0); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}
