//go:build darwin || linux

package doublebuffer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/eviction"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
)

func loadInt(b *testing.B, name string, fallback, maxValue int) int {
	v := os.Getenv(name)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxValue {
		b.Fatalf("%s must be between 1 and %d", name, maxValue)
	}
	return n
}

// Model per-blob latency without requiring a network service.
type delayedFiles struct {
	*fixture
	delay time.Duration
}

func (f delayedFiles) GetFile(ctx context.Context, d digest.Digest, dir filesystem.Directory, name path.Component, x bool) error {
	if f.delay > 0 {
		timer := time.NewTimer(f.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.fixture.GetFile(ctx, d, dir, name, x)
}

type workload struct {
	slots, files, readPercent int
	delay                     time.Duration
	cold                      bool
}

// BenchmarkLoad runs b.N actions per slot. Each action checks its own
// marker and hashes a configurable fraction of a shared SDK tree.
func BenchmarkLoad(b *testing.B) {
	if os.Getenv("BB_LOAD") != "1" {
		b.Skip("set BB_LOAD=1 to run the larger workspace benchmarks")
	}
	cfg := loadConfig(b, 4, 1024, 100000)
	cfg.readPercent = loadInt(b, "BB_READ_PERCENT", 5, 100)
	cfg.matrix(b, fmt.Sprintf("read=%d", cfg.readPercent), cfg.bench)
}

func loadConfig(b *testing.B, slots, files, maxFiles int) workload {
	cfg := workload{
		slots: loadInt(b, "BB_SLOTS", slots, 64),
		files: loadInt(b, "BB_FILES", files, maxFiles),
		cold:  os.Getenv("BB_COLD") == "1",
	}
	if v := os.Getenv("BB_LATENCY"); v != "" {
		delay, err := time.ParseDuration(v)
		if err != nil || delay < 0 {
			b.Fatal("invalid BB_LATENCY")
		}
		cfg.delay = delay
	}
	return cfg
}

func (w workload) matrix(b *testing.B, detail string, bench func(*testing.B, string, string)) {
	methods := []string{"write", "hardlink"}
	if runtime.GOOS == "darwin" {
		methods = append(methods, "clone")
		if os.Getenv("BB_TEMPLATES") == "1" {
			methods = append(methods, "template")
		}
	}
	for _, method := range methods {
		for _, mode := range []string{"serial", "cleanup", "lookahead", "mixed-late", "mispredict"} {
			name := fmt.Sprintf("%s/%s/slots=%d/files=%d/%s/cold=%t/latency=%s", method, mode, w.slots, w.files, detail, w.cold, w.delay)
			b.Run(name, func(b *testing.B) { bench(b, method, mode) })
		}
	}
}

func (w workload) bench(b *testing.B, method, mode string) {
	f := newFixture()
	sdk := &re.Directory{}
	for i := range w.files {
		size := 256
		if i%16 == 0 {
			size = 4096
		}
		if i%1024 == 0 {
			size = 256 * 1024
		}
		data := make([]byte, size)
		binary.BigEndian.PutUint64(data, uint64(i))
		key := hash(data)
		f.data[key] = data
		sdk.Files = append(sdk.Files, &re.FileNode{Name: fmt.Sprintf("file-%06d", i), Digest: key.GetProto()})
	}
	sdkKey := f.record(sdk)
	nested := f.withChild("include", sdkKey)
	var roots [3]digest.Digest
	for i := range roots {
		marker := f.tree(1, 64, uint64(i+1))
		roots[i] = f.record(&re.Directory{Files: f.dirs[marker].Files, Directories: []*re.DirectoryNode{{Name: "sdk", Digest: nested.GetProto()}}})
	}
	w.measure(b, method, mode, loadCase{source: f, template: sdkKey, roots: roots, run: w.hashInputs})
}

// Both workloads use the same materialization, scheduling and drain path.
type loadCase struct {
	source   *fixture
	template digest.Digest
	roots    [3]digest.Digest
	run      func(ctx context.Context, dir string, turn int, offer func() error) error
	collect  func(string) error
}

func (w workload) measure(b *testing.B, method, mode string, job loadCase) {
	f := job.source
	budget, err := NewIOBudget(8, 4, 2)
	if err != nil {
		b.Fatal(err)
	}
	var files cas.FileFetcher = delayedFiles{f, w.delay}
	var templates *Templates
	switch method {
	case "hardlink":
		// Only for a trusted read-only comparison. Never use as a clone fallback.
		files = cas.NewHardlinkingFileFetcher(files, openDirectory(b, b.TempDir()), len(f.data), 1<<30, eviction.NewLRUSet[string]())
	case "clone", "template":
		files, err = NewBoundedCloneCache(files, openDirectory(b, b.TempDir()), CacheLimits{Files: len(f.data), Bytes: 1 << 30, MaxFileSize: 1 << 30})
		if err != nil {
			b.Fatal(err)
		}
		if method == "template" {
			if w.cold {
				b.Skip("templates require explicit provisioning")
			}
			templates, err = BuildTemplates(b.Context(), b.TempDir(), []digest.Digest{job.template}, f, files, budget)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := templates.Close(); err != nil {
					b.Error(err)
				}
			})
		}
	}
	stores := make([]benchmarkStorage, w.slots)
	for i := range stores {
		s, err := NewNativeStorageWithBudget(b.TempDir(), f, files, budget)
		if err != nil {
			b.Fatal(err)
		}
		stores[i] = s
		if templates != nil {
			s.UseTemplates(templates)
		}
		b.Cleanup(func() {
			if err := s.Close(); err != nil {
				b.Error(err)
			}
		})
	}
	w.measureStores(b, mode, job, stores)
}

type benchmarkStorage interface {
	Storage
	InputPath(Lease) string
}

func (w workload) measureStores(b *testing.B, mode string, job loadCase, stores []benchmarkStorage) {
	metrics := make([]*measuredStorage, len(stores))
	for i, s := range stores {
		metrics[i] = &measuredStorage{Storage: s}
	}
	f := job.source
	if !w.cold {
		for i, d := range job.roots {
			l := Lease{ID: "warmup", Generation: uint64(i + 1)}
			if err := stores[0].Prepare(b.Context(), l, d); err != nil {
				b.Fatal(err)
			}
			if err := stores[0].Clean(l); err != nil {
				b.Fatal(err)
			}
		}
	}
	f.gets.Store(0)
	waits := make([]time.Duration, b.N*w.slots)
	var wg sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	for i := range stores {
		wg.Go(func() {
			slot := New(metrics[i])
			err := job.execute(b.Context(), slot, stores[i], mode, waits[i*b.N:(i+1)*b.N])
			if err := errors.Join(err, slot.Close()); err != nil {
				b.Error(err)
			}
		})
	}
	wg.Wait()
	b.StopTimer()
	if b.Failed() {
		return
	}
	var prep, clean int64
	for _, m := range metrics {
		prep += m.prepareNS.Load()
		clean += m.cleanNS.Load()
	}
	n := float64(len(waits))
	b.ReportMetric(n/b.Elapsed().Seconds(), "actions/s")
	b.ReportMetric(float64(prep)/n/1000, "prepare-us/action")
	b.ReportMetric(float64(clean)/n/1000, "clean-us/action")
	b.ReportMetric(float64(f.gets.Load())/n, "fetches/action")
	reportWaits(b, waits)
}

func (job loadCase) execute(ctx context.Context, slot *Slot, s benchmarkStorage, mode string, waits []time.Duration) error {
	roots := job.roots
	for i := range waits {
		var hint *Hint
		if i+1 < len(waits) && mode != "serial" && mode != "cleanup" {
			d := roots[(i+1)%2]
			if mode == "mispredict" || mode == "mixed-late" && i%4 == 3 {
				d = roots[2]
			}
			hint = &Hint{Root: d, Context: ctx}
		}
		var late *Hint
		if mode == "mixed-late" {
			late, hint = hint, nil
		}
		a := action(roots[i%2])
		start := time.Now()
		a.Run = func(_ context.Context, l Lease) (Completion, error) {
			waits[i] = time.Since(start)
			err := job.run(ctx, s.InputPath(l), i, func() error {
				if late != nil && !slot.OfferHint(l, *late) {
					return errors.New("late hint refused")
				}
				return nil
			})
			return Completion{Lease: l, Verified: err == nil}, err
		}
		a.UploadAndFlush = func(_ context.Context, c Completion) error {
			path := filepath.Join(s.InputPath(c.Lease), "out")
			if job.collect != nil {
				return job.collect(path)
			}
			_, err := os.ReadFile(path)
			return err
		}
		if mode == "serial" {
			slot.next = 0
			if err := slot.waitClean(ctx, 0); err != nil {
				return err
			}
		}
		if _, err := slot.Execute(ctx, a, hint); err != nil {
			return err
		}
	}
	return nil
}

func (w workload) hashInputs(_ context.Context, dir string, i int, offer func() error) error {
	reads := (w.files*w.readPercent + 99) / 100
	marker, err := os.ReadFile(filepath.Join(dir, "header-0000.h"))
	if err != nil {
		return err
	}
	if len(marker) != 64 || binary.BigEndian.Uint64(marker) != uint64(i%2+1) {
		return errors.New("stale input root")
	}
	h := sha256.New()
	for j := range reads {
		if j == reads/2 {
			if err := offer(); err != nil {
				return err
			}
		}
		k := j * w.files / reads
		data, err := os.ReadFile(filepath.Join(dir, "sdk", "include", fmt.Sprintf("file-%06d", k)))
		if err != nil {
			return err
		}
		if len(data) < 8 || binary.BigEndian.Uint64(data) != uint64(k) {
			return errors.New("incorrect input")
		}
		h.Write(data)
	}
	return os.WriteFile(filepath.Join(dir, "out"), h.Sum(nil), 0600)
}
