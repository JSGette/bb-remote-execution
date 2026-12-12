package main

import (
	"context"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	runnerpb "github.com/buildbarn/bb-remote-execution/pkg/proto/runner"
	"github.com/buildbarn/bb-remote-execution/pkg/runner"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Only the trusted worker supplies the action root and log paths. The
// command, its working directory and its environment come from the action.
// Resolve those inside the new mount namespace, including the executable.
type bubblewrapRunner struct {
	runnerpb.RunnerServer
	build string
}

func newBubblewrapRunner(base runnerpb.RunnerServer, build string) (runnerpb.RunnerServer, error) {
	if !filepath.IsAbs(build) {
		return nil, status.Error(codes.InvalidArgument, "Absolute build directory required")
	}
	resolved, err := filepath.EvalSymlinks(build)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "Failed to resolve build path: %v", err)
	}
	// /usr is bind-mounted recursively for the toolchain.
	if resolved == "/" || resolved == "/usr" || strings.HasPrefix(resolved, "/usr/") {
		return nil, status.Error(codes.InvalidArgument, "Build directory must be outside the toolchain")
	}
	return bubblewrapRunner{RunnerServer: base, build: resolved}, nil
}

func (r bubblewrapRunner) Run(ctx context.Context, req *runnerpb.RunRequest) (*runnerpb.RunResponse, error) {
	if !fs.ValidPath(req.InputRootDirectory) || !strings.HasSuffix(req.InputRootDirectory, "/root") ||
		(req.WorkingDirectory != "" && req.WorkingDirectory != "." && !fs.ValidPath(req.WorkingDirectory)) || len(req.Arguments) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Invalid sandbox paths or command")
	}
	parent := path.Dir(req.InputRootDirectory)
	if req.StdoutPath != parent+"/stdout" || req.StderrPath != parent+"/stderr" {
		return nil, status.Error(codes.InvalidArgument, "Invalid sandbox log paths")
	}
	args := []string{
		"/usr/bin/bwrap", "--unshare-all", "--unshare-user", "--disable-userns", "--die-with-parent", "--new-session", "--cap-drop", "ALL",
		"--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
		"--bind", path.Join(r.build, req.InputRootDirectory), "/work",
		"--chdir", path.Join("/work", req.WorkingDirectory),
		"--", "/usr/bin/env", "-i", "--",
	}
	// Do not pass action environment variables to the host's dynamic loader.
	for name, v := range req.EnvironmentVariables {
		value, ok := runner.GetPlainString(v)
		if !ok || name == "" || strings.Contains(name, "=") {
			return nil, status.Error(codes.InvalidArgument, "Invalid sandbox environment")
		}
		args = append(args, name+"="+value)
	}
	for _, arg := range req.Arguments[1:] {
		if _, ok := runner.GetPlainString(arg); !ok {
			return nil, status.Error(codes.InvalidArgument, "Host path directives are unavailable inside sandbox")
		}
	}
	// env parses assignments until the first non-assignment. Prevent argv[0]
	// from being silently reinterpreted as part of the environment.
	program, ok := runner.GetPlainString(req.Arguments[0])
	if !ok || program == "" || strings.Contains(program, "=") {
		return nil, status.Error(codes.InvalidArgument, "Invalid sandbox executable")
	}
	return r.RunnerServer.Run(ctx, &runnerpb.RunRequest{
		Arguments:          append(runner.NewPlainStringTemplates(args), req.Arguments...),
		InputRootDirectory: req.InputRootDirectory,
		StdoutPath:         req.StdoutPath,
		StderrPath:         req.StderrPath,
	})
}
