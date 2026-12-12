//go:build darwin || linux

package doublebuffer

import (
	"context"
	"errors"
	"fmt"
	"os"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"golang.org/x/sync/semaphore"
)

// Templates is a fixed allowlist of immutable REv2 subtrees. Build these
// directly from authorized CAS inputs, never from a retired workspace.
// No background fill, automatic admission or eviction. Share only within
// the same trust domain and materialization policy.
type Templates struct {
	parent  string
	dir     filesystem.DirectoryCloser
	entries map[digest.Digest]path.Component
}

type templateSource struct{ cas.DirectoryFetcher }

func (s templateSource) GetDirectory(ctx context.Context, d digest.Digest) (*re.Directory, error) {
	v, err := s.DirectoryFetcher.GetDirectory(ctx, d)
	if err != nil {
		return nil, err
	}
	// Keep the experiment independent of recursive clone symlink behavior.
	if len(v.Symlinks) != 0 {
		return nil, errors.New("templates require symlink-free subtrees")
	}
	return v, nil
}

// BuildTemplates constructs a private, read-only-by-convention source for
// recursive APFS clones. Use a fresh private parent on the workspace volume.
// files must provide private files, never writable hardlinks.
func BuildTemplates(ctx context.Context, parent string, keys []digest.Digest, dirs cas.DirectoryFetcher, files cas.FileFetcher, budget *IOBudget) (*Templates, error) {
	if dirs == nil || files == nil || budget == nil || budget.concurrency < 1 || len(keys) == 0 {
		return nil, errors.New("invalid template configuration")
	}
	tmp, err := os.MkdirTemp(parent, "bb-templates-")
	if err != nil {
		return nil, err
	}
	dir, err := filesystem.NewLocalDirectory(path.LocalFormat.NewParser(tmp))
	if err != nil {
		return nil, errors.Join(err, os.Remove(tmp))
	}
	ts := &Templates{parent: tmp, dir: dir, entries: make(map[digest.Digest]path.Component)}
	downloads := semaphore.NewWeighted(budget.concurrency)
	source := templateSource{limitedDirectories{dirs, budget}}
	for _, d := range keys {
		if d == digest.BadDigest {
			return nil, errors.Join(errors.New("invalid subtree digest"), ts.Close())
		}
		if _, ok := ts.entries[d]; ok {
			continue
		}
		name := path.MustNewComponent(fmt.Sprint(len(ts.entries)))
		if err := dir.Mkdir(name, 0777); err != nil {
			return nil, errors.Join(err, ts.Close())
		}
		child, err := dir.EnterDirectory(name)
		if err != nil {
			return nil, errors.Join(err, ts.Close())
		}
		bd := builder.NewNaiveBuildDirectory(child, source, limitedFiles{files, budget}, downloads, nil)
		err = bd.MergeDirectoryContents(ctx, nil, d, nil)
		if err := errors.Join(err, bd.Close()); err != nil {
			return nil, errors.Join(err, ts.Close())
		}
		ts.entries[d] = name
	}
	return ts, nil
}

// Close after draining every attached slot. Only the worker-created
// template directory is removed. No action gets access to the source.
func (t *Templates) Close() error { return errors.Join(t.dir.Close(), os.RemoveAll(t.parent)) }

type templateDirectories struct {
	cas.DirectoryFetcher
	templates *Templates
	budget    *IOBudget
}

// UseTemplates opts in before the first Prepare. An unsupported clone
// aborts preparation. Never merge into a partially cloned destination.
func (s *NativeStorage) UseTemplates(t *Templates) {
	s.dirs = templateDirectories{s.dirs, t, s.budget}
}

func (d templateDirectories) TryCloneInputDirectory(ctx context.Context, key digest.Digest, dst filesystem.Directory, name path.Component) (bool, error) {
	src, ok := d.templates.entries[key]
	if !ok {
		return false, nil
	}
	err := d.budget.input(ctx, func() error { return d.templates.dir.Clonefile(src, dst, name) })
	return err == nil, err
}
