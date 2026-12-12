package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	runnerpb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-remote-execution/pkg/runner"
)

type captureRunner struct {
	runnerpb.RunnerServer
	request *runnerpb.RunRequest
}

func (r *captureRunner) Run(_ context.Context, req *runnerpb.RunRequest) (*runnerpb.RunResponse, error) {
	r.request = req
	return &runnerpb.RunResponse{}, nil
}

func TestSandboxCommand(t *testing.T) {
	base := &captureRunner{}
	sandbox := bubblewrapRunner{RunnerServer: base, build: "/private/build"}
	req := &runnerpb.RunRequest{
		InputRootDirectory: "bank/attempt/root", WorkingDirectory: "sub",
		StdoutPath: "bank/attempt/stdout", StderrPath: "bank/attempt/stderr",
		Arguments:            runner.NewPlainStringTemplates([]string{"gcc", "-c", "file.cc"}),
		EnvironmentVariables: map[string]*runnerpb.StringTemplate{"PATH": runner.NewPlainStringTemplate("/usr/bin")},
	}
	if _, err := sandbox.Run(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	var args []string
	for _, a := range base.request.Arguments {
		args = append(args, a.GetPrefix())
	}
	if len(base.request.EnvironmentVariables) > 0 || base.request.WorkingDirectory != "" || args[0] != "/usr/bin/bwrap" {
		t.Fatalf("untrusted settings reached host command: %v", base.request)
	}
	want := []string{"--bind", "/private/build/bank/attempt/root", "/work", "--chdir", "/work/sub", "--", "/usr/bin/env", "-i", "--", "PATH=/usr/bin", "gcc", "-c", "file.cc"}
	if !slices.Equal(args[len(args)-len(want):], want) {
		t.Fatalf("bad sandbox command: %v", args)
	}
	base.request = nil
	for _, dir := range []string{"..", "../sibling", "a/../../other", "/outside"} {
		req.WorkingDirectory = dir
		if _, err := sandbox.Run(t.Context(), req); err == nil {
			t.Errorf("accepted %q", dir)
		}
	}
	req.WorkingDirectory = ""
	req.StdoutPath = "other/stdout"
	if _, err := sandbox.Run(t.Context(), req); err == nil {
		t.Error("allowed log outside action")
	}
	if base.request != nil {
		t.Error("failed sandbox check reached runner")
	}
}

func TestSandboxRejectsExposedBuildDirectory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runner")
	}
	parent := t.TempDir()
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink("/usr", alias); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"relative", "/", "/usr", "/usr/bin", alias} {
		if _, err := newBubblewrapRunner(&captureRunner{}, dir); err == nil {
			t.Errorf("accepted exposed path %q", dir)
		}
	}
	if _, err := newBubblewrapRunner(&captureRunner{}, parent); err != nil {
		t.Fatal(err)
	}
}
