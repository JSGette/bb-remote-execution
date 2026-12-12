package main

import (
	"context"
	"io"
	"testing"

	remoteexecution "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/builder"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/access"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool"
	"github.com/buildbarn/bb-remote-execution/pkg/filesystem/pool/arena"
	"github.com/buildbarn/bb-remote-execution/pkg/proto/remoteworker"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testGroup struct{ shutdown program.Routine }

func (g *testGroup) Go(f program.Routine) { g.shutdown = f }

type testExecutor struct {
	run func(pool.FilePool)
}

func (e testExecutor) CheckReadiness(context.Context) error { return nil }

func (e testExecutor) Execute(_ context.Context, fp pool.FilePool, _ access.UnreadDirectoryMonitor, _ digest.Function, request *remoteworker.DesiredState_Executing, _ chan<- *remoteworker.CurrentState_Executing) *remoteexecution.ExecuteResponse {
	e.run(fp)
	return builder.NewDefaultExecuteResponse(request)
}

func TestArenaExecutor(t *testing.T) {
	group := &testGroup{}
	var late io.Closer
	var stale pool.FilePool
	runs := 0
	base := testExecutor{run: func(fp pool.FilePool) {
		runs++
		_, err := fp.NewFile(pool.ZeroHoleSource, 4097)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		f, err := fp.NewFile(pool.ZeroHoleSource, 0)
		require.NoError(t, err)
		_, err = fp.NewFile(pool.ZeroHoleSource, 0)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		_, err = f.WriteAt([]byte{1}, 0)
		require.NoError(t, err)
		if runs == 1 {
			late = f
			stale = fp
		} else {
			require.NoError(t, f.Close())
		}
	}}
	executor, err := newArenaExecutor(base, group, t.TempDir(), 1, 4096, 0)
	require.NoError(t, err)
	execute := func(ctx context.Context) codes.Code {
		return status.FromProto(executor.Execute(ctx, pool.EmptyFilePool, nil, digest.Function{}, &remoteworker.DesiredState_Executing{}, nil).Status).Code()
	}
	require.Equal(t, codes.OK, execute(t.Context()))
	require.Equal(t, codes.OK, execute(t.Context()))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, codes.Unavailable, execute(canceled))
	require.Equal(t, 2, runs)
	require.NoError(t, late.Close())
	require.NoError(t, executor.CheckReadiness(t.Context()))
	_, err = stale.NewFile(pool.ZeroHoleSource, 0)
	require.ErrorIs(t, err, arena.ErrStale)
	require.Equal(t, codes.OK, execute(t.Context()))
	require.Equal(t, 3, runs)
	require.NoError(t, group.shutdown(canceled, nil, nil))
}

func TestSingleBankWaitsBeforeNextExecution(t *testing.T) {
	group := &testGroup{}
	var late io.Closer
	calls := 0
	base := testExecutor{run: func(fp pool.FilePool) {
		calls++
		f, err := fp.NewFile(pool.ZeroHoleSource, 0)
		require.NoError(t, err)
		if calls == 1 {
			late = f
		} else {
			require.NoError(t, f.Close())
		}
	}}
	be, err := newArenaExecutor(base, group, t.TempDir(), 1, 4096, 1)
	require.NoError(t, err)
	run := func(ctx context.Context) codes.Code {
		return status.FromProto(be.Execute(ctx, pool.EmptyFilePool, nil, digest.Function{}, &remoteworker.DesiredState_Executing{}, nil).Status).Code()
	}
	require.Equal(t, codes.OK, run(t.Context()))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.Equal(t, codes.Unavailable, run(canceled))
	require.Equal(t, 1, calls)
	require.NoError(t, late.Close())
	require.Equal(t, codes.OK, run(t.Context()))
	require.Equal(t, 2, calls)
	require.NoError(t, group.shutdown(canceled, nil, nil))
}
