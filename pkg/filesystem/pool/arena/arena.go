// Package arena provides bounded, generation-scoped pools for scratch
// files. Each pool uses a private temporary file and requires no mount.
package arena

import (
	"context"
	"errors"
	"math"
	"os"
	"sync"
	"sync/atomic"

	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-storage/pkg/filesystem"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	ErrBusy  = errors.New("sector bank in use")
	ErrStale = errors.New("inactive sector generation")
)

// cursor owns one half-open range of zero-based device offsets. FilePool
// uses one-based sector numbers, reserving zero for sparse holes.
type cursor struct {
	base, capacity uint32
	used           atomic.Uint32
}

func (c *cursor) AllocateContiguous(maximum int) (uint32, int, error) {
	if maximum <= 0 {
		return 0, 0, status.Error(codes.InvalidArgument, "nonpositive sector request")
	}
	for {
		used := c.used.Load()
		if used == c.capacity {
			return 0, 0, status.Error(codes.ResourceExhausted, "action sector budget exhausted")
		}
		count := uint32(min(uint64(maximum), uint64(c.capacity-used)))
		if c.used.CompareAndSwap(used, used+count) {
			return c.base + used + 1, int(count), nil
		}
	}
}

// No reuse within a generation, even on truncate or failed writes. This
// makes file release independent of its fragmentation and sector count.
func (*cursor) FreeContiguous(uint32, int) {}
func (*cursor) FreeList([]uint32)          {}

type bank struct {
	cursor   cursor
	pool     pool.FilePool
	maxBytes int64
	mu       sync.Mutex
	current  *Generation
	closed   bool
}

// Banks partitions a single file into one or two disjoint ranges. Keep it alive
// for the lifetime of a slot. The backing descriptor is never exported.
type Banks struct {
	device *os.File
	banks  []bank
}

// Pair preserves the original two-bank API.
type Pair = Banks

func NewPair(parent string, sectorsPerBank uint32, sectorSize int) (*Banks, error) {
	return New(parent, 2, sectorsPerBank, sectorSize)
}

// New creates a sparse, owner-only file and immediately unlinks it.
// Sizing is a logical limit, not a reservation of physical disk space.
func New(parent string, count int, sectorsPerBank uint32, sectorSize int) (*Banks, error) {
	if count != 1 && count != 2 {
		return nil, errors.New("expected one or two banks")
	}
	if sectorsPerBank == 0 || sectorsPerBank > math.MaxUint32/2 || sectorSize < 512 || sectorSize > 1<<20 || sectorSize&(sectorSize-1) != 0 {
		return nil, errors.New("invalid sector geometry")
	}
	size := int64(sectorsPerBank) * int64(sectorSize)
	f, err := os.CreateTemp(parent, "bb-sectors-")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(f.Name()); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if err := f.Truncate(int64(count) * size); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	p := &Banks{device: f, banks: make([]bank, count)}
	for i := range p.banks {
		b := &p.banks[i]
		b.cursor.base = uint32(i) * sectorsPerBank
		b.cursor.capacity = sectorsPerBank
		b.maxBytes = size
		b.pool = pool.NewBlockDeviceBackedFilePool(f, &b.cursor, sectorSize)
	}
	return p, nil
}

// Begin returns a new capability for a single bank. The pointer identity
// distinguishes attempts, including stale resets after the bank is reused.
func (p *Banks) Begin(index int) (*Generation, error) {
	if index < 0 || index >= len(p.banks) {
		return nil, errors.New("invalid bank index")
	}
	b := &p.banks[index]
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, os.ErrClosed
	}
	if b.current != nil {
		return nil, ErrBusy
	}
	g := &Generation{bank: b}
	b.current = g
	return g, nil
}

// Close refuses to invalidate any active generation.
func (p *Banks) Close() error {
	for i := range p.banks {
		b := &p.banks[i]
		b.mu.Lock()
		defer b.mu.Unlock()
		if g := b.current; g != nil && (g.failure == nil || g.open != 0) {
			return ErrBusy
		}
	}
	if p.banks[0].closed {
		return os.ErrClosed
	}
	for i := range p.banks {
		p.banks[i].closed = true
	}
	return p.device.Close()
}

// Generation implements pool.FilePool. A closed file cannot be reopened.
// All generation lifecycle fields are protected by bank.mu.
type Generation struct {
	bank    *bank
	open    uint64
	sealed  bool
	drained chan struct{}
	failure error
}

var _ pool.FilePool = (*Generation)(nil)

func (g *Generation) NewFile(source pool.HoleSource, size uint64) (filesystem.FileReadWriter, error) {
	b := g.bank
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current != g || g.sealed {
		return nil, ErrStale
	}
	if size > uint64(b.maxBytes) {
		return nil, tooLarge()
	}
	if source == nil {
		return nil, errors.New("missing hole source")
	}
	f, err := b.pool.NewFile(source, size)
	if err != nil {
		return nil, err
	}
	g.open++
	return &file{generation: g, inner: f}, nil
}

// Seal rejects new files. It reports whether Reset can proceed without
// waiting, and the number of sectors allocated so far. Existing handles
// may still write until their final close.
func (g *Generation) Seal() (bool, uint32, error) {
	b := g.bank
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current != g {
		return false, 0, ErrStale
	}
	g.sealed = true
	return g.open == 0, b.cursor.used.Load(), g.failure
}

// Reset seals admission and waits for every file (including deferred
// readers) to close. Cancellation leaves the bank sealed and retryable.
// After the drain the entire range is released by one cursor store. This
// does not erase bytes. The underlying FilePool initializes new sectors,
// including partial-write padding, before it publishes their mappings.
func (g *Generation) Reset(ctx context.Context) error {
	b := g.bank
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current != g {
		return ErrStale
	}
	g.sealed = true
	if g.open != 0 {
		if g.drained == nil {
			g.drained = make(chan struct{})
		}
		b.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-g.drained:
		}
		b.mu.Lock()
		if b.current != g {
			return ErrStale
		}
	}
	if g.failure != nil {
		return g.failure
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.cursor.used.Store(0)
	b.current = nil
	return nil
}

func tooLarge() error { return status.Error(codes.ResourceExhausted, "file exceeds sector bank size") }

// Guard close against in-flight I/O. Once open reaches zero no old
// handle can address a sector in the next generation.
type file struct {
	generation *Generation
	mu         sync.RWMutex
	inner      filesystem.FileReadWriter
}

func (f *file) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inner == nil {
		return os.ErrClosed
	}
	err := f.inner.Close()
	f.inner = nil
	g := f.generation
	g.bank.mu.Lock()
	defer g.bank.mu.Unlock()
	if err != nil && g.failure == nil {
		g.failure = err
		g.sealed = true
	}
	g.open--
	if g.open == 0 && g.drained != nil {
		close(g.drained)
	}
	return err
}

func (f *file) ReadAt(p []byte, off int64) (int, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.inner == nil {
		return 0, os.ErrClosed
	}
	return f.inner.ReadAt(p, off)
}

func (f *file) WriteAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inner == nil {
		return 0, os.ErrClosed
	}
	if off > f.generation.bank.maxBytes-int64(len(p)) {
		return 0, tooLarge()
	}
	return f.inner.WriteAt(p, off)
}

func (f *file) Len() (int64, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.inner == nil {
		return 0, os.ErrClosed
	}
	return f.inner.Len()
}

func (f *file) Truncate(size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inner == nil {
		return os.ErrClosed
	}
	if size > f.generation.bank.maxBytes {
		return tooLarge()
	}
	return f.inner.Truncate(size)
}

func (f *file) GetNextRegionOffset(off int64, kind filesystem.RegionType) (int64, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.inner == nil {
		return 0, os.ErrClosed
	}
	return f.inner.GetNextRegionOffset(off, kind)
}

func (f *file) Sync() error {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.inner == nil {
		return os.ErrClosed
	}
	return f.inner.Sync()
}
