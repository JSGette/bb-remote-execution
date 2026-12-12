package doublebuffer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual"
	bbfuse "github.com/buildbarn/bb-remote-execution/pkg/filesystem/virtual/fuse"
	"github.com/buildbarn/bb-storage/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/clock"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/buildbarn/bb-storage/pkg/random"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

// The synthetic CAS keeps one chunk per blob. Count requests from the
// kernel, including range reads of the same archive.
type fuseInputs struct{ *fixture }

func (f fuseInputs) FetchCDCParameters(context.Context, digest.InstanceName) (*re.RepMaxCdcParams, error) {
	return &re.RepMaxCdcParams{MinChunkSizeBytes: 16 << 20}, nil
}

func (f fuseInputs) Read(ctx context.Context, d digest.Digest) ([]byte, error) {
	data, ok := f.data[d]
	if !ok {
		return nil, os.ErrNotExist
	}
	f.gets.Add(1)
	return data, ctx.Err()
}

// One shared Buildbarn FUSE mount and file pool per benchmark case.
// Construct the same filesystem stack as bb_worker, retaining the server
// so the benchmark can wait for mount readiness and unmount between cases.
func mountFUSE(b testing.TB, f *fixture, slots int) []benchmarkStorage {
	b.Helper()
	inputs := fuseInputs{f}
	params, _ := inputs.FetchCDCParameters(b.Context(), digest.InstanceName{})
	for d := range f.data {
		if !cas.IsSingleChunk(params, d) {
			b.Fatalf("fixture exceeds single-chunk limit: %s", d)
		}
	}
	mount := b.TempDir()
	device, err := os.CreateTemp(b.TempDir(), "pool-")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := device.Close(); err != nil {
			b.Error(err)
		}
	})
	const sectorSize = 4096
	sectors := uint32(slots * 65536)
	if err := device.Truncate(int64(sectors) * sectorSize); err != nil {
		b.Fatal(err)
	}
	files := pool.NewMetricsFilePool(pool.NewBlockDeviceBackedFilePool(device, pool.NewBitmapSectorAllocator(sectors), sectorSize))
	handles := virtual.NewFUSEHandleAllocator(random.FastThreadSafeGenerator)
	defaults := func(_ virtual.AttributesMask, a *virtual.Attributes) {
		a.SetOwnerUserID(uint32(os.Getuid()))
		a.SetOwnerGroupID(uint32(os.Getgid()))
	}
	symlinks := virtual.NewHandleAllocatingSymlinkFactory(virtual.NewBaseSymlinkFactory(defaults), handles.New(), path.LocalFormat)
	root := virtual.NewInMemoryPrepopulatedDirectory(
		virtual.NewHandleAllocatingFileAllocator(virtual.NewPoolBackedFileAllocator(pool.EmptyFilePool, util.DefaultErrorLogger, defaults, virtual.NoNamedAttributesFactory), handles),
		virtual.NewErrorSymlinkFactory(os.ErrPermission), util.DefaultErrorLogger, handles, virtual.Shuffle, func(string) bool { return false },
		clock.SystemClock, virtual.CaseSensitiveComponentNormalizer, defaults, virtual.NoNamedAttributesFactory,
	)
	ts := uint64(filesystem.DeterministicFileModificationTimestamp.Unix())
	raw := bbfuse.NewSimpleRawFileSystem(root, handles.RegisterRemovalNotifier, bbfuse.AllowAuthenticator)
	attrs := bbfuse.NewDefaultAttributesInjectingRawFileSystem(raw, 300*time.Second, 300*time.Second, &fuse.Attr{Atime: ts, Ctime: ts, Mtime: ts})
	server, err := fuse.NewServer(bbfuse.NewConcreteRawFileSystem(bbfuse.NewMetricsRawFileSystem(attrs, clock.SystemClock)), mount, &fuse.MountOptions{
		FsName: "bb-go-benchmark", DirectMount: true, ExtraCapabilities: fuse.CAP_WRITEBACK_CACHE,
	})
	if err != nil {
		b.Fatal(err)
	}
	go server.Serve()
	b.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			b.Error(err)
			return
		}
		server.Wait()
	})
	if err := server.WaitMount(); err != nil {
		b.Fatal(err)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(mount, &st); err != nil || st.Type != unix.FUSE_SUPER_MAGIC {
		b.Fatal("expected a live kernel FUSE mount", err)
	}

	bd := builder.NewVirtualBuildDirectory(root, f, cas.ReadInfo{ChunkBytesReader: inputs, CDCParametersFetcher: inputs}, nil,
		symlinks, virtual.NewHandleAllocatingCharacterDeviceFactory(virtual.BaseCharacterDeviceFactory, handles.New()), handles, defaults, clock.SystemClock)
	creator := builder.NewSharedBuildDirectoryCreator(builder.NewRootBuildDirectoryCreator(bd), new(atomic.Uint64), true)
	stores := make([]benchmarkStorage, slots)
	for i := range stores {
		stores[i] = &fuseWorkspace{mount: mount, creator: creator, files: files}
	}
	return stores
}

// The deployed virtual backend creates and removes one action directory
// per turn. Serial mode ensures Close completes before the next assignment.
type fuseWorkspace struct {
	mount   string
	creator builder.BuildDirectoryCreator
	files   pool.FilePool
	active  builder.BuildDirectory
	dir     string
}

func (s *fuseWorkspace) InputPath(Lease) string { return s.dir }

func (s *fuseWorkspace) Prepare(ctx context.Context, _ Lease, d digest.Digest) error {
	if s.active != nil {
		return errors.New("overlapping FUSE workspaces")
	}
	bd, trace, err := s.creator.GetBuildDirectory(ctx, nil)
	if err != nil {
		return err
	}
	s.active = bd
	s.dir = filepath.Join(s.mount, trace.GetUNIXString(), "root")
	bd.InstallHooks(s.files, util.DefaultErrorLogger)
	name := path.MustNewComponent("root")
	if err := bd.Mkdir(name, 0777); err != nil {
		return err
	}
	input, err := bd.EnterBuildDirectory(name)
	if err != nil {
		return err
	}
	return errors.Join(input.MergeDirectoryContents(ctx, util.DefaultErrorLogger, d, nil), input.Close())
}

func (s *fuseWorkspace) Clean(Lease) error {
	if s.active == nil {
		return nil
	}
	err := s.active.Close()
	s.active = nil
	return err
}

func BenchmarkGoFUSE(b *testing.B) {
	if os.Getenv("BB_FUSE") != "1" {
		b.Skip("set BB_FUSE=1 to mount Buildbarn FUSE on Linux")
	}
	cfg := loadConfig(b, 1, 128, 2048)
	if cfg.delay != 0 {
		b.Fatal("FUSE comparison requires BB_LATENCY=0s")
	}
	project := newGoProject(b, cfg.files)
	b.Run(fmt.Sprintf("serial/slots=%d/files=%d/cold=%t", cfg.slots, cfg.files, cfg.cold), func(b *testing.B) {
		run := &goBuild{goProject: project}
		cfg.measureStores(b, "serial", run.job(), mountFUSE(b, project.f, cfg.slots))
		run.report(b, cfg.slots)
	})
}

func TestFUSELazyInputs(t *testing.T) {
	if os.Getenv("BB_FUSE") != "1" {
		t.Skip("requires a Linux FUSE mount")
	}
	f := newFixture()
	d := f.tree(8, 4096, 1)
	store := mountFUSE(t, f, 1)[0]
	l := Lease{ID: "test", Generation: 1}
	if err := store.Prepare(t.Context(), l, d); err != nil {
		t.Fatal(err)
	}
	dir := store.InputPath(l)
	if f.gets.Load() != 0 {
		t.Fatal("eager read before opening an input")
	}
	data, err := os.ReadFile(filepath.Join(dir, "header-0000.h"))
	if err != nil || len(data) != 4096 || data[7] != 1 || f.gets.Load() == 0 {
		t.Fatal("missing FUSE read", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Clean(l); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale workspace", err)
	}
}
