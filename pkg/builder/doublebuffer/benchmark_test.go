//go:build darwin || linux

package doublebuffer

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/digest"
)

// Include background jobs and final drain in work metrics. These durations
// overlap, so their sum can exceed elapsed time.
type measuredStorage struct {
	Storage
	prepareNS, cleanNS atomic.Int64
}

func (s *measuredStorage) Prepare(ctx context.Context, l Lease, d digest.Digest) error {
	start := time.Now()
	err := s.Storage.Prepare(ctx, l, d)
	s.prepareNS.Add(time.Since(start).Nanoseconds())
	return err
}

func (s *measuredStorage) Clean(l Lease) error {
	start := time.Now()
	err := s.Storage.Clean(l)
	s.cleanNS.Add(time.Since(start).Nanoseconds())
	return err
}

func reportWaits(b *testing.B, waits []time.Duration) {
	sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
	b.ReportMetric(float64(waits[(len(waits)-1)/2].Nanoseconds())/1000, "p50-ready-us")
	b.ReportMetric(float64(waits[(95*len(waits)-1)/100].Nanoseconds())/1000, "p95-ready-us")
}

// BenchmarkWorkspace includes foreground preparation, actual file operations,
// all cleanup (including the final drain), and speculative work. The runner
// and output store are simulated. No network or scheduler is required.
func BenchmarkWorkspace(b *testing.B) {
	methods := []string{"write"}
	if runtime.GOOS == "darwin" {
		methods = append(methods, "clone")
	}
	for _, method := range methods {
		for _, count := range []int{64, 512} {
			for _, delay := range []time.Duration{0, 10 * time.Millisecond} {
				for _, mode := range []string{"serial", "cleanup", "lookahead", "mispredict"} {
					name := fmt.Sprintf("%s/files=%d/compute=%s/%s", method, count, delay, mode)
					b.Run(name, func(b *testing.B) {
						benchmarkWorkspace(b, method, count, delay, mode)
					})
				}
			}
		}
	}
}

func benchmarkWorkspace(b *testing.B, method string, count int, delay time.Duration, mode string) {
	f := newFixture()
	// Shift each root by one file to retain substantial overlap while
	// distinguishing correct predictions from a stale or unrelated input.
	roots := [3]digest.Digest{f.tree(count, 4096, 1), f.tree(count, 4096, 2), f.tree(count, 4096, 3)}
	parent := b.TempDir()
	var files cas.FileFetcher = f
	if method == "clone" {
		cacheDir := openDirectory(b, b.TempDir())
		c, err := NewCloneCache(f, cacheDir, 65536, 4096)
		if err != nil {
			b.Fatal(err)
		}
		files = c
	}
	s, err := NewNativeStorage(parent, f, files, 8)
	if err != nil {
		b.Fatal(err)
	}
	ctx := b.Context()
	// Prime all three trees outside the timer for every variant.
	for i, d := range roots {
		l := Lease{Bank: i % 2, Generation: uint64(i + 1), ID: "warmup"}
		if err := s.Prepare(ctx, l, d); err != nil {
			b.Fatal(err)
		}
		if err := s.Clean(l); err != nil {
			b.Fatal(err)
		}
	}
	f.gets.Store(0)
	measured := &measuredStorage{Storage: s}
	slot := New(measured)
	waits := make([]time.Duration, 0, b.N)
	var expected uint64
	var start time.Time
	a := Action{
		Run: func(_ context.Context, l Lease) (Completion, error) {
			waits = append(waits, time.Since(start))
			dir := s.InputPath(l)
			data, err := os.ReadFile(filepath.Join(dir, "header-0000.h"))
			if err != nil {
				return Completion{}, err
			}
			if len(data) != 4096 || binary.BigEndian.Uint64(data) != expected {
				return Completion{}, fmt.Errorf("wrong input tree for lease %v", l)
			}
			if delay > 0 {
				time.Sleep(delay)
			}
			if err := os.WriteFile(filepath.Join(dir, "out.o"), data, 0600); err != nil {
				return Completion{}, err
			}
			return Completion{Lease: l, Verified: true}, nil
		},
		UploadAndFlush: func(_ context.Context, c Completion) error {
			_, err := os.ReadFile(filepath.Join(s.InputPath(c.Lease), "out.o"))
			return err
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		expected = uint64(i%2 + 1)
		a.Root = roots[i%2]
		var hint *Hint
		if i+1 < b.N {
			switch mode {
			case "lookahead":
				hint = &Hint{Root: roots[(i+1)%2], Context: ctx}
			case "mispredict":
				hint = &Hint{Root: roots[2], Context: ctx}
			}
		}
		start = time.Now()
		if mode == "serial" {
			// Start the ready timer before waiting for the preceding
			// cleanup. Leave the final cleanup to the common drain.
			slot.next = 0
			if err := slot.waitClean(ctx, 0); err != nil {
				b.Fatal(err)
			}
		}
		if _, err := slot.Execute(ctx, a, hint); err != nil {
			b.Fatal(err)
		}
	}
	if err := slot.Close(); err != nil {
		b.Fatal(err)
	}
	b.StopTimer()
	if err := s.Close(); err != nil {
		b.Fatal(err)
	}
	reportWaits(b, waits)
	b.ReportMetric(float64(measured.cleanNS.Load())/float64(b.N)/1000, "clean-us/op")
	b.ReportMetric(float64(measured.prepareNS.Load())/float64(b.N)/1000, "prepare-us/op")
	b.ReportMetric(float64(f.gets.Load())/float64(b.N), "fetches/op")
}
