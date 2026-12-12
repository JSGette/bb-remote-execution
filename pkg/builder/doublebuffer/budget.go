package doublebuffer

import (
	"context"
	"errors"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-remote-execution/pkg/cas"
	"github.com/buildbarn/bb-storage/pkg/digest"
	"github.com/buildbarn/bb-storage/pkg/filesystem"
	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"golang.org/x/sync/semaphore"
)

// IOBudget is shared by all slots on a worker. Speculative requests must
// enter their smaller pool before competing for input capacity. An
// independent cleanup pool guarantees progress when downloads saturate.
type IOBudget struct {
	inputs, speculative, cleaners *semaphore.Weighted
	concurrency                   int64
}

func NewIOBudget(inputs, speculative, cleaners int64) (*IOBudget, error) {
	if inputs < 1 || speculative < 1 || speculative > inputs || cleaners < 1 {
		return nil, errors.New("invalid I/O limits")
	}
	return &IOBudget{
		inputs:      semaphore.NewWeighted(inputs),
		speculative: semaphore.NewWeighted(speculative),
		cleaners:    semaphore.NewWeighted(cleaners),
		concurrency: inputs,
	}, nil
}

func (b *IOBudget) input(ctx context.Context, fn func() error) error {
	if isSpeculative(ctx) {
		if err := b.speculative.Acquire(ctx, 1); err != nil {
			return err
		}
		defer b.speculative.Release(1)
	}
	if err := b.inputs.Acquire(ctx, 1); err != nil {
		return err
	}
	defer b.inputs.Release(1)
	return fn()
}

type limitedDirectories struct {
	cas.DirectoryFetcher
	budget *IOBudget
}

func (d limitedDirectories) GetDirectory(ctx context.Context, key digest.Digest) (*re.Directory, error) {
	var dir *re.Directory
	err := d.budget.input(ctx, func() error {
		var err error
		dir, err = d.DirectoryFetcher.GetDirectory(ctx, key)
		return err
	})
	return dir, err
}

type limitedFiles struct {
	cas.FileFetcher
	budget *IOBudget
}

func (f limitedFiles) GetFile(ctx context.Context, d digest.Digest, dir filesystem.Directory, name path.Component, executable bool) error {
	return f.budget.input(ctx, func() error { return f.FileFetcher.GetFile(ctx, d, dir, name, executable) })
}
