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
)

// NativeStorage runs Buildbarn's eager input walker under a new private
// parent. It is for trusted benchmarks. It neither grants runner UIDs access
// nor provisions host isolation. Call Close only after draining the slot.
type NativeStorage struct {
	parent    string
	dirs      cas.DirectoryFetcher
	files     cas.FileFetcher
	downloads *semaphore.Weighted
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
	if dirs == nil || files == nil || parallelism <= 0 {
		return nil, errors.New("invalid native storage configuration")
	}
	dir, err := os.MkdirTemp(parent, "bb-banks-")
	if err != nil {
		return nil, err
	}
	s := &NativeStorage{parent: dir, dirs: dirs, files: files, downloads: semaphore.NewWeighted(parallelism)}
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

// removeTree assumes a quiescent tree. Walk relative to an open
// descriptor, never follow symlinks, and fail closed at a device boundary.
func removeTree(r *os.Root, name string, device uint64) error {
	fi, err := r.Lstat(name)
	if err != nil {
		return err
	}
	if uint64(fi.Sys().(*syscall.Stat_t).Dev) != device {
		return errors.New("unexpected filesystem boundary")
	}
	if fi.IsDir() {
		child, err := r.OpenRoot(name)
		if err != nil {
			return err
		}
		if err := errors.Join(removeChildren(child, device), child.Close()); err != nil {
			return err
		}
	}
	return r.Remove(name)
}

func removeChildren(r *os.Root, device uint64) error {
	f, err := r.Open(".")
	if err != nil {
		return err
	}
	// Snapshot names before unlinking. Directory offsets may change
	// when entries are deleted between two readdir calls.
	names, err := f.Readdirnames(-1)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	for _, name := range names {
		if err := removeTree(r, name, device); err != nil {
			return err
		}
	}
	return nil
}

func (s *NativeStorage) Clean(l Lease) error {
	b := &s.banks[l.Bank]
	if b.lease.ID != "" {
		if b.lease != l {
			return errors.New("stale bank cleanup")
		}
		// Unexpected siblings must survive and fail the emptiness check.
		if err := removeTree(b.root, "root", b.device); err != nil {
			return err
		}
	}
	f, err := b.root.Open(".")
	if err != nil {
		return err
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
