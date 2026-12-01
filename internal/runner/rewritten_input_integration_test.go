//go:build docker

package runner_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/teovillanueva/code-runner/internal/runner"
	"github.com/teovillanueva/code-runner/packages/contract/gen/go/wire"
)

// Regression for edalef #1247, end to end on real sandboxes: a job that gets
// salida.csv as an INPUT (produced by an earlier run) and rewrites it must get
// salida.csv back as an artifact with the NEW content. Inputs the program does
// not touch (datos.csv, data/extra.txt, the entrypoint) must not be returned.

// rewriteScript reads datos.csv and, unless a noop.flag input exists, rewrites
// salida.csv (input) and writes data/nuevo.txt inside an input subdirectory.
const rewriteScript = `import os, sys
if os.path.exists("noop.flag"):
    print("no-op")
    sys.exit(0)
datos = open("datos.csv").read().strip()
with open("salida.csv", "w") as fh:
    fh.write("a,b\n2,3\n" + datos + "\n")
with open("data/nuevo.txt", "w") as fh:
    fh.write("hola")
print("ok")
`

func rewriteFiles(noop bool) []wire.FileInput {
	files := []wire.FileInput{
		{Name: "main.py", Content: wire.Ptr(rewriteScript)},
		{Name: "salida.csv", Content: wire.Ptr("a,b\n1,1\n")},
		{Name: "datos.csv", Content: wire.Ptr("x\n")},
		{Name: "data/extra.txt", Content: wire.Ptr("sin cambios")},
	}
	if noop {
		files = append(files, wire.FileInput{Name: "noop.flag", Content: wire.Ptr("")})
	}
	return files
}

type artifactReader interface {
	ReadArtifacts(ctx context.Context, exclude map[string]bool) ([]runner.CapturedArtifact, error)
}

// runAndCapture waits for the sandbox, asserts exit 0, and returns its artifacts
// (read BEFORE Cleanup, exactly as the worker does) keyed by name.
func runAndCapture(t *testing.T, sb runner.Sandbox) (map[string]string, string, string) {
	t.Helper()
	outCh := make(chan string, 1)
	errCh := make(chan string, 1)
	go func() { b, _ := io.ReadAll(sb.Stdout()); outCh <- string(b) }()
	go func() { b, _ := io.ReadAll(sb.Stderr()); errCh <- string(b) }()
	_ = sb.Stdin().Close()

	waitCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result, err := sb.Wait(waitCtx)
	require.NoError(t, err)
	stdout, stderr := <-outCh, <-errCh
	require.NotNil(t, result.ExitCode, "exit code must be set (stderr=%q)", stderr)
	require.Equal(t, 0, *result.ExitCode, "program must exit 0 (stdout=%q stderr=%q)", stdout, stderr)

	ar, ok := sb.(artifactReader)
	require.True(t, ok, "sandbox must expose ReadArtifacts")
	// Same exclude set the worker builds for an interpreted job.
	arts, err := ar.ReadArtifacts(context.Background(), map[string]bool{".compile_ready": true})
	require.NoError(t, err)
	got := make(map[string]string, len(arts))
	for _, a := range arts {
		got[a.Name] = string(a.Data)
	}
	return got, stdout, stderr
}

func assertRewriteArtifacts(t *testing.T, got map[string]string) {
	t.Helper()
	assert.Equal(t, "a,b\n2,3\nx\n", got["salida.csv"], "rewritten input must come back with the new content")
	assert.Equal(t, "hola", got["data/nuevo.txt"], "new file inside an input subdir must be captured")
	for _, untouched := range []string{"main.py", "datos.csv", "data/extra.txt"} {
		_, present := got[untouched]
		assert.False(t, present, "untouched input %q must not be returned", untouched)
	}
	assert.Len(t, got, 2, "only salida.csv + data/nuevo.txt expected, got %v", got)
}

func dockerRewriteSpec(jobID string, noop bool) wire.JobSpec {
	spec := buildSpec(jobID, []string{"python", "main.py"}, wire.Limits{
		WallTimeMs: 20000, IdleMs: 15000, CpuMs: 10000, MemoryMb: 128, Pids: 64, OutputKb: 256,
	})
	spec.Image = zygotePythonImage
	spec.Language = "python"
	spec.Version = "3.12"
	spec.Files = rewriteFiles(noop)
	return spec
}

func TestIntegrationRewrittenInputIsReturned(t *testing.T) {
	cli := requireZygotePython(t)
	r := newTestRunner(t)

	jobID := fmt.Sprintf("test-rewrite-%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sb, err := r.Create(ctx, dockerRewriteSpec(jobID, false))
	require.NoError(t, err)
	defer func() { _ = sb.Cleanup(); assertNoLeak(t, cli, jobID) }()

	got, _, _ := runAndCapture(t, sb)
	assertRewriteArtifacts(t, got)
}

func TestIntegrationUntouchedInputNotReturned(t *testing.T) {
	cli := requireZygotePython(t)
	r := newTestRunner(t)

	jobID := fmt.Sprintf("test-untouched-%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sb, err := r.Create(ctx, dockerRewriteSpec(jobID, true))
	require.NoError(t, err)
	defer func() { _ = sb.Cleanup(); assertNoLeak(t, cli, jobID) }()

	got, stdout, _ := runAndCapture(t, sb)
	assert.True(t, strings.Contains(stdout, "no-op"))
	assert.Empty(t, got, "no input was modified, so nothing must be returned")
}

func TestZygoteIntegrationRewrittenInputIsReturned(t *testing.T) {
	cli := requireZygotePython(t)
	r := newZygoteTestRunner(t)
	defer func() { _ = r.Close(); assertNoZygotePoolLeak(t, cli) }()

	jobID := fmt.Sprintf("zyg-rewrite-%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sb := createOrSkipUnreachable(t, r, ctx, zygoteSpec(jobID, "main.py", rewriteFiles(false)))
	defer func() { _ = sb.Cleanup() }()

	got, _, _ := runAndCapture(t, sb)
	assertRewriteArtifacts(t, got)
}

func TestZygoteIntegrationUntouchedInputNotReturned(t *testing.T) {
	cli := requireZygotePython(t)
	r := newZygoteTestRunner(t)
	defer func() { _ = r.Close(); assertNoZygotePoolLeak(t, cli) }()

	jobID := fmt.Sprintf("zyg-untouched-%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sb := createOrSkipUnreachable(t, r, ctx, zygoteSpec(jobID, "main.py", rewriteFiles(true)))
	defer func() { _ = sb.Cleanup() }()

	got, stdout, _ := runAndCapture(t, sb)
	assert.True(t, strings.Contains(stdout, "no-op"))
	assert.Empty(t, got, "no input was modified, so nothing must be returned")
}
