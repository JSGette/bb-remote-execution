//go:build darwin || linux

package doublebuffer

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"google.golang.org/protobuf/proto"
)

// fixture supplies deterministic REv2 data without a running CAS server.
type fixture struct {
	cas.DirectoryFetcher
	dirs map[digest.Digest]*re.Directory
	data map[digest.Digest][]byte
	gets atomic.Int64
}

func hash(data []byte) digest.Digest {
	g := root("fixture").GetDigestFunction().NewGenerator(int64(len(data)))
	g.Write(data)
	return g.Sum()
}

func newFixture() *fixture {
	return &fixture{dirs: make(map[digest.Digest]*re.Directory), data: make(map[digest.Digest][]byte)}
}

func (f *fixture) tree(count, size int, seed uint64) digest.Digest {
	d := &re.Directory{}
	for i := 0; i < count; i++ {
		data := make([]byte, size)
		binary.BigEndian.PutUint64(data, seed+uint64(i))
		key := hash(data)
		f.data[key] = data
		d.Files = append(d.Files, &re.FileNode{Name: fmt.Sprintf("header-%04d.h", i), Digest: key.GetProto()})
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(d)
	if err != nil {
		panic(err)
	}
	key := hash(encoded)
	f.dirs[key] = d
	return key
}

func (f *fixture) GetDirectory(ctx context.Context, key digest.Digest) (*re.Directory, error) {
	if d, ok := f.dirs[key]; ok {
		return d, ctx.Err()
	}
	return nil, os.ErrNotExist
}

func (f *fixture) GetFile(ctx context.Context, key digest.Digest, dir filesystem.Directory, name path.Component, executable bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, ok := f.data[key]
	if !ok {
		return os.ErrNotExist
	}
	f.gets.Add(1)
	return createFile(dir, name, data, executable)
}

func createFile(dir filesystem.Directory, name path.Component, data []byte, executable bool) error {
	mode := os.FileMode(0444)
	if executable {
		mode = 0555
	}
	out, err := dir.OpenAppend(name, filesystem.CreateExcl(mode))
	if err != nil {
		return err
	}
	_, err = out.Write(data)
	return errors.Join(err, out.Close())
}

func openDirectory(t testing.TB, dir string) filesystem.Directory {
	t.Helper()
	d, err := filesystem.NewLocalDirectory(path.LocalFormat.NewParser(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

// Test-only copy stand-in exercises the cache on hosts lacking clonefileat.
// Darwin uses real clones. The production implementation never falls back.
type copyDirectory struct{ filesystem.Directory }

func (d copyDirectory) Clonefile(old path.Component, to filesystem.Directory, name path.Component) error {
	info, err := d.Lstat(old)
	if err != nil {
		return err
	}
	r, err := d.OpenRead(old)
	if err != nil {
		return err
	}
	defer r.Close()
	n, err := r.Len()
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.NewSectionReader(r, 0, n))
	if err != nil {
		return err
	}
	return createFile(to, name, data, info.IsExecutable())
}

func TestCloneCache(t *testing.T) {
	f := newFixture()
	original := []byte("original")
	key := hash(original)
	f.data[key] = original
	cachePath := t.TempDir()
	cacheDir := openDirectory(t, cachePath)
	if runtime.GOOS != "darwin" {
		cacheDir = copyDirectory{cacheDir}
	}
	c, err := NewCloneCache(f, cacheDir, 1, 1024)
	if err != nil {
		t.Fatal(err)
	}
	dirPath := t.TempDir()
	dir := openDirectory(t, dirPath)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Go(func() {
			if err := c.GetFile(t.Context(), key, dir, path.MustNewComponent(fmt.Sprint(i)), false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if f.gets.Load() != 1 {
		t.Fatalf("expected one download, got %d", f.gets.Load())
	}
	a, b := filepath.Join(dirPath, "0"), filepath.Join(dirPath, "1")
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(ai, bi) {
		t.Fatal("shared inode")
	}
	if err := os.Chmod(a, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(cachePath)
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	for _, p := range []string{b, filepath.Join(cachePath, entries[0].Name())} {
		if data, err := os.ReadFile(p); err != nil || string(data) != "original" {
			t.Fatal(p, string(data), err)
		}
	}
	if err := c.GetFile(t.Context(), key, dir, path.MustNewComponent("exec"), true); err != nil {
		t.Fatal(err)
	}
	if f.gets.Load() != 2 {
		t.Fatal("executable bit not part of cache key")
	}
	if err := c.GetFile(t.Context(), key, dir, path.MustNewComponent("exec"), true); err == nil {
		t.Fatal("overwrote destination")
	}
	if entries, err := os.ReadDir(cachePath); err != nil || len(entries) != 1 {
		t.Fatal("eviction", entries, err)
	}
}

func TestRejectCorruptInput(t *testing.T) {
	f := newFixture()
	key := hash([]byte("good"))
	f.data[key] = []byte("evil")
	dir := t.TempDir()
	c, err := NewCloneCache(f, openDirectory(t, dir), 1, 1024)
	if err != nil {
		t.Fatal(err)
	}
	dst := openDirectory(t, t.TempDir())
	if err := c.GetFile(t.Context(), key, dst, path.MustNewComponent("file"), false); err == nil {
		t.Fatal("accepted corrupt file")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if entries, err := dst.ReadDir(); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestNativeLifecycle(t *testing.T) {
	f := newFixture()
	d := f.tree(513, 64, 1)
	parent := t.TempDir()
	outside := filepath.Join(parent, "keep")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	storage, err := NewNativeStorage(parent, f, f, 4)
	if err != nil {
		t.Fatal(err)
	}
	slot := New(storage)
	a := action(d)
	a.Run = func(_ context.Context, l Lease) (Completion, error) {
		dir := storage.InputPath(l)
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 513 {
			t.Fatal(len(entries), err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "header-0000.h"))
		if err != nil || len(data) != 64 || binary.BigEndian.Uint64(data) != 1 {
			t.Fatal(err)
		}
		if err := os.Symlink(parent, filepath.Join(dir, "escape")); err != nil {
			t.Fatal(err)
		}
		return Completion{Lease: l, Verified: true}, nil
	}
	a.UploadAndFlush = func(_ context.Context, c Completion) error {
		_, err := os.Stat(filepath.Join(storage.InputPath(c.Lease), "header-0000.h"))
		return err
	}
	for i := 0; i < 4; i++ {
		if _, err := slot.Execute(t.Context(), a, &Hint{Root: d, Context: t.Context()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := slot.Close(); err != nil {
		t.Fatal(err)
	}
	if err := storage.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "outside" {
		t.Fatal(err)
	}
}

func TestNativeRejectStaleCleanup(t *testing.T) {
	f := newFixture()
	d := f.tree(1, 8, 1)
	s, err := NewNativeStorage(t.TempDir(), f, f, 1)
	if err != nil {
		t.Fatal(err)
	}
	lease := Lease{ID: "fresh", Generation: 2}
	if err := s.Prepare(t.Context(), lease, d); err != nil {
		t.Fatal(err)
	}
	if err := s.Clean(Lease{ID: "stale", Generation: 1}); err == nil {
		t.Fatal("removed newer generation")
	}
	if _, err := os.Stat(s.InputPath(lease)); err != nil {
		t.Fatal(err)
	}
	if err := s.Clean(lease); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNativePreservesUnexpectedSibling(t *testing.T) {
	f := newFixture()
	s, err := NewNativeStorage(t.TempDir(), f, f, 1)
	if err != nil {
		t.Fatal(err)
	}
	a := action(f.tree(1, 8, 1))
	var sibling string
	a.Run = func(_ context.Context, l Lease) (Completion, error) {
		sibling = filepath.Join(filepath.Dir(s.InputPath(l)), "unknown")
		return Completion{Lease: l, Verified: true}, os.WriteFile(sibling, []byte("keep"), 0600)
	}
	slot := New(s)
	if _, err := slot.Execute(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	if err := slot.Close(); !errors.Is(err, ErrQuarantined) {
		t.Fatalf("unexpected sibling did not quarantine the bank: %v", err)
	}
	if err := s.Close(); err == nil {
		t.Fatal("expected a non-empty bank")
	}
	if data, err := os.ReadFile(sibling); err != nil || string(data) != "keep" {
		t.Fatal(string(data), err)
	}
}

func TestNativeRetryAfterMissingBlob(t *testing.T) {
	f := newFixture()
	d := f.tree(3, 64, 1)
	missing, err := d.GetDigestFunction().NewDigestFromProto(f.dirs[d].Files[2].Digest)
	if err != nil {
		t.Fatal(err)
	}
	blob := f.data[missing]
	delete(f.data, missing)
	s, err := NewNativeStorage(t.TempDir(), f, f, 1)
	if err != nil {
		t.Fatal(err)
	}
	slot := New(s)
	a := action(d)
	a.Run = func(context.Context, Lease) (Completion, error) {
		t.Fatal("ran with partial inputs")
		return Completion{}, nil
	}
	if _, err := slot.Execute(t.Context(), a, nil); err == nil {
		t.Fatal("missing blob accepted")
	}
	// Exercise actual reuse after the failed preparation even if the
	// other bank is ready sooner.
	if err := slot.waitClean(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	f.data[missing] = blob
	c, err := slot.Execute(t.Context(), action(d), nil)
	if err != nil || c.Lease.Bank != 0 || c.Lease.Generation != 2 {
		t.Fatal(c, err)
	}
	if err := slot.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// signalPrepared lets the test mutate A only after B has cloned the same
// input. It runs outside the benchmark and never reads the slot's channels.
type signalPrepared struct {
	*NativeStorage
	ready chan error
}

func (s signalPrepared) Prepare(ctx context.Context, l Lease, d digest.Digest) error {
	err := s.NativeStorage.Prepare(ctx, l, d)
	if l.Bank == 1 && l.Generation == 1 {
		s.ready <- err
	}
	return err
}

func TestCloneIsolationAcrossBanksAndGenerations(t *testing.T) {
	f := newFixture()
	d := f.tree(1, 64, 42)
	cacheDir := openDirectory(t, t.TempDir())
	if runtime.GOOS != "darwin" {
		cacheDir = copyDirectory{cacheDir}
	}
	cache, err := NewCloneCache(f, cacheDir, 1, 64)
	if err != nil {
		t.Fatal(err)
	}
	storage, err := NewNativeStorage(t.TempDir(), f, cache, 2)
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	slot := New(signalPrepared{storage, ready})
	defer func() {
		if err := errors.Join(slot.Close(), storage.Close()); err != nil {
			t.Error(err)
		}
	}()
	for i := 0; i < 3; i++ {
		a := action(d)
		var hint *Hint
		if i < 2 {
			hint = &Hint{Root: d, Context: t.Context()}
		}
		a.Run = func(_ context.Context, l Lease) (Completion, error) {
			if l.Bank != i%2 || l.Generation != uint64(i/2+1) {
				t.Fatalf("unexpected lease for turn %d: %+v", i, l)
			}
			name := filepath.Join(storage.InputPath(l), "header-0000.h")
			data, err := os.ReadFile(name)
			if err != nil || len(data) != 64 || binary.BigEndian.Uint64(data) != 42 {
				t.Fatalf("turn %d inherited a modified input: %x, %v", i, data, err)
			}
			if i == 0 {
				if err := <-ready; err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(name, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(name, []byte("changed in A"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			return Completion{Lease: l, Verified: true}, nil
		}
		if _, err := slot.Execute(t.Context(), a, hint); err != nil {
			t.Fatal(err)
		}
	}
	if f.gets.Load() != 1 {
		t.Fatalf("expected all three inputs from one cache fill, got %d", f.gets.Load())
	}
}

func TestCleanupRejectsDeviceMismatch(t *testing.T) {
	f := newFixture()
	s, err := NewNativeStorage(t.TempDir(), f, f, 1)
	if err != nil {
		t.Fatal(err)
	}
	l := Lease{ID: "test"}
	if err := s.Prepare(t.Context(), l, f.tree(1, 8, 1)); err != nil {
		t.Fatal(err)
	}
	s.banks[0].device++
	if err := s.Clean(l); err == nil {
		t.Fatal("crossed filesystem boundary")
	}
	if _, err := os.Stat(filepath.Join(s.InputPath(l), "header-0000.h")); err != nil {
		t.Fatal(err)
	}
	s.banks[0].device--
	if err := s.Clean(l); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
