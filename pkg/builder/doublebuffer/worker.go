package doublebuffer

import (
	"context"
	"crypto/rand"
	"errors"
	"log"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/access"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-remote-execution/pkg/proto/remoteworker"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// WorkerDirectories bridges the synchronous LocalBuildExecutor to two
// persistent native directories. Only the worker sees their parent. Each
// attempt gets a unique subdirectory, even after cancellation or retry.
// Use one instance per thread, with Wrap outside the storage flush.
type WorkerDirectories struct {
	root   builder.BuildDirectory
	names  [2]path.Component
	banks  [2]builder.BuildDirectory
	slot   Slot
	active Lease
}

func NewWorkerDirectories(root builder.BuildDirectory) (*WorkerDirectories, error) {
	d := &WorkerDirectories{root: root}
	for i := range d.banks {
		name := path.MustNewComponent("bank-" + rand.Text())
		if err := root.Mkdir(name, 0700); err != nil {
			return nil, errors.Join(err, d.Close())
		}
		bank, err := root.EnterBuildDirectory(name)
		if err != nil {
			return nil, errors.Join(err, root.Remove(name), d.Close())
		}
		d.names[i], d.banks[i] = name, bank
	}
	return d, nil
}

// GetBuildDirectory runs under the executor lock. The ordinary input
// walker populates root/ below this directory and handles CAS failures.
func (d *WorkerDirectories) GetBuildDirectory(ctx context.Context, _ *digest.Digest) (builder.BuildDirectory, *path.Trace, error) {
	s := &d.slot
	if s.closed {
		return nil, nil, ErrClosed
	}
	if s.failure != nil {
		return nil, nil, s.failure
	}
	if d.active.ID != "" {
		return nil, nil, ErrBusy
	}
	i, err := s.firstClean(ctx)
	if err != nil {
		return nil, nil, err
	}
	l := s.lease(i)
	name := path.MustNewComponent(l.ID)
	if err := d.banks[i].Mkdir(name, 0700); err != nil {
		return nil, nil, s.quarantine(err)
	}
	dir, err := d.banks[i].EnterBuildDirectory(name)
	if err != nil {
		return nil, nil, s.quarantine(err)
	}
	d.active = l
	s.next = 1 - i
	return dir, (*path.Trace)(nil).Append(d.names[i]).Append(name), nil
}

func (d *WorkerDirectories) finish(err error) {
	l := d.active
	if l.ID == "" {
		return
	}
	d.active = Lease{}
	if err != nil {
		// Fail closed on ambiguous runner completion or a failed flush.
		d.slot.quarantine(err)
		return
	}
	d.slot.retireWith(l, func() error { return d.banks[l.Bank].RemoveAll(path.MustNewComponent(l.ID)) })
}

// Close waits for accepted cleanup jobs. Never recursively remove a
// quarantined workspace during shutdown.
func (d *WorkerDirectories) Close() error {
	err := d.slot.Close()
	for i, bank := range d.banks {
		if bank != nil {
			err = errors.Join(err, bank.Close(), d.root.Remove(d.names[i]))
		}
	}
	return err
}

type workerExecutor struct {
	builder.BuildExecutor
	dirs *WorkerDirectories
}

func (d *WorkerDirectories) Wrap(base builder.BuildExecutor) builder.BuildExecutor {
	return &workerExecutor{BuildExecutor: base, dirs: d}
}

func (e *workerExecutor) CheckReadiness(ctx context.Context) error {
	d := e.dirs
	d.slot.mu.Lock()
	defer d.slot.mu.Unlock()
	err := e.BuildExecutor.CheckReadiness(ctx)
	// The readiness check never launches an action.
	d.finish(nil)
	return err
}

func (e *workerExecutor) Execute(ctx context.Context, fp pool.FilePool, monitor access.UnreadDirectoryMonitor, fn digest.Function, req *remoteworker.DesiredState_Executing, updates chan<- *remoteworker.CurrentState_Executing) *re.ExecuteResponse {
	d := e.dirs
	d.slot.mu.Lock()
	defer d.slot.mu.Unlock()
	if d.slot.closed || d.slot.failure != nil {
		response := builder.NewDefaultExecuteResponse(req)
		response.Status = status.New(codes.Unavailable, "Native workspace unavailable").Proto()
		return response
	}
	response := e.BuildExecutor.Execute(ctx, fp, monitor, fn, req, updates)
	if l := d.active; l.ID != "" {
		log.Printf("Private workspace action=%s bank=%d generation=%d", req.GetActionDigest().GetHash(), l.Bank, l.Generation)
	}
	d.finish(status.ErrorProto(response.Status))
	return response
}
