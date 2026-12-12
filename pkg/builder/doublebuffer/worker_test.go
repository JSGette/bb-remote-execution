//go:build darwin || linux

package doublebuffer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

func TestPrivateCopiesNeverShareInputInodes(t *testing.T) {
	f := newFixture()
	original := []byte("original")
	key := hash(original)
	f.data[key] = original
	cacheDir := t.TempDir()
	cache, err := NewCopyCache(f, openDirectory(t, cacheDir), CacheLimits{Files: 2, Bytes: 1024, MaxFileSize: 1024})
	if err != nil {
		t.Fatal(err)
	}
	get := func() string {
		t.Helper()
		dir := t.TempDir()
		if err := cache.GetFile(t.Context(), key, openDirectory(t, dir), path.MustNewComponent("input"), true); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, "input")
	}
	left, right := get(), get()
	files, err := os.ReadDir(cacheDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("cache entries: %v, %v", files, err)
	}
	cached := filepath.Join(cacheDir, files[0].Name())
	if err := os.Chmod(left, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(left, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	var infos []os.FileInfo
	for _, p := range []string{left, right, cached, get()} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, prior := range infos {
			if os.SameFile(info, prior) {
				t.Fatalf("shared inode at %s", p)
			}
		}
		infos = append(infos, info)
		if p != left {
			data, err := os.ReadFile(p)
			if err != nil || string(data) != string(original) || info.Mode()&0111 == 0 {
				t.Fatalf("copy or cache changed: %q, %v, %v", data, info.Mode(), err)
			}
		}
	}
	if f.gets.Load() != 1 {
		t.Fatal("cache entry was not reused")
	}
}

type delayedBank struct {
	builder.BuildDirectory
	release chan struct{}
}

func (b delayedBank) RemoveAll(name path.Component) error {
	<-b.release
	return b.BuildDirectory.RemoveAll(name)
}

func newWorkspaceFixture(t *testing.T) (*WorkerDirectories, string) {
	t.Helper()
	parent := t.TempDir()
	root := builder.NewNaiveBuildDirectory(filesystem.NopDirectoryCloser(openDirectory(t, parent)), nil, nil, nil, nil)
	d, err := NewWorkerDirectories(root)
	if err != nil {
		t.Fatal(err)
	}
	return d, parent
}

func TestWorkerRetiresAfterFlushAndAlternates(t *testing.T) {
	d, parent := newWorkspaceFixture(t)
	release := make(chan struct{})
	d.banks[0] = delayedBank{d.banks[0], release}
	dir, trace, err := d.GetBuildDirectory(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(parent, trace.GetUNIXString())
	// The local executor has closed its directory. The storage flush may
	// still be reading until the outer executor calls finish.
	if _, err := os.Stat(first); err != nil {
		t.Fatal(err)
	}
	d.finish(nil)
	dir2, trace2, err := d.GetBuildDirectory(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.active.Bank != 1 || trace2.GetUNIXString() == trace.GetUNIXString() {
		t.Fatal("reused occupied bank")
	}
	if _, err := os.Stat(first); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := dir2.Close(); err != nil {
		t.Fatal(err)
	}
	d.finish(nil)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if names, err := os.ReadDir(parent); err != nil || len(names) != 0 {
		t.Fatalf("dirty shutdown: %v %v", names, err)
	}
}

func TestWorkerQuarantinesAfterUncertainCompletion(t *testing.T) {
	d, parent := newWorkspaceFixture(t)
	dir, trace, err := d.GetBuildDirectory(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	d.finish(errors.New("runner unavailable"))
	if _, _, err := d.GetBuildDirectory(t.Context(), nil); !errors.Is(err, ErrQuarantined) {
		t.Fatalf("unexpected reuse: %v", err)
	}
	if err := d.Close(); !errors.Is(err, ErrQuarantined) {
		t.Fatalf("lost error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(parent, trace.GetUNIXString())); err != nil {
		t.Fatalf("quarantined tree deleted: %v", err)
	}
}
