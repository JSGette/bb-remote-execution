package arena

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newPair(t *testing.T, capacity uint32) *Pair {
	t.Helper()
	dir := t.TempDir()
	p, err := NewPair(dir, capacity, 512)
	require.NoError(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p
}

func TestGeometry(t *testing.T) {
	for _, c := range []struct {
		sectors uint32
		size    int
	}{{0, 512}, {math.MaxUint32/2 + 1, 512}, {1, 513}, {1, 0}, {1, 1 << 21}} {
		_, err := NewPair(t.TempDir(), c.sectors, c.size)
		require.Error(t, err)
	}
	p, err := NewPair(t.TempDir(), 1, 512)
	require.NoError(t, err)
	_, err = p.Begin(2)
	require.Error(t, err)
	require.NoError(t, p.Close())
	_, err = p.Begin(0)
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestBankBoundariesAndReuse(t *testing.T) {
	p := newPair(t, 2)
	ctx := t.Context()
	g, err := p.Begin(0)
	require.NoError(t, err)
	f, err := g.NewFile(pool.ZeroHoleSource, 0)
	require.NoError(t, err)
	_, err = f.WriteAt(bytes.Repeat([]byte{0xab}, 1024), 0)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(0))
	_, err = f.WriteAt([]byte{1}, 0)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.NoError(t, f.Close())
	require.NoError(t, g.Reset(ctx))
	h, err := p.Begin(1)
	require.NoError(t, err)
	sibling, err := h.NewFile(pool.ZeroHoleSource, 0)
	require.NoError(t, err)
	_, err = sibling.WriteAt([]byte{1}, 0)
	require.NoError(t, err)
	next, err := p.Begin(0)
	require.NoError(t, err)
	require.ErrorIs(t, g.Reset(ctx), ErrStale)
	_, err = g.NewFile(pool.ZeroHoleSource, 0)
	require.ErrorIs(t, err, ErrStale)
	_, err = f.WriteAt([]byte{42}, 0)
	require.ErrorIs(t, err, os.ErrClosed)
	_, err = next.NewFile(pool.ZeroHoleSource, 1025)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	fresh, err := next.NewFile(pool.ZeroHoleSource, 1024)
	require.NoError(t, err)
	_, err = fresh.WriteAt([]byte{42}, 15)
	require.NoError(t, err)
	_, err = fresh.WriteAt([]byte{42}, math.MaxInt64)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	got := make([]byte, 1024)
	n, err := fresh.ReadAt(got, 0)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, 1024, n)
	want := make([]byte, 1024)
	want[15] = 42
	require.Equal(t, want, got)
	_, err = sibling.ReadAt(got[:1], 0)
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, byte(1), got[0])
	require.NoError(t, fresh.Close())
	require.NoError(t, next.Reset(ctx))
	require.NoError(t, sibling.Close())
	require.NoError(t, h.Reset(ctx))
}

func TestLateRelease(t *testing.T) {
	p := newPair(t, 1)
	g, err := p.Begin(0)
	require.NoError(t, err)
	f, err := g.NewFile(pool.ZeroHoleSource, 0)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, g.Reset(ctx), context.Canceled)
	require.ErrorIs(t, p.Close(), ErrBusy)
	_, err = p.Begin(0)
	require.ErrorIs(t, err, ErrBusy)
	_, err = g.NewFile(pool.ZeroHoleSource, 0)
	require.ErrorIs(t, err, ErrStale)
	done := make(chan error, 1)
	waitCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	go func() { done <- g.Reset(waitCtx) }()
	other, err := p.Begin(1)
	require.NoError(t, err)
	require.NoError(t, other.Reset(t.Context()))
	require.NoError(t, f.Close())
	require.ErrorIs(t, f.Close(), os.ErrClosed)
	require.NoError(t, <-done)
	require.ErrorIs(t, g.Reset(t.Context()), ErrStale)
}

type brokenSource struct{ pool.HoleSource }

func (brokenSource) Close() error { return io.ErrUnexpectedEOF }

func TestFailedCloseQuarantinesBank(t *testing.T) {
	p := newPair(t, 1)
	g, err := p.Begin(1)
	require.NoError(t, err)
	f, err := g.NewFile(brokenSource{pool.ZeroHoleSource}, 0)
	require.NoError(t, err)
	require.ErrorIs(t, f.Close(), io.ErrUnexpectedEOF)
	require.ErrorIs(t, g.Reset(t.Context()), io.ErrUnexpectedEOF)
	_, err = p.Begin(1)
	require.ErrorIs(t, err, ErrBusy)
}

func TestConcurrentAllocations(t *testing.T) {
	c := cursor{base: 4096, capacity: 4096}
	seen := make(chan uint32, 4096)
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			for {
				start, count, err := c.AllocateContiguous(7)
				if status.Code(err) == codes.ResourceExhausted {
					return
				}
				if err != nil || count <= 0 {
					t.Errorf("unexpected allocation %d, %v", count, err)
					return
				}
				for i := range count {
					seen <- start + uint32(i)
				}
			}
		})
	}
	group.Wait()
	close(seen)
	unique := map[uint32]bool{}
	for s := range seen {
		require.True(t, s > 4096 && s <= 8192 && !unique[s])
		unique[s] = true
	}
	require.Len(t, unique, 4096)
}

// Measure generation management alone, excluding file I/O and FUSE release.
func BenchmarkGeneration(b *testing.B) {
	for _, n := range []int{1, 1024, 1 << 20} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			p, err := NewPair(b.TempDir(), uint32(n), 512)
			if err != nil {
				b.Fatal(err)
			}
			defer p.Close()
			ctx := b.Context()
			for b.Loop() {
				g, err := p.Begin(0)
				if err != nil {
					b.Fatal(err)
				}
				if _, _, err := g.bank.cursor.AllocateContiguous(n); err != nil {
					b.Fatal(err)
				}
				if err := g.Reset(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestOneBank(t *testing.T) {
	dir := t.TempDir()
	for _, count := range []int{-1, 0, 3} {
		_, err := New(dir, count, 4, 4096)
		require.Error(t, err)
	}
	banks, err := New(dir, 1, 4, 4096)
	require.NoError(t, err)
	info, err := banks.device.Stat()
	require.NoError(t, err)
	require.Equal(t, int64(4*4096), info.Size())
	_, err = banks.Begin(1)
	require.Error(t, err)
	for range 4 {
		g, err := banks.Begin(0)
		require.NoError(t, err)
		start, n, err := g.bank.cursor.AllocateContiguous(4)
		require.NoError(t, err)
		require.Equal(t, uint32(1), start)
		require.Equal(t, 4, n)
		require.NoError(t, g.Reset(t.Context()))
	}
	require.NoError(t, banks.Close())
}
