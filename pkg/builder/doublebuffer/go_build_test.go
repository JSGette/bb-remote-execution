//go:build darwin || linux

package doublebuffer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-storage/pkg/digest"
)

const mixPackage = "bench.local/mix"

// Use three different main packages so even a successfully linked stale
// input tree fails verification. All roots share the generated library.
type goProject struct {
	f       *fixture
	deps    digest.Digest
	roots   [3]digest.Digest
	want    [3]string
	sources []string
	tools   string
}

func (p *goProject) add(name string, data []byte) *re.FileNode {
	d := hash(data)
	p.f.data[d] = data
	return &re.FileNode{Name: name, Digest: d.GetProto()}
}

// Each generated file contributes a live chain of functions. Calling
// through the table keeps the driver small even for thousands of files.
func (p *goProject) generate(n int, std digest.Digest, cfg []byte) {
	lib := &re.Directory{}
	var table strings.Builder
	table.WriteString("package mix\n\nvar parts = [...]func(uint64) uint64{\n")
	values := [3]uint64{1, 2, 3}
	for i := range n {
		var src strings.Builder
		src.WriteString("package mix\n")
		fmt.Fprintf(&table, "part%d,\n", i)
		fmt.Fprintf(&src, "\nfunc part%d(x uint64) uint64 {\n", i)
		for j := range 8 {
			fmt.Fprintf(&src, "x = mix%d(x)\n", i*8+j)
		}
		src.WriteString("return x\n}\n")
		for j := range 8 {
			k := i*8 + j
			salt := uint64(k+1) * 0x9e3779b97f4a7c15
			fmt.Fprintf(&src, "\n//go:noinline\nfunc mix%d(x uint64) uint64 {\nreturn (x ^ %#x) * 1099511628211\n}\n", k, salt)
			for v := range values {
				values[v] = (values[v] ^ salt) * 1099511628211
			}
		}
		lib.Files = append(lib.Files, p.add(fmt.Sprintf("part%04d.go", i), []byte(src.String())))
	}
	table.WriteString("}\n\nfunc Run(x uint64) uint64 {\nfor _, f := range parts { x = f(x) }\nreturn x\n}\n")
	lib.Files = append(lib.Files, p.add("run.go", []byte(table.String())))
	for _, file := range lib.Files {
		p.sources = append(p.sources, "deps/lib/"+file.Name)
	}
	p.deps = p.f.record(&re.Directory{
		Files: []*re.FileNode{p.add("importcfg", cfg)},
		Directories: []*re.DirectoryNode{
			{Name: "lib", Digest: p.f.record(lib).GetProto()},
			{Name: "std", Digest: std.GetProto()},
		},
	})
	for i, v := range values {
		main := fmt.Sprintf("package main\n\nimport %q\n\nfunc main() { println(mix.Run(%d)) }\n", mixPackage, i+1)
		p.roots[i] = p.f.record(&re.Directory{
			Files:       []*re.FileNode{p.add("main.go", []byte(main))},
			Directories: []*re.DirectoryNode{{Name: "deps", Digest: p.deps.GetProto()}},
		})
		p.want[i] = strconv.FormatUint(v, 10)
	}
}

// Resolve the host SDK outside the timer. The linker sees only bank-relative
// paths in importcfg, never paths into the host's Go build cache.
func newGoProject(t testing.TB, files int) *goProject {
	t.Helper()
	root := runtime.GOROOT()
	goBin := filepath.Join(root, "bin", "go")
	run := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), goBin, args...)
		cmd.Env = append(os.Environ(), "GOROOT="+root, "GOTOOLCHAIN=local", "GOFLAGS=", "GOENV=off", "GOWORK=off", "CGO_ENABLED=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	p := &goProject{f: newFixture(), tools: run("env", "GOTOOLDIR")}
	exports := run("list", "-deps", "-export", "-f", "{{if .Export}}{{.ImportPath}}={{.Export}}{{end}}", "runtime")
	var cfg bytes.Buffer
	std := &re.Directory{}
	for line := range strings.Lines(exports) {
		pkg, archive, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		data, err := os.ReadFile(archive)
		if err != nil {
			t.Fatal(err)
		}
		name := fmt.Sprintf("pkg%04d.a", len(std.Files))
		std.Files = append(std.Files, p.add(name, data))
		fmt.Fprintf(&cfg, "packagefile %s=deps/std/%s\n", pkg, name)
	}
	fmt.Fprintf(&cfg, "packagefile %s=mix.a\n", mixPackage)
	p.generate(files, p.f.record(std), cfg.Bytes())
	return p
}

type goBuild struct {
	*goProject
	compileNS, linkNS, verifyNS, collectNS atomic.Int64
}

func (g *goBuild) build(ctx context.Context, dir string, turn int, offer func() error) error {
	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0700); err != nil {
		return err
	}
	run := func(total *atomic.Int64, tool string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, tool, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOROOT="+runtime.GOROOT(), "TMPDIR="+tmp, "GODEBUG=")
		start := time.Now()
		out, err := cmd.CombinedOutput()
		total.Add(time.Since(start).Nanoseconds())
		if err != nil {
			return "", fmt.Errorf("%s: %w\n%s", tool, err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	// Invoke the tools directly on every turn, bypassing go build's action
	// cache. No shell, wildcard expansion, or source discovery in the timer.
	compile := filepath.Join(g.tools, "compile")
	args := []string{"-pack", "-p", mixPackage, "-trimpath", dir, "-o", "mix.a"}
	if _, err := run(&g.compileNS, compile, append(args, g.sources...)...); err != nil {
		return err
	}
	if err := offer(); err != nil {
		return err
	}
	if _, err := run(&g.compileNS, compile, "-pack", "-p", "main", "-trimpath", dir, "-importcfg", "deps/importcfg", "-o", "main.a", "main.go"); err != nil {
		return err
	}
	if _, err := run(&g.linkNS, filepath.Join(g.tools, "link"), "-linkmode=internal", "-importcfg", "deps/importcfg", "-o", "out", "main.a"); err != nil {
		return err
	}
	got, err := run(&g.verifyNS, filepath.Join(dir, "out"))
	if err != nil {
		return err
	}
	if want := g.want[turn%2]; got != want {
		return fmt.Errorf("generated executable returned %q, want %q", got, want)
	}
	return nil
}

// Model digest computation during upload without retaining the executable.
func (g *goBuild) collect(name string) error {
	start := time.Now()
	defer func() { g.collectNS.Add(time.Since(start).Nanoseconds()) }()
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	_, err = io.Copy(sha256.New(), f)
	return errors.Join(err, f.Close())
}

func (g *goBuild) job() loadCase {
	return loadCase{source: g.f, template: g.deps, roots: g.roots, run: g.build, collect: g.collect}
}

func BenchmarkGoBuild(b *testing.B) {
	if os.Getenv("BB_GO") != "1" {
		b.Skip("set BB_GO=1 to run the Go compiler and linker")
	}
	cfg := loadConfig(b, 1, 128, 2048)
	project := newGoProject(b, cfg.files)
	cfg.matrix(b, "go", func(b *testing.B, method, mode string) {
		g := &goBuild{goProject: project}
		cfg.measure(b, method, mode, g.job())
		g.report(b, cfg.slots)
	})
}

func (g *goBuild) report(b *testing.B, slots int) {
	divisor := float64(b.N*slots) * 1000
	b.ReportMetric(float64(g.compileNS.Load())/divisor, "compile-us/action")
	b.ReportMetric(float64(g.linkNS.Load())/divisor, "link-us/action")
	b.ReportMetric(float64(g.verifyNS.Load())/divisor, "verify-us/action")
	b.ReportMetric(float64(g.collectNS.Load())/divisor, "collect-us/action")
}

func TestGoSourceGenerator(t *testing.T) {
	makeProject := func() *goProject {
		f := newFixture()
		p := &goProject{f: f}
		p.generate(3, f.record(&re.Directory{}), nil)
		return p
	}
	p, q := makeProject(), makeProject()
	if p.roots != q.roots || p.want != q.want || len(p.sources) != 4 {
		t.Fatal("unstable generated inputs")
	}
	for i := range p.roots {
		j := (i + 1) % 3
		if p.roots[i] == p.roots[j] || p.want[i] == p.want[j] {
			t.Fatal("indistinguishable inputs")
		}
	}
	for _, dir := range p.f.dirs {
		for _, node := range dir.Files {
			if strings.HasSuffix(node.Name, ".go") {
				d, err := p.deps.GetDigestFunction().NewDigestFromProto(node.Digest)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := parser.ParseFile(token.NewFileSet(), node.Name, p.f.data[d], parser.AllErrors); err != nil {
					t.Error(err)
				}
			}
		}
	}
}

func TestGoBuildIntegration(t *testing.T) {
	if os.Getenv("BB_GO") != "1" {
		t.Skip("requires a native Go toolchain and executable TMPDIR")
	}
	g := &goBuild{goProject: newGoProject(t, 3)}
	s, err := NewNativeStorage(t.TempDir(), g.f, g.f, 4)
	if err != nil {
		t.Fatal(err)
	}
	slot := New(s)
	err = g.job().execute(t.Context(), slot, s, "lookahead", make([]time.Duration, 2))
	if err := errors.Join(err, slot.Close(), s.Close()); err != nil {
		t.Fatal(err)
	}
	if g.compileNS.Load() == 0 || g.linkNS.Load() == 0 || g.verifyNS.Load() == 0 || g.collectNS.Load() == 0 {
		t.Fatal("missing tool phase")
	}
}
