// Package doublebuffer implements an experimental two-workspace execution
// slot. It does not launch commands or provide a security sandbox.
package doublebuffer

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/buildbarn/bb-storage/pkg/digest"
)

var (
	ErrBusy        = errors.New("slot already in use")
	ErrClosed      = errors.New("slot closed")
	ErrQuarantined = errors.New("slot quarantined")
)

// Lease identifies one use of a bank. Never use a digest as an attempt ID.
// The runner adapter must authenticate the endpoint and check its epoch.
type Lease struct {
	Bank       int
	Generation uint64
	ID         string
}

// Storage owns two initially clean, disjoint directories. Calls for different
// banks may overlap. Prepare must join all writers even on cancellation.
// Clean must tolerate a never-started preparation and verify emptiness.
type Storage interface {
	Prepare(context.Context, Lease, digest.Digest) error
	Clean(Lease) error
}

// Completion is supplied by a trusted supervisor, never by the action.
// A nonzero exit code is a normal result and may have useful outputs.
type Completion struct {
	Lease    Lease
	Verified bool
	ExitCode int
}

// Action is an authorized assignment. Run includes quiescence. UploadAndFlush
// must wait for all consumers of workspace data, including deferred readers.
// An error from either callback conservatively quarantines the workspace.
type Action struct {
	Root           digest.Digest
	Run            func(context.Context, Lease) (Completion, error)
	UploadAndFlush func(context.Context, Completion) error
}

// Hint permits preparation only. Its context must be revoked on expiry or
// reassignment. Use a single authorization domain and materialization policy
// per slot. The digest includes the instance name and digest function.
type Hint struct {
	Root    digest.Digest
	Context context.Context
}

type bank struct {
	generation uint64
	cleaning   chan error
}

type speculationKey struct{}

// A matching assignment promotes remaining work to foreground priority.
func isSpeculative(ctx context.Context) bool {
	flag, _ := ctx.Value(speculationKey{}).(*atomic.Bool)
	return flag != nil && flag.Load()
}

type pending struct {
	spec   atomic.Bool
	lease  Lease
	hint   Hint
	cancel context.CancelFunc
	done   chan error
	prior  chan error // returned to the bank if canceled before cleanup finished
}

// Slot admits one foreground action. The controller owns all state except
// the result channels. Each bank has at most one maintenance operation.
type Slot struct {
	mu      sync.Mutex
	storage Storage
	banks   [2]bank
	next    int
	staged  *pending
	closed  bool
	failure error

	// OfferHint may access the idle bank only while the foreground
	// callback is running and accepting a hint for this exact lease.
	offerMu   sync.Mutex
	accepting Lease
}

func New(storage Storage) *Slot { return &Slot{storage: storage} }

func (s *Slot) lease(i int) Lease {
	s.banks[i].generation++
	return Lease{Bank: i, Generation: s.banks[i].generation, ID: rand.Text()}
}

func (s *Slot) quarantine(err error) error {
	s.failure = errors.Join(s.failure, fmt.Errorf("%w: %w", ErrQuarantined, err))
	if s.staged != nil {
		s.staged.cancel()
	}
	return s.failure
}

func (s *Slot) retire(l Lease) {
	s.retireWith(l, func() error { return s.storage.Clean(l) })
}

func (s *Slot) retireWith(l Lease, clean func() error) {
	done := make(chan error, 1)
	s.banks[l.Bank].cleaning = done
	go func() { done <- clean() }()
}

func (s *Slot) cleaned(i int, err error) error {
	s.banks[i].cleaning = nil
	if err != nil {
		return s.quarantine(fmt.Errorf("clean bank %d: %w", i, err))
	}
	return nil
}

// waitClean leaves a canceled wait retryable without losing a cleaner error.
func (s *Slot) waitClean(ctx context.Context, i int) error {
	if s.banks[i].cleaning == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-s.banks[i].cleaning:
		return s.cleaned(i, err)
	}
}

func (s *Slot) pollClean(i int) error {
	select {
	case err := <-s.banks[i].cleaning:
		return s.cleaned(i, err)
	default:
		return nil
	}
}

// firstClean prefers alternation on ties. In particular a misprediction
// must not strand an already clean bank behind a speculative teardown.
func (s *Slot) firstClean(ctx context.Context) (int, error) {
	a, b := s.next, 1-s.next
	for _, i := range []int{a, b} {
		if err := s.pollClean(i); err != nil {
			return 0, err
		}
	}
	if s.banks[a].cleaning == nil {
		return a, nil
	}
	if s.banks[b].cleaning == nil {
		return b, nil
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case err := <-s.banks[a].cleaning:
		return a, s.cleaned(a, err)
	case err := <-s.banks[b].cleaning:
		return b, s.cleaned(b, err)
	}
}

func validHint(h Hint) bool {
	return h.Context != nil && h.Context.Err() == nil && h.Root != digest.BadDigest
}

// OfferHint accepts one late scheduler suggestion during Run. Requiring
// the current lease prevents delayed responses from affecting later turns.
func (s *Slot) OfferHint(current Lease, h Hint) bool {
	s.offerMu.Lock()
	defer s.offerMu.Unlock()
	if current.ID == "" || current != s.accepting || !validHint(h) {
		return false
	}
	s.accepting = Lease{}
	s.stage(1-current.Bank, h)
	return true
}

func (s *Slot) run(ctx context.Context, a Action, l Lease, next *Hint) (Completion, error) {
	if next != nil && validHint(*next) {
		s.stage(1-l.Bank, *next)
	} else {
		s.offerMu.Lock()
		s.accepting = l
		s.offerMu.Unlock()
		defer func() {
			s.offerMu.Lock()
			s.accepting = Lease{}
			s.offerMu.Unlock()
		}()
	}
	return a.Run(ctx, l)
}

// stage chains preparation after the previous cleanup on the idle bank.
// Only the scheduler's hint context governs speculation, not the current
// command's deadline. A close or a mismatched assignment cancels it.
func (s *Slot) stage(i int, h Hint) {
	ctx, cancel := context.WithCancel(h.Context)
	h.Context = ctx
	p := &pending{lease: s.lease(i), hint: h, cancel: cancel, done: make(chan error, 1)}
	p.spec.Store(true)
	ctx = context.WithValue(ctx, speculationKey{}, &p.spec)
	s.staged = p
	b := &s.banks[i]
	cleaning := b.cleaning
	b.cleaning = nil
	go func() {
		if cleaning != nil {
			select {
			case <-ctx.Done():
				p.prior = cleaning
				p.done <- ctx.Err()
				return
			case err := <-cleaning:
				if err != nil {
					p.done <- fmt.Errorf("%w: clean bank %d: %w", ErrQuarantined, i, err)
					return
				}
			}
		}
		if err := ctx.Err(); err != nil {
			p.done <- err
			return
		}
		p.done <- s.storage.Prepare(ctx, p.lease, h.Root)
	}()
}

// resolve joins speculative writers before either promotion or discard.
// A failed speculative fetch is retried using the real assignment.
func (s *Slot) resolve(ctx context.Context, root digest.Digest) (Lease, bool, error) {
	p := s.staged
	if p == nil {
		return Lease{}, false, nil
	}
	match := root == p.hint.Root && !s.closed
	if match {
		p.spec.Store(false)
	} else {
		p.cancel()
	}
	select {
	case <-ctx.Done():
		p.cancel()
		return Lease{}, false, ctx.Err()
	case err := <-p.done:
		s.staged = nil
		defer p.cancel()
		if errors.Is(err, ErrQuarantined) {
			return Lease{}, false, s.quarantine(err)
		}
		if match && err == nil && p.hint.Context.Err() == nil && ctx.Err() == nil {
			return p.lease, true, nil
		}
		if p.prior != nil {
			s.banks[p.lease.Bank].cleaning = p.prior
		} else {
			s.retire(p.lease)
		}
		return Lease{}, false, nil
	}
}

// Execute authorizes only a.Root. It may overlap cleanup and a single
// optional preparation with Run and UploadAndFlush on the opposite bank.
// Concurrent callers get ErrBusy instead of becoming a second worker.
func (s *Slot) Execute(ctx context.Context, a Action, next *Hint) (Completion, error) {
	if !s.mu.TryLock() {
		return Completion{}, ErrBusy
	}
	defer s.mu.Unlock()
	if s.closed {
		return Completion{}, ErrClosed
	}
	if s.failure != nil {
		return Completion{}, s.failure
	}
	if a.Root == digest.BadDigest || a.Run == nil || a.UploadAndFlush == nil {
		return Completion{}, errors.New("incomplete assignment")
	}
	if err := ctx.Err(); err != nil {
		return Completion{}, err
	}
	l, hit, err := s.resolve(ctx, a.Root)
	if err != nil {
		return Completion{}, err
	}
	if !hit {
		i, err := s.firstClean(ctx)
		if err != nil {
			return Completion{}, err
		}
		if err := ctx.Err(); err != nil {
			return Completion{}, err
		}
		l = s.lease(i)
		if err := s.storage.Prepare(ctx, l, a.Root); err != nil {
			if errors.Is(err, ErrQuarantined) {
				return Completion{}, s.quarantine(err)
			}
			s.retire(l)
			return Completion{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		s.retire(l)
		return Completion{}, err
	}
	s.next = 1 - l.Bank
	// A promotion skips firstClean. Check the other bank's health
	// before starting a command or scheduling further speculation.
	if err := s.pollClean(s.next); err != nil {
		s.retire(l)
		return Completion{}, err
	}
	// If the caller recovers a callback panic, this slot must still
	// refuse further assignments. Let the original panic propagate.
	finished := false
	defer func() {
		if !finished && s.failure == nil {
			s.quarantine(errors.New("execution interrupted before release"))
		}
	}()
	result, err := s.run(ctx, a, l, next)
	if err != nil {
		return Completion{}, s.quarantine(fmt.Errorf("run: %w", err))
	}
	if !result.Verified || result.Lease != l {
		return Completion{}, s.quarantine(errors.New("missing or stale completion"))
	}
	if err := a.UploadAndFlush(ctx, result); err != nil {
		return Completion{}, s.quarantine(fmt.Errorf("upload and flush: %w", err))
	}
	s.retire(l)
	finished = true
	return result, nil
}

// Close drains background jobs and discards unassigned inputs. It does not
// erase quarantined data. The owner must stop submitting commands first.
func (s *Slot) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		_, _, _ = s.resolve(context.Background(), digest.BadDigest)
		for i := range s.banks {
			_ = s.waitClean(context.Background(), i)
		}
	}
	return s.failure
}
