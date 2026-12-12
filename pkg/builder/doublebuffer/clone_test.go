//go:build darwin || linux

package doublebuffer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

func testCloneDir(t testing.TB) filesystem.Directory {
	d := openDirectory(t, t.TempDir())
	// Cache policy tests emulate clonefile independently of the host.
	return copyDirectory{d}
}

func TestCacheLRUAndSpeculativeBypass(t *testing.T) {
	f := newFixture()
	c, err := NewBoundedCloneCache(f, testCloneDir(t), CacheLimits{Files: 3, Bytes: 8, MaxFileSize: 8})
	if err != nil {
		t.Fatal(err)
	}
	dst := openDirectory(t, t.TempDir())
	ctx := t.Context()
	spec := &atomic.Bool{}
	spec.Store(true)
	hint := context.WithValue(ctx, speculationKey{}, spec)
	i := 0
	get := func(ctx context.Context, data string, gets int64) {
		t.Helper()
		d := hash([]byte(data))
		f.data[d] = []byte(data)
		i++
		if err := c.GetFile(ctx, d, dst, path.MustNewComponent(fmt.Sprint(i)), false); err != nil {
			t.Fatal(err)
		}
		if got := f.gets.Load(); got != gets || c.bytes > 8 || len(c.entries) > 3 {
			t.Fatalf("step %d: %d downloads, %d bytes", i, got, c.bytes)
		}
	}
	get(ctx, "aaaa", 1)
	get(ctx, "bbbb", 2)
	get(ctx, "aaaa", 2)
	get(hint, "cccc", 3)
	get(hint, "bbbb", 3) // No promotion for speculative hits.
	get(ctx, "cccc", 4)  // Evict bbbb.
	get(ctx, "aaaa", 4)
	get(ctx, "bbbb", 5)
	get(ctx, "large-file", 6)
	get(ctx, "aaaa", 6)
	get(ctx, "12345678", 7)
	if len(c.entries) != 1 {
		t.Fatal("byte limit did not evict both smaller files")
	}
}

type stalledFetcher struct {
	*fixture
	blocked digest.Digest
	started chan struct{}
	release chan struct{}
}

func (f stalledFetcher) GetFile(ctx context.Context, d digest.Digest, dir filesystem.Directory, name path.Component, x bool) error {
	if d == f.blocked {
		select {
		case f.started <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-f.release:
		}
	}
	return f.fixture.GetFile(ctx, d, dir, name, x)
}

func TestCacheCanceledWaiterAndIndependentMiss(t *testing.T) {
	f := newFixture()
	a, b := hash([]byte("a")), hash([]byte("b"))
	f.data[a], f.data[b] = []byte("a"), []byte("b")
	base := stalledFetcher{f, a, make(chan struct{}, 1), make(chan struct{})}
	c, err := NewCloneCache(base, testCloneDir(t), 2, 8)
	if err != nil {
		t.Fatal(err)
	}
	dst := openDirectory(t, t.TempDir())
	done := make(chan error, 1)
	go func() { done <- c.GetFile(t.Context(), a, dst, path.MustNewComponent("a"), false) }()
	<-base.started
	defer func() {
		close(base.release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	// Observe the waiter's call to Done rather than sleeping.
	ctx, cancel := context.WithCancel(t.Context())
	entered := make(chan struct{}, 1)
	waiter := make(chan error, 1)
	go func() {
		waiter <- c.GetFile(observedContext{ctx, entered}, a, dst, path.MustNewComponent("wait"), false)
	}()
	<-entered
	cancel()
	if err := <-waiter; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.GetFile(t.Context(), b, dst, path.MustNewComponent("b"), false); err != nil {
		t.Fatal(err)
	}
}

type observedContext struct {
	context.Context
	entered chan struct{}
}

func (c observedContext) Done() <-chan struct{} {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

type stalledClone struct {
	filesystem.Directory
	started chan struct{}
	release chan struct{}
}

func (d stalledClone) Clonefile(old path.Component, to filesystem.Directory, name path.Component) error {
	close(d.started)
	<-d.release
	return d.Directory.Clonefile(old, to, name)
}
func TestCachePinSurvivesCapacityPressure(t *testing.T) {
	f := newFixture()
	a, b := hash([]byte("a")), hash([]byte("b"))
	f.data[a], f.data[b] = []byte("a"), []byte("b")
	private := stalledClone{testCloneDir(t), make(chan struct{}), make(chan struct{})}
	c, err := NewCloneCache(f, private, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	dst := openDirectory(t, t.TempDir())
	done := make(chan error, 1)
	go func() { done <- c.GetFile(t.Context(), a, dst, path.MustNewComponent("a"), false) }()
	<-private.started
	err = c.GetFile(t.Context(), b, dst, path.MustNewComponent("b"), false)
	close(private.release)
	if err := errors.Join(err, <-done); err != nil {
		t.Fatal(err)
	}
	if len(c.entries) != 1 || c.entries[cacheKey{a, false}] == nil {
		t.Fatal("pinned entry evicted")
	}
}

type writeOnlyDirectory struct{ filesystem.Directory }

func (writeOnlyDirectory) OpenRead(path.Component) (filesystem.FileReader, error) {
	return nil, os.ErrPermission
}

func BenchmarkVerifiedFill(b *testing.B) {
	f := newFixture()
	key := cacheKey{hash(make([]byte, 4096)), false}
	f.data[key.digest] = make([]byte, 4096)
	dir := writeOnlyDirectory{openDirectory(b, b.TempDir())}
	c, err := NewCloneCache(f, dir, 1, 4096)
	if err != nil {
		b.Fatal(err)
	}
	name := path.MustNewComponent("input")
	b.ReportAllocs()
	b.SetBytes(4096)
	b.ResetTimer()
	for range b.N {
		if err := c.fetch(b.Context(), key, dir, name); err != nil {
			b.Fatal(err)
		}
		if err := dir.Remove(name); err != nil {
			b.Fatal(err)
		}
	}
}
