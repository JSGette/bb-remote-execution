//go:build darwin || linux

package doublebuffer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"
)

// NativeStorage runs Buildbarn's eager input walker under a new private
// parent. It is for trusted benchmarks. It neither grants runner UIDs access
// nor provisions host isolation. Call Close only after draining the slot.
type NativeStorage struct {
	parent    string
	dirs      cas.DirectoryFetcher
	files     cas.FileFetcher
	downloads *semaphore.Weighted
	budget    *IOBudget
	banks     [2]nativeBank
}

type nativeBank struct {
	root   *os.Root
	device uint64
	lease  Lease
}

// NewNativeStorage creates two persistent directories under a new temporary
// directory. Existing data in parent is never adopted or cleaned.
func NewNativeStorage(parent string, dirs cas.DirectoryFetcher, files cas.FileFetcher, parallelism int64) (*NativeStorage, error) {
	budget, err := NewIOBudget(parallelism, parallelism, 2)
	if err != nil {
		return nil, err
	}
	// One slot runs at most one input walk. The walker already limits
	// concurrent file requests. Avoid a second semaphore per file.
	return newNativeStorage(parent, dirs, files, budget)
}

// NewNativeStorageWithBudget shares limits across execution slots. The
// local semaphore only bounds the number of goroutines spawned per walk.
func NewNativeStorageWithBudget(parent string, dirs cas.DirectoryFetcher, files cas.FileFetcher, budget *IOBudget) (*NativeStorage, error) {
	if dirs == nil || files == nil || budget == nil || budget.concurrency <= 0 {
		return nil, errors.New("invalid native storage configuration")
	}
	return newNativeStorage(parent, limitedDirectories{dirs, budget}, limitedFiles{files, budget}, budget)
}

func newNativeStorage(parent string, dirs cas.DirectoryFetcher, files cas.FileFetcher, budget *IOBudget) (*NativeStorage, error) {
	if dirs == nil || files == nil {
		return nil, errors.New("missing input fetcher")
	}
	dir, err := os.MkdirTemp(parent, "bb-banks-")
	if err != nil {
		return nil, err
	}
	s := &NativeStorage{
		parent:    dir,
		budget:    budget,
		dirs:      dirs,
		files:     files,
		downloads: semaphore.NewWeighted(budget.concurrency),
	}
	for i := range s.banks {
		bank := filepath.Join(dir, fmt.Sprint(i))
		if err := os.Mkdir(bank, 0700); err != nil {
			return nil, errors.Join(err, s.Close())
		}
		root, err := os.OpenRoot(bank)
		if err != nil {
			os.Remove(bank)
			return nil, errors.Join(err, s.Close())
		}
		s.banks[i].root = root
		info, err := root.Stat(".")
		if err != nil {
			return nil, errors.Join(err, s.Close())
		}
		s.banks[i].device = uint64(info.Sys().(*syscall.Stat_t).Dev)
	}
	return s, nil
}

// InputPath is for the trusted runner adapter during Run and UploadAndFlush.
// Paths stay stable for a given bank and must never outlive their lease.
func (s *NativeStorage) InputPath(l Lease) string {
	return filepath.Join(s.banks[l.Bank].root.Name(), "root")
}

func (s *NativeStorage) Prepare(ctx context.Context, l Lease, d digest.Digest) error {
	b := &s.banks[l.Bank]
	if l.ID == "" || b.lease.ID != "" {
		return fmt.Errorf("%w: bank is not available", ErrQuarantined)
	}
	if err := b.root.Mkdir("root", 0700); err != nil {
		return fmt.Errorf("%w: create root: %w", ErrQuarantined, err)
	}
	b.lease = l
	dir, err := filesystem.NewLocalDirectory(path.LocalFormat.NewParser(s.InputPath(l)))
	if err != nil {
		return err
	}
	// Only input population is delegated. Output upload belongs to the caller.
	bd := builder.NewNaiveBuildDirectory(dir, s.dirs, s.files, s.downloads, nil)
	err = bd.MergeDirectoryContents(ctx, nil, d, nil)
	if closeErr := bd.Close(); closeErr != nil {
		return errors.Join(err, ErrQuarantined, closeErr)
	}
	return err
}

// removeTree only accepts a single component obtained from readdir or
// the constant "root". Every descent uses O_NOFOLLOW on a quiescent tree.
// Check device and inode on the opened descriptor before deleting children.
func removeTree(parent int, name string, device uint64) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if uint64(st.Dev) != device {
		return errors.New("unexpected filesystem boundary")
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(parent, name, 0)
	}
	for {
		fd, err := unix.Openat(parent, name, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		child := os.NewFile(uintptr(fd), name)
		removed, err := removeChildren(child, device, st.Ino)
		if err := errors.Join(err, child.Close()); err != nil {
			return err
		}
		err = unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
		// Deletion can shift readdir offsets. Rescan only when entries
		// remain and the previous pass actually made progress.
		if err != unix.ENOTEMPTY || !removed {
			return err
		}
	}
}

func removeChildren(dir *os.File, device uint64, inode uint64) (bool, error) {
	fd := int(dir.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false, err
	}
	if uint64(st.Dev) != device || st.Ino != inode {
		return false, errors.New("directory changed during cleanup")
	}
	removed := false
	for {
		names, err := dir.Readdirnames(256)
		if err != nil && err != io.EOF {
			return false, err
		}
		for _, name := range names {
			if err := removeTree(fd, name, device); err != nil {
				return false, fmt.Errorf("remove %q: %w", name, err)
			}
			removed = true
		}
		if err == io.EOF {
			return removed, nil
		}
	}
}

func (s *NativeStorage) Clean(l Lease) error {
	b := &s.banks[l.Bank]
	if b.lease.ID != "" && b.lease != l {
		return errors.New("stale bank cleanup")
	}
	if err := s.budget.cleaners.Acquire(context.Background(), 1); err != nil {
		return err
	}
	defer s.budget.cleaners.Release(1)
	f, err := b.root.Open(".")
	if err != nil {
		return err
	}
	if b.lease.ID != "" {
		// Unexpected siblings must survive and fail the emptiness check.
		if err := removeTree(int(f.Fd()), "root", b.device); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	_, err = f.Readdirnames(1)
	if closeErr := f.Close(); closeErr != nil {
		return closeErr
	}
	if err != io.EOF {
		return fmt.Errorf("bank %d did not pass emptiness check: %v", l.Bank, err)
	}
	b.lease = Lease{}
	return nil
}

// Close never recursively removes a dirty or quarantined bank.
func (s *NativeStorage) Close() error {
	var err error
	for i := range s.banks {
		if r := s.banks[i].root; r != nil {
			err = errors.Join(err, r.Close(), os.Remove(r.Name()))
		}
	}
	return errors.Join(err, os.Remove(s.parent))
}
