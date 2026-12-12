package doublebuffer

import (
	"container/list"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sync"

	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

type cacheKey struct {
	digest     digest.Digest
	executable bool
}

type cloneEntry struct {
	key      cacheKey
	name     path.Component
	loading  chan struct{}
	users    int
	position *list.Element
}

// CacheLimits bounds both published entries and in-flight reservations.
type CacheLimits struct {
	Files       int
	Bytes       int64
	MaxFileSize int64
}

// CloneCache is a private LRU for one trust domain. Its directory must be
// fresh and worker-only. Cloning also requires the same APFS volume as
// the workspaces. Only metadata is protected by mu. No filesystem or CAS
// call holds the lock.
type CloneCache struct {
	base       cas.FileFetcher
	private    filesystem.Directory
	limits     CacheLimits
	copyInputs bool

	mu       sync.Mutex
	entries  map[cacheKey]*cloneEntry
	lru      list.List
	bytes    int64
	evicting chan struct{}
	failure  error
}

// NewCloneCache retains the original per-file configuration.
func NewCloneCache(base cas.FileFetcher, private filesystem.Directory, files int, maxFileSize int64) (*CloneCache, error) {
	if files <= 0 || maxFileSize < 0 || maxFileSize > math.MaxInt64/int64(files) {
		return nil, errors.New("invalid cache size")
	}
	return NewBoundedCloneCache(base, private, CacheLimits{Files: files, Bytes: int64(files) * maxFileSize, MaxFileSize: maxFileSize})
}

// NewBoundedCloneCache requires a trusted direct CAS fetcher that creates
// files exclusively via OpenAppend, writes sequentially and closes before
// returning. The stock cas.NewCASFileFetcher satisfies this contract.
func NewBoundedCloneCache(base cas.FileFetcher, private filesystem.Directory, limits CacheLimits) (*CloneCache, error) {
	if base == nil || private == nil || limits.Files <= 0 || limits.Bytes < 0 || limits.MaxFileSize < 0 {
		return nil, errors.New("invalid clone cache configuration")
	}
	return &CloneCache{base: base, private: private, limits: limits, entries: make(map[cacheKey]*cloneEntry)}, nil
}

// NewCopyCache uses the same verified immutable cache on hosts without
// APFS clonefile. Never fall back to a hardlink into an action.
func NewCopyCache(base cas.FileFetcher, private filesystem.Directory, limits CacheLimits) (*CloneCache, error) {
	c, err := NewBoundedCloneCache(base, private, limits)
	if err != nil {
		return nil, err
	}
	c.copyInputs = true
	return c, nil
}

var copyBuffers = sync.Pool{New: func() any { return new([64 * 1024]byte) }}

func (c *CloneCache) copyInput(e *cloneEntry, dst filesystem.Directory, name path.Component) (err error) {
	src, err := c.private.OpenRead(e.name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	mode := os.FileMode(0444)
	if e.key.executable {
		mode = 0555
	}
	out, err := dst.OpenAppend(name, filesystem.CreateExcl(mode))
	if err != nil {
		return err
	}
	size := e.key.digest.GetSizeBytes()
	buf := copyBuffers.Get().(*[64 * 1024]byte)
	n, err := io.CopyBuffer(out, io.NewSectionReader(src, 0, size), buf[:])
	copyBuffers.Put(buf)
	if err == nil && n != size {
		err = io.ErrUnexpectedEOF
	}
	if err = errors.Join(err, out.Close()); err == nil {
		t := filesystem.DeterministicFileModificationTimestamp
		err = dst.Chtimes(name, t, t)
	}
	if err != nil {
		return errors.Join(err, dst.Remove(name))
	}
	return nil
}

func (c *CloneCache) remove(name path.Component) error {
	if err := c.private.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// evict releases mu around unlink. Keep the reservation charged until
// unlink succeeds. A failed unlink stops admission to avoid leaking disk.
func (c *CloneCache) evict(e *cloneEntry) error {
	c.evicting = make(chan struct{})
	c.lru.Remove(e.position)
	delete(c.entries, e.key)
	c.mu.Unlock()
	err := c.remove(e.name)
	c.mu.Lock()
	close(c.evicting)
	c.evicting = nil
	if err != nil {
		c.failure = err
		return err
	}
	c.bytes -= e.key.digest.GetSizeBytes()
	return nil
}

func (c *CloneCache) wait(ctx context.Context, done chan struct{}) error {
	c.mu.Unlock()
	defer c.mu.Lock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

// acquire returns a pinned entry, or nil to stream directly to the
// workspace. A canceled leader never poisons other callers for that key.
func (c *CloneCache) acquire(ctx context.Context, key cacheKey) (*cloneEntry, error) {
	n := key.digest.GetSizeBytes()
	if n > c.limits.MaxFileSize || n > c.limits.Bytes {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.failure != nil {
			return nil, c.failure
		}
		spec := isSpeculative(ctx)
		if e := c.entries[key]; e != nil {
			if e.loading != nil {
				if err := c.wait(ctx, e.loading); err != nil {
					return nil, err
				}
				continue
			}
			e.users++
			if !spec {
				c.lru.MoveToFront(e.position)
			}
			return e, nil
		}
		if len(c.entries) < c.limits.Files && c.bytes <= c.limits.Bytes-n && c.evicting == nil {
			break
		}
		// Speculation may use spare capacity but never displace a real hit.
		if spec {
			return nil, nil
		}
		if c.evicting != nil {
			if err := c.wait(ctx, c.evicting); err != nil {
				return nil, err
			}
			continue
		}
		victim := c.lru.Back()
		for victim != nil && victim.Value.(*cloneEntry).users != 0 {
			victim = victim.Prev()
		}
		if victim == nil {
			return nil, nil
		} // All entries pinned or loading.
		if err := c.evict(victim.Value.(*cloneEntry)); err != nil {
			return nil, err
		}
	}
	e := &cloneEntry{key: key, loading: make(chan struct{}), users: 1}
	c.entries[key] = e
	c.bytes += n
	c.mu.Unlock()
	e.name = path.MustNewComponent(rand.Text())
	err := c.fetch(ctx, key, c.private, e.name)
	var cleanupErr error
	if err != nil {
		cleanupErr = c.remove(e.name)
	}
	c.mu.Lock()
	close(e.loading)
	e.loading = nil
	if err != nil {
		delete(c.entries, key)
		c.bytes -= n
		if cleanupErr != nil {
			c.failure = cleanupErr
		}
		return nil, errors.Join(err, cleanupErr)
	}
	if isSpeculative(ctx) {
		e.position = c.lru.PushBack(e)
	} else {
		e.position = c.lru.PushFront(e)
	}
	return e, nil
}

func (c *CloneCache) GetFile(ctx context.Context, d digest.Digest, dst filesystem.Directory, name path.Component, executable bool) error {
	if d == digest.BadDigest {
		return errors.New("missing file digest")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := cacheKey{d, executable}
	e, err := c.acquire(ctx, key)
	if err != nil {
		return err
	}
	if e == nil {
		return c.fetch(ctx, key, dst, name)
	}
	defer func() { c.mu.Lock(); e.users--; c.mu.Unlock() }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.copyInputs {
		return c.copyInput(e, dst, name)
	}
	if err := c.private.Clonefile(e.name, dst, name); err != nil {
		return fmt.Errorf("clone CAS input %s: %w", d, err)
	}
	return nil
}

// Hash precisely the bytes accepted by the appender. This avoids reopening
// and rereading every miss, including the 32 KiB io.Copy scratch allocation.
type verifyingDirectory struct {
	filesystem.Directory
	name   path.Component
	writer *verifyingAppender
}

func (d *verifyingDirectory) OpenAppend(name path.Component, mode filesystem.CreationMode) (filesystem.FileAppender, error) {
	if name != d.name || d.writer.FileAppender != nil {
		return nil, errors.New("unexpected CAS write")
	}
	w, err := d.Directory.OpenAppend(name, mode)
	if err != nil {
		return nil, err
	}
	d.writer.FileAppender = w
	return d.writer, nil
}

type verifyingAppender struct {
	filesystem.FileAppender
	digest    *digest.Generator
	remaining int64
	closed    bool
	err       error
}

func (w *verifyingAppender) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		w.err = errors.New("oversized CAS file")
		return 0, w.err
	}
	n, err := w.FileAppender.Write(p)
	w.digest.Write(p[:n])
	w.remaining -= int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.err = err
	}
	return n, err
}

func (w *verifyingAppender) Close() error {
	w.closed = true
	w.err = errors.Join(w.err, w.FileAppender.Close())
	return w.err
}

func (c *CloneCache) fetch(ctx context.Context, key cacheKey, dir filesystem.Directory, name path.Component) error {
	d := key.digest
	n := d.GetSizeBytes()
	w := &verifyingAppender{digest: d.GetDigestFunction().NewGenerator(n), remaining: n}
	checked := &verifyingDirectory{Directory: dir, name: name, writer: w}
	err := c.base.GetFile(ctx, d, checked, name, key.executable)
	if !w.closed && w.FileAppender != nil {
		return errors.Join(err, errors.New("CAS writer left open"), w.Close())
	}
	if err != nil || w.err != nil {
		return errors.Join(err, w.err)
	}
	if !w.closed || w.remaining != 0 || w.digest.Sum() != d {
		return fmt.Errorf("digest mismatch for CAS input %s", d)
	}
	info, err := dir.Lstat(name)
	if err != nil {
		return err
	}
	if info.Type() != filesystem.FileTypeRegularFile || info.IsExecutable() != key.executable {
		return errors.New("unexpected CAS input type or mode")
	}
	return nil
}
