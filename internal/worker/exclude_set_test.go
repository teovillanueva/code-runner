package worker

import (
	"testing"

	"github.com/teovillanueva/code-runner/packages/contract/gen/go/wire"
)

// TestBuildArtifactExcludeSet_InputsNotExcludedByName is a pure unit test (no
// Redis). Inputs must NOT be in the exclude set: the sandbox filters them by
// content (sha256 recorded at materialization), so an input the program rewrote
// is returned with its new content (edalef #1247). Only the compile marker and
// the compile-output binary are excluded unconditionally.
func TestBuildArtifactExcludeSet_InputsNotExcludedByName(t *testing.T) {
	t.Parallel()
	spec := wire.JobSpec{
		Files: []wire.FileInput{
			{Name: "main.py", Content: wire.Ptr("x")},
			{Name: "salida.csv", Content: wire.Ptr("a,b")},
			{Name: "data/in.csv", Content: wire.Ptr("a,b")},
		},
	}
	got := buildArtifactExcludeSet(spec)
	if !got[".compile_ready"] {
		t.Fatalf("compile marker must be excluded, set=%v", got)
	}
	for _, k := range []string{"main.py", "salida.csv", "data/in.csv", "in.csv"} {
		if got[k] {
			t.Fatalf("input %q must not be excluded by name, set=%v", k, got)
		}
	}
}

func TestBuildArtifactExcludeSet_CompileBinary(t *testing.T) {
	t.Parallel()
	compile := wire.JobSpecCompile([]string{"gcc", "-o", "app", "main.c"})
	spec := wire.JobSpec{
		Compile: &compile,
		Run:     []string{"/workspace/app"},
		Files:   []wire.FileInput{{Name: "main.c", Content: wire.Ptr("int main(){}")}},
	}
	got := buildArtifactExcludeSet(spec)
	if !got["app"] {
		t.Fatalf("compile-output binary must be excluded, set=%v", got)
	}
	if got["main.c"] {
		t.Fatalf("input must be filtered by content in the sandbox, not by name, set=%v", got)
	}
}
