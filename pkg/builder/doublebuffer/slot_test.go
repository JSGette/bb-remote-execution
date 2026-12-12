package doublebuffer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-storage/pkg/digest"
)

func root(instance string) digest.Digest {
	return digest.MustNewDigest(instance, re.DigestFunction_SHA256, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", 0)
}

type testStorage struct {
	prepare func(context.Context, Lease, digest.Digest) error
	clean   func(Lease) error
}

func (s testStorage) Prepare(ctx context.Context, l Lease, d digest.Digest) error {
	if s.prepare != nil {
		return s.prepare(ctx, l, d)
	}
	return nil
}

func (s testStorage) Clean(l Lease) error {
	if s.clean != nil {
		return s.clean(l)
	}
	return nil
}

func action(d digest.Digest) Action {
	return Action{Root: d, Run: func(ctx context.Context, l Lease) (Completion, error) {
		return Completion{Lease: l, Verified: true}, nil
	}, UploadAndFlush: func(context.Context, Completion) error { return nil }}
}

func TestOverlapAndBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		release := make(chan struct{})
		var cleans atomic.Int32
		slot := New(testStorage{clean: func(l Lease) error {
			cleans.Add(1)
			if l.Generation == 1 {
				<-release
			}
			return nil
		}})
		a := action(root("first"))
		a.UploadAndFlush = func(context.Context, Completion) error {
			synctest.Wait()
			if cleans.Load() != 0 {
				t.Fatal("cleanup started before flush")
			}
			return nil
		}
		first, err := slot.Execute(ctx, a, nil)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if cleans.Load() != 1 {
			t.Fatal("cleanup did not start")
		}
		second, err := slot.Execute(ctx, action(root("second")), nil)
		if err != nil {
			t.Fatal(err)
		}
		if first.Lease.Bank != 0 || second.Lease.Bank != 1 {
			t.Fatal(first, second)
		}
		// Neither cancellation nor repeated admission can bypass a pending clean.
		wait, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := slot.Execute(wait, a, nil); done <- err }()
		synctest.Wait()
		if _, err := slot.Execute(ctx, a, nil); !errors.Is(err, ErrBusy) {
			t.Fatalf("expected backpressure, got %v", err)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(release)
		synctest.Wait()
		third, err := slot.Execute(ctx, action(root("third")), nil)
		if err != nil {
			t.Fatal(err)
		}
		if third.Lease.Bank != 0 || third.Lease.Generation != 2 || third.Lease.ID == first.Lease.ID {
			t.Fatal(third)
		}
		if err := slot.Close(); err != nil {
			t.Fatal(err)
		}
		if cleans.Load() != 3 {
			t.Fatal(cleans.Load())
		}
		if _, err := slot.Execute(ctx, a, nil); !errors.Is(err, ErrClosed) {
			t.Fatal(err)
		}
	})
}

func TestHintPromotion(t *testing.T) {
	for _, mode := range []string{"hit", "other-instance", "revoked", "fetch-error", "drain"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				hctx, cancel := context.WithCancel(ctx)
				defer cancel()
				var prepares, cleans atomic.Int32
				slot := New(testStorage{prepare: func(_ context.Context, l Lease, d digest.Digest) error {
					prepares.Add(1)
					if l.Bank == 1 && l.Generation == 1 && mode == "fetch-error" {
						return errors.New("speculative fetch failed")
					}
					return nil
				}, clean: func(l Lease) error { cleans.Add(1); return nil }})
				h := Hint{Root: root("next"), Context: hctx}
				a := action(root("first"))
				a.Run = func(_ context.Context, l Lease) (Completion, error) {
					synctest.Wait()
					if prepares.Load() != 2 {
						t.Fatal("no overlap")
					}
					return Completion{Lease: l, Verified: true}, nil
				}
				if _, err := slot.Execute(ctx, a, &h); err != nil {
					t.Fatal(err)
				}
				target := h.Root
				if mode == "revoked" {
					cancel()
				}
				if mode == "other-instance" {
					target = root("other")
				}
				if mode != "drain" {
					result, err := slot.Execute(ctx, action(target), nil)
					if err != nil {
						t.Fatal(err)
					}
					want := uint64(2)
					if mode == "hit" {
						want = 1
					}
					if (mode == "hit" && result.Lease.Bank != 1) || result.Lease.Generation != want {
						t.Fatal(result)
					}
				}
				if err := slot.Close(); err != nil {
					t.Fatal(err)
				}
				if cleans.Load() != prepares.Load() {
					t.Fatal("unreclaimed generation")
				}
			})
		})
	}
}

func TestHintWaitsForPreviousCleanAndJoinsOnMismatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var writing, started atomic.Bool
		s := New(testStorage{clean: func(l Lease) error {
			if l.Bank == 0 && l.Generation == 1 {
				<-release
			}
			if l.Bank == 0 && writing.Load() {
				t.Error("cleaning while writing")
			}
			return nil
		}, prepare: func(ctx context.Context, l Lease, d digest.Digest) error {
			if d == root("hint") {
				writing.Store(true)
				started.Store(true)
				<-ctx.Done()
				writing.Store(false)
				return ctx.Err()
			}
			return nil
		}})
		if _, err := s.Execute(t.Context(), action(root("a")), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Execute(t.Context(), action(root("b")), &Hint{root("hint"), t.Context()}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if started.Load() {
			t.Fatal("prepared before clean")
		}
		close(release)
		synctest.Wait()
		if !writing.Load() {
			t.Fatal("missing background writer")
		}
		if _, err := s.Execute(t.Context(), action(root("different")), nil); err != nil {
			t.Fatal(err)
		}
		if writing.Load() {
			t.Fatal("stale writer")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestQuarantine(t *testing.T) {
	for _, mode := range []string{"stale", "missing", "disconnect", "flush", "wrong-bank", "wrong-id"} {
		t.Run(mode, func(t *testing.T) {
			var uploads, cleans atomic.Int32
			s := New(testStorage{clean: func(Lease) error { cleans.Add(1); return nil }})
			a := action(root("x"))
			a.Run = func(_ context.Context, l Lease) (Completion, error) {
				switch mode {
				case "disconnect":
					return Completion{}, context.Canceled
				case "stale":
					l.Generation--
				case "wrong-id":
					l.ID = "different"
				case "wrong-bank":
					l.Bank = 1
				}
				return Completion{Lease: l, Verified: mode != "missing"}, nil
			}
			a.UploadAndFlush = func(context.Context, Completion) error {
				uploads.Add(1)
				return errors.New("flush failed")
			}
			for i := 0; i < 2; i++ {
				if _, err := s.Execute(t.Context(), a, nil); !errors.Is(err, ErrQuarantined) {
					t.Fatal(err)
				}
			}
			if err := s.Close(); !errors.Is(err, ErrQuarantined) {
				t.Fatal(err)
			}
			want := int32(0)
			if mode == "flush" {
				want = 1
			}
			if uploads.Load() != want || cleans.Load() != 0 {
				t.Fatal("unsafe publication or removal")
			}
		})
	}
}

func TestCleanupFailureAndCommandFailure(t *testing.T) {
	for _, speculate := range []bool{false, true} {
		failed := errors.New("unable to remove tree")
		release := make(chan struct{})
		s := New(testStorage{clean: func(l Lease) error {
			<-release
			return failed
		}})
		a := action(root("a"))
		a.Run = func(_ context.Context, l Lease) (Completion, error) {
			return Completion{Lease: l, Verified: true, ExitCode: 42}, nil
		}
		uploaded := false
		a.UploadAndFlush = func(_ context.Context, c Completion) error { uploaded = c.ExitCode == 42; return nil }
		if _, err := s.Execute(t.Context(), a, nil); err != nil || !uploaded {
			t.Fatal(err)
		}
		var h *Hint
		if speculate {
			h = &Hint{root("c"), t.Context()}
		}
		if _, err := s.Execute(t.Context(), action(root("b")), h); err != nil {
			t.Fatal(err)
		}
		close(release)
		if _, err := s.Execute(t.Context(), action(root("c")), nil); !errors.Is(err, failed) || !errors.Is(err, ErrQuarantined) {
			t.Fatal(err)
		}
		if err := s.Close(); !errors.Is(err, failed) {
			t.Fatal(err)
		}
	}
}

func TestRecoveredRunnerPanicQuarantinesSlot(t *testing.T) {
	var cleans atomic.Int32
	s := New(testStorage{clean: func(Lease) error { cleans.Add(1); return nil }})
	a := action(root("x"))
	a.Run = func(context.Context, Lease) (Completion, error) { panic("crash") }
	func() {
		defer func() {
			if recover() != "crash" {
				t.Fatal("runner panic lost")
			}
		}()
		_, _ = s.Execute(t.Context(), a, nil)
	}()
	if _, err := s.Execute(t.Context(), action(a.Root), nil); !errors.Is(err, ErrQuarantined) {
		t.Fatal(err)
	}
	if err := s.Close(); !errors.Is(err, ErrQuarantined) || cleans.Load() != 0 {
		t.Fatal("unexpected release after panic", err)
	}
}

func TestMispredictionUsesFirstCleanBank(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		s := New(testStorage{clean: func(l Lease) error {
			if l.Bank == 1 {
				<-block
			}
			return nil
		}})
		start := action(root("first"))
		start.Run = func(_ context.Context, l Lease) (Completion, error) {
			h := Hint{root("wrong"), t.Context()}
			stale := l
			stale.Generation++
			if s.OfferHint(stale, h) || !s.OfferHint(l, h) || s.OfferHint(l, h) {
				t.Fatal("late hint acceptance")
			}
			synctest.Wait()
			return Completion{Lease: l, Verified: true}, nil
		}
		c, err := s.Execute(t.Context(), start, nil)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if s.OfferHint(c.Lease, Hint{root("late"), t.Context()}) {
			t.Fatal("accepted after Run")
		}
		// First discard a staged tree, then cancel a hint waiting for that
		// same tree's cleaner. Neither may delay work on bank zero.
		for i := range 2 {
			var h *Hint
			if i == 0 {
				h = &Hint{root("wrong"), t.Context()}
			}
			c, err = s.Execute(t.Context(), action(root("actual")), h)
			if err != nil || c.Lease.Bank != 0 || c.Lease.Generation != uint64(i+2) {
				t.Fatal(c, err)
			}
			synctest.Wait()
		}
		close(block)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestPromotionObservesFailedSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failed := errors.New("cleanup failed")
		s := New(testStorage{clean: func(l Lease) error {
			if l.Bank == 0 {
				return failed
			}
			return nil
		}})
		a := action(root("first"))
		if _, err := s.Execute(t.Context(), a, &Hint{root("match"), t.Context()}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		second := action(root("match"))
		second.Run = func(context.Context, Lease) (Completion, error) {
			t.Fatal("ran after cleanup failed")
			return Completion{}, nil
		}
		if _, err := s.Execute(t.Context(), second, nil); !errors.Is(err, failed) || !errors.Is(err, ErrQuarantined) {
			t.Fatal(err)
		}
		if err := s.Close(); !errors.Is(err, failed) {
			t.Fatal(err)
		}
	})
}
