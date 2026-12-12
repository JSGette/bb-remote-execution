//go:build darwin || linux

package doublebuffer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"google.golang.org/protobuf/proto"
)

func (f *fixture) record(dir *re.Directory) digest.Digest {
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(dir)
	if err != nil {
		panic(err)
	}
	d := hash(encoded)
	f.dirs[d] = dir
	return d
}

func (f *fixture) withChild(name string, d digest.Digest) digest.Digest {
	return f.record(&re.Directory{Directories: []*re.DirectoryNode{{Name: name, Digest: d.GetProto()}}})
}

// Emulate directory cloning unless explicitly testing it on APFS. Use the actual
// template files, without going through the input fetcher.
type fixtureClone struct{ filesystem.DirectoryCloser }

func (d fixtureClone) Clonefile(src path.Component, dst filesystem.Directory, name path.Component) error {
	from, err := d.EnterDirectory(src)
	if err != nil {
		return err
	}
	defer from.Close()
	if err := dst.Mkdir(name, 0777); err != nil {
		return err
	}
	to, err := dst.EnterDirectory(name)
	if err != nil {
		return err
	}
	defer to.Close()
	entries, err := from.ReadDir()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := (copyDirectory{from}).Clonefile(e.Name(), to, e.Name()); err != nil {
			return err
		}
	}
	return nil
}

func TestTemplateCloneAcrossDifferentRoots(t *testing.T) {
	f := newFixture()
	d := f.tree(4, 64, 42)
	budget, err := NewIOBudget(4, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := BuildTemplates(t.Context(), t.TempDir(), []digest.Digest{d, d}, f, f, budget)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "darwin" || os.Getenv("BB_TEMPLATES") != "1" {
		templates.dir = fixtureClone{templates.dir}
	}
	s, err := NewNativeStorageWithBudget(t.TempDir(), f, f, budget)
	if err != nil {
		t.Fatal(err)
	}
	s.UseTemplates(templates)
	slot := New(s)
	defer func() {
		if err := errors.Join(slot.Close(), s.Close(), templates.Close()); err != nil {
			t.Error(err)
		}
	}()
	for _, mount := range []string{"sdk", "toolchain"} {
		a := action(f.withChild(mount, d))
		a.Run = func(_ context.Context, l Lease) (Completion, error) {
			name := filepath.Join(s.InputPath(l), mount, "header-0000.h")
			data, err := os.ReadFile(name)
			if err != nil || len(data) != 64 || data[7] != 42 {
				t.Fatal("modified template", err)
			}
			if err := os.Chmod(name, 0600); err != nil {
				t.Fatal(err)
			}
			return Completion{Lease: l, Verified: true}, os.WriteFile(name, []byte("mutated"), 0600)
		}
		if _, err := slot.Execute(t.Context(), a, nil); err != nil {
			t.Fatal(err)
		}
	}
	if f.gets.Load() != 4 {
		t.Fatal("subtree re-fetched", f.gets.Load())
	}
	if _, err := slot.Execute(t.Context(), action(f.withChild("uncached", f.tree(1, 64, 54))), nil); err != nil || f.gets.Load() != 5 {
		t.Fatal("miss did not walk subtree", err)
	}
}

func TestTemplateRejectsNestedSymlink(t *testing.T) {
	f := newFixture()
	link := f.record(&re.Directory{Symlinks: []*re.SymlinkNode{{Name: "escape", Target: "../outside"}}})
	parent := t.TempDir()
	budget, _ := NewIOBudget(2, 1, 1)
	if ts, err := BuildTemplates(t.Context(), parent, []digest.Digest{f.withChild("nested", link)}, f, f, budget); err == nil {
		ts.Close()
		t.Fatal("unexpected template")
	}
	if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}
