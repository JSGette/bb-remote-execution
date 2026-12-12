package doublebuffer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestBudgetReservesForegroundAndCleanupCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, err := NewIOBudget(2, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		flag := new(atomic.Bool)
		flag.Store(true)
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), speculationKey{}, flag))
		defer cancel()
		release := make(chan struct{})
		done := make(chan error, 2)
		go func() { done <- b.input(ctx, func() error { <-release; return nil }) }()
		synctest.Wait()
		go func() { done <- b.input(ctx, func() error { t.Error("exceeded speculation budget"); return nil }) }()
		synctest.Wait()
		if err := b.input(t.Context(), func() error {
			if b.inputs.TryAcquire(1) {
				t.Error("exceeded input budget")
			}
			if !b.cleaners.TryAcquire(1) {
				t.Fatal("cleanup starved")
			}
			b.cleaners.Release(1)
			cancel()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if !b.inputs.TryAcquire(2) || !b.speculative.TryAcquire(1) {
			t.Fatal("leaked permits")
		}
	})
}
