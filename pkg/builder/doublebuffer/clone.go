package doublebuffer

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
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
	mu   sync.Mutex
	key  cacheKey
	name path.Component
}

// CloneCache is a direct-mapped cache for one trust domain. Each bucket
// holds at most one file, including its in-progress download. Its lock
// pins the file until Clonefile returns. The directory must be fresh,
// private to this process and on the same APFS volume as the banks.
type CloneCache struct {
	base        cas.FileFetcher
	private     filesystem.Directory
	seed        maphash.Seed
	entries     []cloneEntry
	maxFileSize int64
}

// NewCloneCache bounds logical storage by buckets * maxFileSize. Larger
// inputs bypass the cache and go directly through the supplied CAS fetcher.
// Use a direct CAS fetcher, never a hardlinking or shared writable fetcher.
func NewCloneCache(base cas.FileFetcher, private filesystem.Directory, buckets int, maxFileSize int64) (*CloneCache, error) {
	if base == nil || private == nil || buckets <= 0 || maxFileSize < 0 {
		return nil, errors.New("invalid clone cache configuration")
	}
	return &CloneCache{base: base, private: private, seed: maphash.MakeSeed(), entries: make([]cloneEntry, buckets), maxFileSize: maxFileSize}, nil
}

func (c *CloneCache) GetFile(ctx context.Context, d digest.Digest, dst filesystem.Directory, name path.Component, executable bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d == digest.BadDigest {
		return errors.New("missing file digest")
	}
	if d.GetSizeBytes() > c.maxFileSize {
		return c.base.GetFile(ctx, d, dst, name, executable)
	}
	key := cacheKey{d, executable}
	e := &c.entries[maphash.Comparable(c.seed, key)%uint64(len(c.entries))]
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.key != key {
		if e.key.digest != digest.BadDigest {
			if err := c.private.Remove(e.name); err != nil && !os.IsNotExist(err) {
				return err
			}
			e.key = cacheKey{}
		}
		tmp := path.MustNewComponent(rand.Text())
		if err := c.populate(ctx, d, tmp, executable); err != nil {
			if removeErr := c.private.Remove(tmp); removeErr != nil && !os.IsNotExist(removeErr) {
				return errors.Join(err, removeErr)
			}
			return err
		}
		// Publish only after the writer is closed and the bytes verified.
		e.name = tmp
		e.key = key
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.private.Clonefile(e.name, dst, name); err != nil {
		return fmt.Errorf("clone CAS input %s: %w", d, err)
	}
	return nil
}

func (c *CloneCache) populate(ctx context.Context, d digest.Digest, name path.Component, executable bool) (err error) {
	if err := c.base.GetFile(ctx, d, c.private, name, executable); err != nil {
		return err
	}
	info, err := c.private.Lstat(name)
	if err != nil {
		return err
	}
	if info.Type() != filesystem.FileTypeRegularFile || info.IsExecutable() != executable {
		return errors.New("unexpected CAS input type or mode")
	}
	r, err := c.private.OpenRead(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	n, err := r.Len()
	if err != nil {
		return err
	}
	if n != d.GetSizeBytes() {
		return fmt.Errorf("wrong size for CAS input %s", d)
	}
	g := d.GetDigestFunction().NewGenerator(n)
	if _, err := io.Copy(g, io.NewSectionReader(r, 0, n)); err != nil {
		return err
	}
	if g.Sum() != d {
		return fmt.Errorf("digest mismatch for CAS input %s", d)
	}
	return nil
}
