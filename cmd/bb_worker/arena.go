package main

import (
	"context"
	"log"
	"math"
	"sync"
	"time"

	remoteexecution "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/access"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool/arena"
	"github.com/buildbarn/bb-remote-execution/pkg/proto/remoteworker"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/program"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// One BuildClient serializes Execute calls per thread. An outstanding
// FUSE release on one bank may finish while the other bank is in use.
type arenaExecutor struct {
	builder.BuildExecutor
	banks              *arena.Banks
	maxFiles, maxBytes uint64
	mu                 sync.Mutex // Serialize shutdown with any outstanding Execute call.
	next               int
	pending            []*arena.Generation
}

func newArenaExecutor(base builder.BuildExecutor, group program.Group, directory string, files, size uint64, count uint32) (builder.BuildExecutor, error) {
	const sectorSize = 4096
	if size == 0 || size > (math.MaxUint32/2)*sectorSize {
		return nil, status.Error(codes.InvalidArgument, "Invalid sector arena size")
	}
	if count == 0 {
		count = 2
	}
	if count > 2 {
		return nil, status.Error(codes.InvalidArgument, "Expected one or two sector banks")
	}
	banks, err := arena.New(directory, int(count), uint32((size+sectorSize-1)/sectorSize), sectorSize)
	if err != nil {
		return nil, err
	}
	be := &arenaExecutor{BuildExecutor: base, banks: banks, pending: make([]*arena.Generation, count), maxFiles: files, maxBytes: size}
	group.Go(func(ctx context.Context, _, _ program.Group) error {
		<-ctx.Done()
		be.mu.Lock()
		defer be.mu.Unlock()
		for i := range be.pending {
			if err := be.drain(context.Background(), i); err != nil {
				log.Printf("Sector arena shutdown: %v", err)
			}
		}
		return banks.Close()
	})
	return be, nil
}

func (be *arenaExecutor) drain(ctx context.Context, i int) error {
	if g := be.pending[i]; g != nil {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := g.Reset(ctx); err != nil {
			return status.Errorf(codes.Unavailable, "Cannot recycle sector bank %d: %v", i, err)
		}
		be.pending[i] = nil
	}
	return nil
}

func (be *arenaExecutor) CheckReadiness(ctx context.Context) error {
	be.mu.Lock()
	err := be.drain(ctx, be.next)
	be.mu.Unlock()
	if err != nil {
		return err
	}
	return be.BuildExecutor.CheckReadiness(ctx)
}

func (be *arenaExecutor) Execute(ctx context.Context, _ pool.FilePool, monitor access.UnreadDirectoryMonitor, fn digest.Function, request *remoteworker.DesiredState_Executing, updates chan<- *remoteworker.CurrentState_Executing) *remoteexecution.ExecuteResponse {
	be.mu.Lock()
	defer be.mu.Unlock()
	i := be.next
	if err := be.drain(ctx, i); err != nil {
		response := builder.NewDefaultExecuteResponse(request)
		response.Status = status.Convert(err).Proto()
		return response
	}
	g, err := be.banks.Begin(i)
	if err != nil {
		response := builder.NewDefaultExecuteResponse(request)
		response.Status = status.Newf(codes.Internal, "Cannot open sector bank: %v", err).Proto()
		return response
	}
	be.next = (i + 1) % len(be.pending)
	fp := pool.NewQuotaEnforcingFilePool(pool.NewMetricsFilePool(g), be.maxFiles, be.maxBytes)
	response := be.BuildExecutor.Execute(ctx, fp, monitor, fn, request, updates)
	ready, used, err := g.Seal()
	log.Printf("Sector arena action=%s bank=%d sectors=%d drained=%t", request.GetActionDigest().GetHash(), i, used, ready)
	be.pending[i] = g
	if ready && err == nil {
		err = g.Reset(context.Background())
		if err == nil {
			be.pending[i] = nil
		}
	}
	if err != nil && status.ErrorProto(response.Status) == nil {
		response.Status = status.Newf(codes.Internal, "Cannot retire sector bank: %v", err).Proto()
	}
	return response
}
