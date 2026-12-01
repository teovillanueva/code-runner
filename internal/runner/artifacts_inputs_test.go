package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/teovillanueva/code-runner/packages/contract/gen/go/wire"
)

// Regression tests for edalef #1247: an input file the program rewrites (e.g.
// salida.csv produced by an earlier run and sent back) must be returned as an
// artifact with its NEW content; an input the program leaves alone must not.

// rewriteInputs is the job's input set: the entrypoint, a salida.csv carrying the
// previous run's output, and a datos.csv the program only reads.
func rewriteInputs() []wire.FileInput {
	return []wire.FileInput{
		{Name: "main.py", Content: wire.Ptr("open('salida.csv','w').write('a,b\\n2,3\\n')")},
		{Name: "salida.csv", Content: wire.Ptr("a,b\n1,1\n")},
		{Name: "datos.csv", Content: wire.Ptr("x\n1\n")},
		{Name: "data/sub.bin", Content: wire.Ptr("AAEC"), Encoding: wire.FileInputEncodingBase64},
	}
}

// workspaceTar builds a tar shaped like CopyFromContainer's /workspace output
// (every entry prefixed with "workspace/").
func workspaceTar(t *testing.T, files map[string]string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "workspace/", Typeflag: tar.TypeDir, Mode: 0755})
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: "workspace/" + name, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func artifactsByName(arts []CapturedArtifact) map[string]string {
	m := make(map[string]string, len(arts))
	for _, a := range arts {
		m[a.Name] = string(a.Data)
	}
	return m
}

func TestBuildFilesTarRecordsInputDigests(t *testing.T) {
	buf, digests, err := buildFilesTar(rewriteInputs())
	if err != nil {
		t.Fatalf("buildFilesTar: %v", err)
	}
	// Every entry (files AND parent dirs) is owned by the sandbox user, so the
	// program can rewrite its inputs and create files in input subdirectories.
	tr := tar.NewReader(buf)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if hdr.Uid != sandboxUID || hdr.Gid != sandboxGID {
			t.Fatalf("entry %q owned by %d:%d, want %d:%d", hdr.Name, hdr.Uid, hdr.Gid, sandboxUID, sandboxGID)
		}
	}
	for _, rel := range []string{"main.py", "salida.csv", "datos.csv", "data/sub.bin"} {
		if _, ok := digests[rel]; !ok {
			t.Fatalf("missing digest for %q: %v", rel, digests)
		}
	}
	// The digest is over the DECODED bytes, not the base64 string.
	if !digests.unchanged("data/sub.bin", []byte{0x00, 0x01, 0x02}) {
		t.Fatalf("base64 input digest must match its decoded bytes")
	}
	// digestInputs (zygote tier) must agree with the docker tier's digests.
	if got := digestInputs(rewriteInputs()); len(got) != len(digests) {
		t.Fatalf("digestInputs len = %d, want %d", len(got), len(digests))
	} else {
		for k, v := range digests {
			if got[k] != v {
				t.Fatalf("digestInputs[%q] differs from buildFilesTar digest", k)
			}
		}
	}
}

func TestDockerReadArtifactsReturnsRewrittenInput(t *testing.T) {
	_, digests, err := buildFilesTar(rewriteInputs())
	if err != nil {
		t.Fatalf("buildFilesTar: %v", err)
	}
	// Workspace after the run: salida.csv rewritten, everything else untouched,
	// plus a brand-new file and the compile marker.
	ws := workspaceTar(t, map[string]string{
		"main.py":        "open('salida.csv','w').write('a,b\\n2,3\\n')",
		"salida.csv":     "a,b\n2,3\n",
		"datos.csv":      "x\n1\n",
		"data/sub.bin":   "\x00\x01\x02",
		"nuevo.txt":      "hola",
		".compile_ready": "",
	})
	arts, err := artifactsFromWorkspaceTar(ws, map[string]bool{".compile_ready": true}, digests)
	if err != nil {
		t.Fatalf("artifactsFromWorkspaceTar: %v", err)
	}
	got := artifactsByName(arts)
	want := map[string]string{"salida.csv": "a,b\n2,3\n", "nuevo.txt": "hola"}
	if len(got) != len(want) {
		t.Fatalf("artifacts = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("artifact %q = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

func TestDockerReadArtifactsSkipsUntouchedInput(t *testing.T) {
	_, digests, err := buildFilesTar(rewriteInputs())
	if err != nil {
		t.Fatalf("buildFilesTar: %v", err)
	}
	// The program did not touch salida.csv this time.
	ws := workspaceTar(t, map[string]string{
		"main.py":      "open('salida.csv','w').write('a,b\\n2,3\\n')",
		"salida.csv":   "a,b\n1,1\n",
		"datos.csv":    "x\n1\n",
		"data/sub.bin": "\x00\x01\x02",
	})
	arts, err := artifactsFromWorkspaceTar(ws, nil, digests)
	if err != nil {
		t.Fatalf("artifactsFromWorkspaceTar: %v", err)
	}
	if len(arts) != 0 {
		t.Fatalf("untouched inputs must not be returned, got %v", artifactsByName(arts))
	}
}

func TestDockerReadArtifactsExcludeStillWins(t *testing.T) {
	// The compile-output binary is excluded by name even if its content changed
	// and even if it shares a name with an input.
	ws := workspaceTar(t, map[string]string{"app": "ELF..."})
	digests := inputDigests{}
	digests.record("app", []byte("old"))
	arts, err := artifactsFromWorkspaceTar(ws, map[string]bool{"app": true}, digests)
	if err != nil {
		t.Fatal(err)
	}
	if len(arts) != 0 {
		t.Fatalf("excluded path must never be returned, got %v", artifactsByName(arts))
	}
}

func TestZygoteReadArtifactsReturnsRewrittenInput(t *testing.T) {
	rc, agent := newTestRelay(t)
	var amu sync.Mutex

	startedBody, _ := json.Marshal(startedPayload{RealPID: 7})
	go func() { _ = writeFrame(agent, &amu, frameStarted, startedBody) }()
	dec := newFrameDecoder(rc.conn)
	if _, _, err := rc.readStarted(dec); err != nil {
		t.Fatalf("readStarted: %v", err)
	}
	rc.startReader(dec)

	go func() {
		// An agent streams every file it considers new or changed; send the
		// untouched inputs too, to prove the worker re-applies the digest rule.
		_ = writeFrame(agent, &amu, frameArtifact, artifactFramePayload("salida.csv", []byte("a,b\n2,3\n")))
		_ = writeFrame(agent, &amu, frameArtifact, artifactFramePayload("datos.csv", []byte("x\n1\n")))
		_ = writeFrame(agent, &amu, frameArtifact, artifactFramePayload("main.py", []byte("open('salida.csv','w').write('a,b\\n2,3\\n')")))
		exitCode := 0
		exitBody, _ := json.Marshal(exitPayload{ExitCode: &exitCode})
		_ = writeFrame(agent, &amu, frameExit, exitBody)
	}()

	select {
	case e := <-rc.exitCh:
		if e.err != nil {
			t.Fatalf("exit err = %v", e.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for exit")
	}

	sb := &zygoteSandbox{rc: rc, inputs: digestInputs(rewriteInputs())}
	arts, err := sb.ReadArtifacts(context.Background(), map[string]bool{".compile_ready": true})
	if err != nil {
		t.Fatalf("ReadArtifacts: %v", err)
	}
	got := artifactsByName(arts)
	if len(got) != 1 || got["salida.csv"] != "a,b\n2,3\n" {
		t.Fatalf("want only the rewritten salida.csv with new content, got %v", got)
	}
}
