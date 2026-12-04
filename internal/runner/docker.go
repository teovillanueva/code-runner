// Package runner implements the DockerSocketRunner: a fully-hardened sandbox
// runner that speaks the moby/Docker SDK over the mounted host socket.
//
// Security model:
//   - Every container is created with the FULL hardening flag set in ONE place
//     (Create), applied unconditionally (HARD-01..05 per plan 02-03).
//   - The docker socket is NEVER mounted into any sandbox container.
//   - Kill destroys the entire container tree (not just PID-1) via
//     ContainerKill + ContainerRemove(force).
//   - Cleanup is idempotent via sync.Once so no container leaks on any path.
package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/strslice"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/teovillanueva/code-runner/internal/config"
	"github.com/teovillanueva/code-runner/packages/contract/gen/go/wire"
)

// instrumentationName is the meter scope for runner-emitted sandbox metrics.
const instrumentationName = "code-runner-worker"

// sandboxCreateDuration / sandboxKillDuration resolve the create/kill latency
// HISTOGRAMS from the CURRENT global MeterProvider on each call. Resolving
// lazily (rather than caching an instrument bound to the no-op meter at package
// init) ensures a MeterProvider installed after init — otelinit.Init at boot or a
// ManualReader in tests — routes the measurements correctly. The no-op provider
// returns no-op instruments at zero cost.
//
// These are HISTOGRAMS (unit "s"), distinct from the "sandbox.create" SPAN wired
// by 08-02 in worker.go: the span context is threaded into ContainerCreate/
// Attach/Start; these histograms only record the elapsed Create/Kill wall time.
// job_id is NEVER a metric attribute (RESEARCH anti-pattern: high cardinality);
// only the low-cardinality `language` attribute is attached.
func sandboxCreateDuration() metric.Float64Histogram {
	h, _ := otel.Meter(instrumentationName).Float64Histogram(
		"code_runner.sandbox.create.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Wall time to create + start a sandbox container, in seconds."),
	)
	return h
}

func sandboxKillDuration() metric.Float64Histogram {
	h, _ := otel.Meter(instrumentationName).Float64Histogram(
		"code_runner.sandbox.kill.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Wall time to kill + remove a sandbox container, in seconds."),
	)
	return h
}

// langAttr returns the low-cardinality language attribute set used on sandbox
// latency histograms. language comes from the manifest (a bounded set), never
// from user input — safe as a metric dimension.
func langAttr(language string) metric.MeasurementOption {
	return metric.WithAttributes(attribute.String("language", language))
}

// compileRunMarker is the file path that the compile step touches after a
// successful compile to signal the compile-run bridge script that the artifact
// is ready and the run argv can be exec'd.
//
// The marker lives in /workspace (the writable anonymous volume that persists
// across the compile exec → run exec boundary in the same container).
const compileRunMarker = "/workspace/.compile_ready"

// buildCompileHoldCmd constructs the entrypoint used when spec.Compile is
// non-nil. Instead of a bare "cat", we use a POSIX sh one-liner that:
//  1. Reads stdin/writes stdout so the attach connection stays open.
//  2. Polls for the compileRunMarker file (written by Compile after exit 0).
//  3. On marker detected: removes it and exec's the run argv, replacing
//     itself as PID 1 so stdin/stdout/stderr stay wired to the run process.
//
// The loop is intentionally tight-but-bounded: each iteration sleeps 50 ms.
// A 120 s compile budget → at most 2400 iterations, negligible CPU overhead.
//
// This is language-agnostic and argv-driven — no language name is embedded.
func buildCompileHoldCmd(runArgv []string) strslice.StrSlice {
	if len(runArgv) == 0 {
		// Degenerate: no run command; fall back to a plain infinite sleep.
		return strslice.StrSlice{"sh", "-c", "sleep infinity"}
	}
	// Build a quoted representation of the run argv for use with "exec".
	// We use printf %q-style shell quoting via a simple shell-safe join:
	// each element is single-quoted and embedded single quotes are escaped.
	quoted := make([]string, len(runArgv))
	for i, arg := range runArgv {
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
	}
	runShell := strings.Join(quoted, " ")
	script := fmt.Sprintf(
		`while [ ! -f %s ]; do sleep 0.05; done; rm -f %s; exec %s`,
		compileRunMarker, compileRunMarker, runShell,
	)
	return strslice.StrSlice{"sh", "-c", script}
}

// Compile-time assertions: DockerSocketRunner must implement Runner;
// dockerSandbox must implement Sandbox.
var _ Runner = (*DockerSocketRunner)(nil)
var _ Sandbox = (*dockerSandbox)(nil)

// sandboxUser is the non-root user run inside every sandbox.
// UID 65534 is "nobody" on most Linux distros (traditional "nobody" UID).
const sandboxUser = "65534:65534"

// sandboxUID / sandboxGID are sandboxUser's numeric ids. Materialized input files
// and their parent directories are owned by them, so the program can rewrite or
// delete its own inputs (e.g. overwrite a salida.csv it received from an earlier
// run) and create files inside input subdirectories. Root-owned 0644 inputs in
// the sticky 1777 /workspace were read-only to the sandbox user.
const (
	sandboxUID = 65534
	sandboxGID = 65534
)

// sandboxWorkDir is the working directory inside the container where files
// are copied before the entrypoint runs.
const sandboxWorkDir = "/workspace"

// defaultTmpfsSize is the size cap for the /tmp tmpfs mount in megabytes when
// not derived from the job limits.
const defaultTmpfsSizeMb = 64

// DockerSocketRunner implements Runner over the moby Docker SDK. It creates
// fully-hardened containers, attaches stdin/stdout/stderr, and returns a
// dockerSandbox that delegates clock management and teardown to internal/session.
type DockerSocketRunner struct {
	cli            *client.Client
	cfg            config.Config
	seccompProfile string // inline JSON content of the seccomp profile (not a path)
}

// NewDockerSocketRunner creates a DockerSocketRunner. It connects to the Docker
// daemon using the environment settings (DOCKER_HOST), optionally overriding
// with cfg.DockerHost. cfg.SandboxRuntime is used as the OCI runtime for
// container creation (e.g. "runsc" for gVisor); empty string uses daemon default.
//
// seccompProfilePath must be the path to profiles/seccomp/runner.json readable
// by the worker process. The file is read at construction time and its JSON
// content is embedded inline in SecurityOpt at container creation time. This
// is the correct behaviour for the moby SDK: the Docker daemon (which may run
// inside a VM on macOS/Docker Desktop) cannot access host filesystem paths, so
// the JSON must be sent inline rather than as a path. The Docker CLI does the
// same: it reads the file and embeds the JSON before sending to the daemon.
//
// Passing an empty string disables the seccomp override (daemon default applies).
func NewDockerSocketRunner(cfg config.Config, seccompProfilePath string) (*DockerSocketRunner, error) {
	opts := []client.Opt{
		client.FromEnv,
		client.WithAPIVersionNegotiation(),
	}
	if cfg.DockerHost != "" {
		opts = append(opts, client.WithHost(cfg.DockerHost))
	}
	cli, err := client.NewClientWithOpts(opts...)
	if err != nil {
		return nil, fmt.Errorf("docker: create client: %w", err)
	}

	// Read the seccomp profile JSON inline. The moby SDK sends SecurityOpt values
	// verbatim to the daemon; the daemon expects the raw JSON, not a path.
	// (Contrast with the Docker CLI which also reads the file before sending.)
	var seccompJSON string
	if seccompProfilePath != "" {
		data, readErr := os.ReadFile(seccompProfilePath)
		if readErr != nil {
			return nil, fmt.Errorf("docker: read seccomp profile %q: %w", seccompProfilePath, readErr)
		}
		seccompJSON = string(data)
	}

	return &DockerSocketRunner{
		cli:            cli,
		cfg:            cfg,
		seccompProfile: seccompJSON,
	}, nil
}

// Create allocates a fully-hardened sandbox from the resolved spec and returns
// a dockerSandbox ready for pipe attachment. The container is created and
// started; stdin/stdout/stderr are attached and demuxed via stdcopy.StdCopy.
//
// Tracing (08-02): the caller (worker.runJobFromSpec) starts a "sandbox.create"
// span and passes its context here, so ContainerCreate/ContainerAttach/
// ContainerStart all execute WITHIN that span — no span is started in this
// function. (08-04 adds the create/kill latency histogram .Record calls inside
// this same function; the two changes are disjoint — span context-threading
// here, histogram there.)
//
// All hardening flags are set unconditionally in one place here (HARD-01..05):
//   - NetworkMode="none"                           (HARD-01, T-02-09)
//   - ReadonlyRootfs=true + tmpfs /tmp             (HARD-02)
//   - Memory==MemorySwap (no swap)                 (HARD-03, T-02-10)
//   - PidsLimit, NanoCPUs, core ulimit 0           (HARD-04, T-02-10)
//   - CapDrop=ALL, no-new-privileges, seccomp      (HARD-05, T-02-08)
//   - non-root user, no docker socket in mounts    (T-02-12)
func (r *DockerSocketRunner) Create(ctx context.Context, spec wire.JobSpec) (Sandbox, error) {
	// ── Create-latency histogram (08-04) ──────────────────────────────────────
	// Record the wall time of the whole create path (ContainerCreate → copy →
	// attach → start) regardless of which return path is taken. This is a
	// HISTOGRAM, disjoint from the 08-02 sandbox.create SPAN (whose ctx is
	// threaded in above) — span context-threading there, latency record here.
	createStart := time.Now()
	defer func() {
		sandboxCreateDuration().Record(ctx,
			time.Since(createStart).Seconds(), langAttr(spec.Language))
	}()

	// ── Derive limits ────────────────────────────────────────────────────────
	memBytes := int64(spec.Limits.MemoryMb) * 1024 * 1024
	if memBytes <= 0 {
		memBytes = 128 * 1024 * 1024 // 128 MiB default
	}

	// NanoCPUs: sets the Linux CPU quota for the container. We cap at 1 CPU;
	// the session CPU clock enforces the cumulative CpuMs budget independently.
	// 1 NanoCPU unit = 1e-9 CPU; 1 full CPU = 1_000_000_000 NanoCPUs.
	nanoCPUs := int64(1_000_000_000) // 1 CPU

	pidsLimit := int64(spec.Limits.Pids)
	if pidsLimit <= 0 {
		pidsLimit = 64 // sane default
	}

	tmpfsSizeMb := defaultTmpfsSizeMb
	if spec.Limits.OutputKb > 0 {
		// Give /tmp a bit more headroom than output cap; still bounded.
		tmpfsSizeMb = (spec.Limits.OutputKb/1024 + 1) * 2
		if tmpfsSizeMb < defaultTmpfsSizeMb {
			tmpfsSizeMb = defaultTmpfsSizeMb
		}
	}
	tmpfsOpts := fmt.Sprintf("rw,noexec,nosuid,size=%dm", tmpfsSizeMb)

	// ── Seccomp security options (HARD-05) ──────────────────────────────────
	// r.seccompProfile holds the raw JSON content (read at construction time).
	// The moby SDK expects the JSON inline, not a filesystem path, because the
	// Docker daemon may run in a VM (Docker Desktop / macOS) and cannot access
	// the host's filesystem paths directly.
	securityOpts := []string{"no-new-privileges"}
	if r.seccompProfile != "" {
		securityOpts = append(securityOpts, "seccomp="+r.seccompProfile)
	}

	// ── Container config ────────────────────────────────────────────────────
	// When spec.Compile is non-nil, start the container with a compile-run
	// bridge script (buildCompileHoldCmd) rather than the run argv directly.
	// The bridge polls for /workspace/.compile_ready; once the Compile exec
	// writes that marker, the bridge exec's spec.Run — replacing itself as PID 1
	// so stdin/stdout/stderr stay wired to the compiled binary throughout the
	// session. When spec.Compile is nil the container starts with spec.Run
	// directly (byte-for-byte unchanged Python/R/SQLite path).
	containerCmd := strslice.StrSlice(spec.Run)
	if spec.Compile != nil {
		containerCmd = buildCompileHoldCmd(spec.Run)
	}

	containerCfg := &container.Config{
		Image:        spec.Image,
		Cmd:          containerCmd,
		WorkingDir:   sandboxWorkDir,
		User:         sandboxUser,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		OpenStdin:    true,
		StdinOnce:    true, // Close stdin when the single attached client disconnects.
		// Without StdinOnce=true, the container's stdin pipe stays open after the
		// attach connection closes (OpenStdin=true + StdinOnce=false is the Docker
		// default: stdin remains open for re-attachment). With StdinOnce=true, Docker
		// Engine closes the container's stdin pipe (delivering EOF) when our attach
		// session ends — which is the correct behaviour for single-session interactive
		// runs where stdin_close → EOF → clean exit is the expected code path.
		Labels: map[string]string{
			"code-runner.jobId": spec.JobId,
		},
	}

	// ── Host config (full hardening in one place) ─────────────────────────
	hostCfg := &container.HostConfig{
		// HARD-01: no network access — no SSRF, no Redis/soketi/metadata reach
		NetworkMode: "none",

		// HARD-02: read-only root + size-capped tmpfs scratch space.
		//
		// /tmp  — scratch space for Python/other runtimes (byte-code cache etc.)
		//         Declared in HostConfig.Tmpfs (legacy map form) with noexec.
		//
		// /workspace — anonymous Docker volume that is writable even with
		//         ReadonlyRootfs=true. We use mount.TypeVolume (not tmpfs) for
		//         /workspace because Docker's CopyToContainer respects volume
		//         contents across ContainerCreate → ContainerStart. If /workspace
		//         were a tmpfs, Docker would overwrite it with an empty tmpfs on
		//         container start, discarding any files we copied before start.
		//         With a volume, files copied via CopyToContainer before start are
		//         visible to the running process (preserving the start-handshake
		//         contract: files in place before the process reads them).
		//
		//         The anonymous volume is removed on Cleanup/Kill via
		//         RemoveOptions{RemoveVolumes:true} so no host-disk residue
		//         survives the job. HARD-02 is preserved: ReadonlyRootfs remains
		//         true; only /tmp (tmpfs) and /workspace (volume) are writable.
		ReadonlyRootfs: true,
		Tmpfs: map[string]string{
			"/tmp": tmpfsOpts,
		},
		Mounts: []mount.Mount{
			{
				Type:   mount.TypeVolume,
				Target: sandboxWorkDir,
				// Empty Source → Docker creates an anonymous volume scoped to
				// this container. It is auto-removed when the container is removed
				// with RemoveVolumes=true (see Kill and Cleanup below).
				VolumeOptions: &mount.VolumeOptions{
					Labels: map[string]string{
						"code-runner.jobId": spec.JobId,
					},
				},
			},
		},

		// HARD-03: memory cap with swap disabled (Memory == MemorySwap)
		// HARD-04: CPU quota + pids limit
		Resources: container.Resources{
			Memory:     memBytes,
			MemorySwap: memBytes, // equal → no swap (Pitfall 5, HARD-03)
			NanoCPUs:   nanoCPUs,
			PidsLimit:  &pidsLimit,
			// No core dumps: a crashing C/C++ program (SIGSEGV, SIGABRT) must
			// not write a core file into /workspace, where artifact capture
			// would pick it up and it would eat the workspace volume.
			Ulimits: []*container.Ulimit{{Name: "core", Soft: 0, Hard: 0}},
		},

		// HARD-05: drop all capabilities, restrict syscalls
		CapDrop:     strslice.StrSlice{"ALL"},
		SecurityOpt: securityOpts,
	}

	// Optional runtime override (e.g. "runsc" for gVisor) — one-line swap.
	if r.cfg.SandboxRuntime != "" {
		hostCfg.Runtime = r.cfg.SandboxRuntime
	}

	// ── Create container ────────────────────────────────────────────────────
	resp, err := r.cli.ContainerCreate(ctx, containerCfg, hostCfg, nil, nil, "")
	if err != nil {
		return nil, fmt.Errorf("docker: ContainerCreate: %w", err)
	}
	containerID := resp.ID

	// ── Copy source files into workspace before starting ────────────────────
	// CopyToContainer works before ContainerStart because /workspace is an
	// anonymous Docker volume (TypeVolume). Unlike tmpfs, volume contents
	// survive the container create→start transition and are visible to the
	// running process.
	inputs := inputDigests{}
	if len(spec.Files) > 0 {
		var err error
		if inputs, err = r.copyFilesToContainer(ctx, containerID, spec.Files); err != nil {
			// Clean up: remove container AND its anonymous volume.
			_ = r.cli.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: true, RemoveVolumes: true})
			return nil, fmt.Errorf("docker: copy files: %w", err)
		}
	}

	// ── Attach stdin/stdout/stderr ───────────────────────────────────────────
	// ContainerAttach returns a hijacked connection. We demux the multiplexed
	// stdout/stderr stream via stdcopy.StdCopy into two io.Pipe pairs so
	// callers receive clean per-stream bytes (RUN-03).
	attachResp, err := r.cli.ContainerAttach(ctx, containerID, container.AttachOptions{
		Stream: true,
		Stdin:  true,
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		_ = r.cli.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return nil, fmt.Errorf("docker: ContainerAttach: %w", err)
	}

	// Create io.Pipe pairs for demuxed stdout and stderr.
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()

	// Start the demux goroutine. It calls stdcopy.StdCopy which blocks until
	// the attach connection is closed (i.e. container exits).
	go func() {
		_, copyErr := stdcopy.StdCopy(stdoutW, stderrW, attachResp.Reader)
		// Close pipes with the copy error (nil on clean EOF) so readers receive EOF.
		stdoutW.CloseWithError(copyErr) //nolint:errcheck
		stderrW.CloseWithError(copyErr) //nolint:errcheck
	}()

	// ── Start container ──────────────────────────────────────────────────────
	if err := r.cli.ContainerStart(ctx, containerID, container.StartOptions{}); err != nil {
		attachResp.Close()
		_ = r.cli.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		return nil, fmt.Errorf("docker: ContainerStart: %w", err)
	}

	// ── Stdin pipe ───────────────────────────────────────────────────────────
	// Create an internal io.Pipe for stdin. Writes go to the pipe writer (stdinW);
	// a goroutine copies from the pipe reader to attachResp.Conn (the actual Docker
	// attach connection). When stdinW.Close() is called (to signal EOF), the copy
	// goroutine sees io.EOF from the pipe reader. It then waits stdinEOFFlushDelay
	// to let the container process produce its final stdout, then closes the attach
	// connection.
	//
	// This indirection is required on macOS Docker Desktop where closing the attach
	// connection immediately closes both read and write directions (the Unix socket
	// proxy does not support TCP half-close). By delaying the connection close, we
	// ensure stdcopy.StdCopy has time to forward the process's last output bytes.
	stdinR, stdinW := io.Pipe()
	go func() {
		io.Copy(attachResp.Conn, stdinR) //nolint:errcheck
		stdinR.Close()                   //nolint:errcheck
		// Flush window: give the container process time to write its final output
		// before we close the read direction of the attach connection.
		time.Sleep(stdinEOFFlushDelay)
		attachResp.Conn.Close() //nolint:errcheck
	}()

	sb := &dockerSandbox{
		cli:         r.cli,
		containerID: containerID,
		attachResp:  attachResp,
		stdinW:      stdinW,
		stdoutR:     stdoutR,
		stderrR:     stderrR,
		spec:        spec,
		startTime:   time.Now(),
		cpuReader:   newContainerCPUReader(r.cli, containerID),
		inputs:      inputs,
	}
	return sb, nil
}

// copyFilesToContainer writes spec.Files into the container's workspace via a
// tar archive uploaded with CopyToContainer. It returns the sha256 of every
// materialized input so ReadArtifacts can return inputs the program rewrote.
func (r *DockerSocketRunner) copyFilesToContainer(ctx context.Context, containerID string, files []wire.FileInput) (inputDigests, error) {
	buf, digests, err := buildFilesTar(files)
	if err != nil {
		return nil, err
	}
	if err := r.cli.CopyToContainer(ctx, containerID, sandboxWorkDir, buf, container.CopyToContainerOptions{}); err != nil {
		return nil, err
	}
	return digests, nil
}

// buildFilesTar builds the tar archive uploaded to the container's workspace.
// Each file's wire name is sanitized (subdirs preserved, traversal/absolute
// rejected) and its content decoded per the encoding (utf8 verbatim | base64).
// Parent directories get explicit tar.TypeDir entries (written once, before the
// files under them) so the materialized layout is deterministic regardless of
// the daemon's Untar parent-creation behavior. Pure (no Docker) so it is
// unit-testable on any platform. Alongside the tar it returns the sha256 of each
// materialized file, keyed by its sanitized relative path.
func buildFilesTar(files []wire.FileInput) (*bytes.Buffer, inputDigests, error) {
	var buf bytes.Buffer
	digests := make(inputDigests, len(files))
	tw := tar.NewWriter(&buf)

	seenDirs := map[string]bool{}
	emitDirs := func(rel string) error {
		dir := path.Dir(rel)
		if dir == "." || dir == "/" || dir == "" {
			return nil
		}
		// Build cumulative segments: a/b/c -> a, a/b, a/b/c.
		segs := strings.Split(dir, "/")
		cur := ""
		for _, s := range segs {
			if cur == "" {
				cur = s
			} else {
				cur += "/" + s
			}
			if seenDirs[cur] {
				continue
			}
			seenDirs[cur] = true
			if err := tw.WriteHeader(&tar.Header{
				Name:     cur + "/",
				Mode:     0755,
				Typeflag: tar.TypeDir,
				Uid:      sandboxUID,
				Gid:      sandboxGID,
			}); err != nil {
				return err
			}
		}
		return nil
	}

	for _, f := range files {
		// Sanitize the path in the worker regardless of API validation: the
		// threat model is host-escape-only and the worker never trusts the path.
		rel, err := SanitizeWorkspacePath(f.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("docker: copy files: %w", err)
		}
		content, err := decodeFileContent(f)
		if err != nil {
			return nil, nil, fmt.Errorf("docker: copy files: %w", err)
		}
		if err := emitDirs(rel); err != nil {
			return nil, nil, err
		}
		hdr := &tar.Header{
			Name: rel, // full sanitized relative path, subdirs preserved
			Mode: 0644,
			Size: int64(len(content)),
			// Owned by the sandbox user so the program can rewrite its inputs.
			Uid: sandboxUID,
			Gid: sandboxGID,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, nil, err
		}
		if _, err := tw.Write(content); err != nil {
			return nil, nil, err
		}
		digests.record(rel, content)
	}
	if err := tw.Close(); err != nil {
		return nil, nil, err
	}
	return &buf, digests, nil
}

// ── dockerSandbox ─────────────────────────────────────────────────────────────

// stdinEOFFlushDelay is the time to wait after stdin is closed before closing
// the attach connection. This gives the container process time to produce its
// final output after receiving EOF on stdin.
//
// On macOS Docker Desktop (Unix socket proxy), closing the attach connection
// also closes the read direction, discarding any stdout the process emits after
// reading EOF. A 500ms delay ensures that stdout (e.g. a Python print() after
// stdin.read()) is forwarded through stdcopy.StdCopy before the connection tears
// down. 500ms is generous: Python's print() + flush is nearly instant.
const stdinEOFFlushDelay = 500 * time.Millisecond

// dockerSandbox is the live handle to a single running container sandbox.
// It implements the Sandbox interface.
type dockerSandbox struct {
	cli         *client.Client
	containerID string
	attachResp  types.HijackedResponse
	stdinW      *io.PipeWriter // write end of the stdin pipe (pump goroutine reads it)
	stdoutR     *io.PipeReader
	stderrR     *io.PipeReader
	spec        wire.JobSpec
	startTime   time.Time
	cpuReader   CPUUsageFunc
	// inputs holds the sha256 of each file materialized into /workspace, so
	// ReadArtifacts excludes only inputs the program left unchanged.
	inputs inputDigests

	cleanupOnce sync.Once
}

// Stdin returns the write end of the container's stdin pipe. Writing here
// routes bytes to the container's stdin via the hijacked attach connection.
//
// The returned WriteCloser is always the same *io.PipeWriter that was created
// once in Create() alongside the pump goroutine. Callers must not call Stdin()
// more than once for write purposes; closeStdin() in the worker uses sync.Once
// to guarantee exactly one Close() call.
func (s *dockerSandbox) Stdin() io.WriteCloser {
	return s.stdinW
}

// Stdout returns the demuxed stdout reader. Bytes here are plain stdout from
// the container (Docker's stdcopy framing stripped by the demux goroutine).
func (s *dockerSandbox) Stdout() io.Reader {
	return s.stdoutR
}

// Stderr returns the demuxed stderr reader.
func (s *dockerSandbox) Stderr() io.Reader {
	return s.stderrR
}

// Wait blocks until the container exits or the context is cancelled, and
// returns the exit Result. It only handles the NORMAL-EXIT path (ContainerWait).
//
// The three clocks (wall, idle, CPU) are orchestrated by the session supervisor
// (internal/session.Run), which is called by the worker layer. That supervisor
// calls Kill/Cleanup on clock expiry, which terminates the container and causes
// this ContainerWait to unblock. The session supervisor then assembles the
// final Result from whichever clock fired.
//
// When the container exits normally before any clock fires, this Wait returns
// the ExitCode/Signal info so the session supervisor can produce a Result with
// the correct exit code and no timeout flags.
func (s *dockerSandbox) Wait(ctx context.Context) (Result, error) {
	statusCh, errCh := s.cli.ContainerWait(ctx, s.containerID, container.WaitConditionNotRunning)

	select {
	case waitResp := <-statusCh:
		exitCode := int(waitResp.StatusCode)
		result := Result{
			ExitCode:   &exitCode,
			DurationMs: int(time.Since(s.startTime).Milliseconds()),
		}
		return result, nil
	case err := <-errCh:
		if err != nil {
			// Context cancelled (Kill/Cleanup fired) or network error.
			// The session supervisor handles context-cancel termination; we
			// return a zero result here and the supervisor fills in the reason.
			if ctx.Err() != nil {
				return Result{DurationMs: int(time.Since(s.startTime).Milliseconds())}, nil
			}
			return Result{}, fmt.Errorf("docker: ContainerWait: %w", err)
		}
		return Result{DurationMs: int(time.Since(s.startTime).Milliseconds())}, nil
	case <-ctx.Done():
		return Result{DurationMs: int(time.Since(s.startTime).Milliseconds())}, nil
	}
}

// Kill destroys the ENTIRE container process tree: ContainerKill (SIGKILL)
// followed by ContainerRemove(force). Never kills a bare PID (RUN-04).
// Errors from ContainerKill are tolerated (container may already be stopped);
// errors from ContainerRemove are returned.
// RemoveVolumes=true removes the anonymous /workspace volume so no host-disk
// residue survives the job.
func (s *dockerSandbox) Kill(ctx context.Context) error {
	// ── Kill-latency histogram (08-04) ────────────────────────────────────────
	// Record the wall time of the tree-kill (ContainerKill + ContainerRemove)
	// regardless of error. Low-cardinality language attribute only; no job_id.
	killStart := time.Now()
	defer func() {
		sandboxKillDuration().Record(ctx,
			time.Since(killStart).Seconds(), langAttr(s.spec.Language))
	}()

	// ContainerKill sends SIGKILL; ignore not-found errors (already killed).
	_ = s.cli.ContainerKill(ctx, s.containerID, "KILL")
	return s.cli.ContainerRemove(ctx, s.containerID, container.RemoveOptions{
		Force:         true,
		RemoveVolumes: true,
	})
}

// Cleanup releases all resources exactly once (idempotent via sync.Once).
// It closes the hijacked connection, the demuxed pipe readers, and
// force-removes the container. Not-found errors are silently ignored since
// Kill may have already removed it (LIFE-01/02, T-02-13).
func (s *dockerSandbox) Cleanup() error {
	var cleanupErr error
	s.cleanupOnce.Do(func() {
		// Close the stdin pipe writer to unblock the pump goroutine.
		// The pump goroutine will then close the attach connection after the
		// flush delay. If the connection is already closed (e.g. by Kill), the
		// pump goroutine's Close() call is a no-op.
		if s.stdinW != nil {
			_ = s.stdinW.Close()
		}

		// Close the hijacked attach connection immediately as well (the pump
		// goroutine may have already closed it; Close is idempotent on net.Conn).
		s.attachResp.Close()

		// Close pipe readers — unblocks any goroutines reading Stdout/Stderr.
		_ = s.stdoutR.Close()
		_ = s.stderrR.Close()

		// Force-remove container (and its anonymous /workspace volume).
		// RemoveVolumes=true removes the anonymous volume so no host-disk
		// residue survives the job. Ignore not-found: Kill may have removed it.
		removeErr := s.cli.ContainerRemove(context.Background(), s.containerID,
			container.RemoveOptions{Force: true, RemoveVolumes: true})
		if removeErr != nil && !isNotFound(removeErr) {
			cleanupErr = fmt.Errorf("docker: Cleanup ContainerRemove: %w", removeErr)
		}
	})
	return cleanupErr
}

// CPUReader returns the CPUUsageFunc for this sandbox. It is intended for the
// worker layer to pass to session.Run:
//
//	result, err := session.Run(ctx, sandbox, spec.Limits, sandbox.CPUReader())
//
// This accessor allows the worker to use the concrete *dockerSandbox without
// the session package needing to know about the Docker SDK.
func (s *dockerSandbox) CPUReader() CPUUsageFunc {
	return s.cpuReader
}

// Limits returns the job limits stored in the sandbox for use by the worker
// when calling session.Run.
func (s *dockerSandbox) Limits() wire.Limits {
	return s.spec.Limits
}

// CapturedArtifact is one regular file read out of the sandbox /workspace
// directory by ReadArtifacts, before the container (and its anonymous volume)
// is force-removed. It carries the raw bytes; the worker is responsible for
// uploading them to the ArtifactStore and discarding them afterwards.
type CapturedArtifact struct {
	// Name is the captured file's path relative to the workspace root
	// (e.g. "plot.png" or "out/plot.png").
	Name string
	// MimeType is the best-effort detected MIME type, derived from the file
	// extension; "application/octet-stream" when unknown.
	MimeType string
	// Data is the raw file content.
	Data []byte
}

// ReadArtifacts reads new or modified regular files from the sandbox
// /workspace directory via CopyFromContainer (the mirror of
// copyFilesToContainer's CopyToContainer + tar write). It MUST be called BEFORE
// Cleanup()/Kill(), which force-remove the /workspace anonymous volume
// (RemoveVolumes=true) — reading after races a gone volume (D-07).
//
// The exclude map keys are full sanitized relative paths (or basenames) that
// must NEVER be returned: the worker passes ".compile_ready" + the
// compile-output binary path (D-05/R4). The compile marker is also excluded
// defensively even when the caller omits it.
//
// Job inputs are NOT in exclude: the sandbox recorded each input's sha256 when
// it materialized the files, and an input is skipped only when its bytes are
// unchanged. An input the program rewrote (e.g. salida.csv from a previous run)
// is returned with its new content.
//
// Nested files ARE captured: an artifact's Name is its relative path under the
// workspace (e.g. "out/plot.png"), and exclusion compares on that same form.
func (s *dockerSandbox) ReadArtifacts(ctx context.Context, exclude map[string]bool) ([]CapturedArtifact, error) {
	rc, _, err := s.cli.CopyFromContainer(ctx, s.containerID, sandboxWorkDir)
	if err != nil {
		return nil, fmt.Errorf("docker: CopyFromContainer %s: %w", sandboxWorkDir, err)
	}
	defer rc.Close() //nolint:errcheck
	return artifactsFromWorkspaceTar(rc, exclude, s.inputs)
}

// artifactsFromWorkspaceTar walks the tar stream CopyFromContainer returns for
// /workspace and keeps every regular file that skipArtifact does not drop. Pure
// (no Docker) so the capture filter is unit-testable on any platform.
func artifactsFromWorkspaceTar(r io.Reader, exclude map[string]bool, inputs inputDigests) ([]CapturedArtifact, error) {
	var artifacts []CapturedArtifact
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return artifacts, fmt.Errorf("docker: ReadArtifacts tar.Next: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		// CopyFromContainer prefixes every entry with the source directory's
		// basename (e.g. "workspace/plot.png", "workspace/out/x.png"). Strip that
		// leading component to recover the relative path under the workspace,
		// matching the exclude-set key form and the input file names.
		rel := stripWorkspacePrefix(hdr.Name)
		if rel == "" || rel == "." {
			continue
		}
		// Cheap name-only rejection first, so excluded files are never read.
		if skipArtifact(rel, nil, exclude, nil) {
			continue
		}

		data, readErr := io.ReadAll(tr)
		if readErr != nil {
			return artifacts, fmt.Errorf("docker: ReadArtifacts read %q: %w", rel, readErr)
		}
		if inputs.unchanged(rel, data) {
			continue
		}

		mimeType := mime.TypeByExtension(path.Ext(rel))
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		artifacts = append(artifacts, CapturedArtifact{
			Name:     rel,
			MimeType: mimeType,
			Data:     data,
		})
	}
	return artifacts, nil
}

// stripWorkspacePrefix removes the leading "<workspace-basename>/" component
// that Docker's CopyFromContainer prepends to every tar entry, returning the
// path relative to the workspace root. Entries are forward-slash (tar/wire).
func stripWorkspacePrefix(name string) string {
	wsBase := path.Base(sandboxWorkDir) // "workspace"
	name = strings.TrimPrefix(name, "./")
	if name == wsBase || name == wsBase+"/" {
		return ""
	}
	if rest := strings.TrimPrefix(name, wsBase+"/"); rest != name {
		return path.Clean(rest)
	}
	return path.Clean(name)
}

// Compile executes argv as an exec inside the already-running hardened
// container. It inherits all sandbox hardening (network=none, cap-drop ALL,
// non-root user, read-only rootfs, writable /workspace) because it runs
// inside the same container — no new HostConfig grants are added.
//
// stdout from the compile command is discarded (compilers write diagnostics
// to stderr). stderr bytes are forwarded to the stderr callback so the worker
// can publish compiler diagnostics to the client.
//
// The produced artifact (e.g. /workspace/prog or /tmp/prog) remains in the
// container filesystem for the subsequent run step.
//
// argv comes only from the manifest compile field; no language-name branching
// occurs here or in the callers.
func (s *dockerSandbox) Compile(ctx context.Context, argv []string, onOutput func([]byte)) (CompileResult, error) {
	start := time.Now()

	// Create the exec configuration. Use sandboxUser (non-root) and
	// sandboxWorkDir to match the container's own process model exactly.
	execCreate, err := s.cli.ContainerExecCreate(ctx, s.containerID, container.ExecOptions{
		User:         sandboxUser,
		WorkingDir:   sandboxWorkDir,
		Cmd:          argv,
		AttachStdout: true,
		AttachStderr: true,
		AttachStdin:  false,
	})
	if err != nil {
		return CompileResult{}, fmt.Errorf("docker: Compile ExecCreate: %w", err)
	}

	// Attach to the exec so we can read its output.
	execResp, err := s.cli.ContainerExecAttach(ctx, execCreate.ID, container.ExecAttachOptions{})
	if err != nil {
		return CompileResult{}, fmt.Errorf("docker: Compile ExecAttach: %w", err)
	}
	defer execResp.Close()

	// The hijacked attach connection is not tied to ctx once established, so a
	// cancelled ctx (wall-time deadline, kill) would leave StdCopy blocked until
	// the compiler exits on its own. Closing the connection unblocks it; the
	// compiler process is killed with the container by the caller's teardown.
	stopOnCancel := context.AfterFunc(ctx, func() { execResp.Close() })
	defer stopOnCancel()

	// Demux the exec output stream. We capture stdout AND stderr (so the
	// persisted RunResult.compile mirrors Piston's compile.stdout/stderr), plus
	// an interleaved `output` buffer. stdcopy.StdCopy reads frames sequentially
	// on this goroutine, so each frame is forwarded to onOutput live AND appended
	// to the interleaved buffer in true emission order — a real-time build log.
	var stdoutBuf, stderrBuf, outputBuf bytes.Buffer
	tap := func(dst *bytes.Buffer) io.Writer {
		return writerFunc(func(b []byte) (int, error) {
			dst.Write(b)       //nolint:errcheck // bytes.Buffer.Write never errors
			outputBuf.Write(b) //nolint:errcheck
			if onOutput != nil && len(b) > 0 {
				// Copy: stdcopy reuses its frame buffer across reads.
				cp := make([]byte, len(b))
				copy(cp, b)
				onOutput(cp)
			}
			return len(b), nil
		})
	}
	_, copyErr := stdcopy.StdCopy(tap(&stdoutBuf), tap(&stderrBuf), execResp.Reader)

	captured := CompileResult{
		DurationMs: int(time.Since(start).Milliseconds()),
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		Output:     outputBuf.String(),
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		// Stopped from outside: the exec is still running, so there is no exit
		// code to inspect. Return what was captured so far.
		return captured, fmt.Errorf("docker: Compile stopped: %w", ctxErr)
	}
	if copyErr != nil && copyErr != io.EOF {
		return captured, fmt.Errorf("docker: Compile demux: %w", copyErr)
	}

	// Inspect the exec to retrieve the exit code.
	inspCtx, inspCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer inspCancel()

	insp, err := s.cli.ContainerExecInspect(inspCtx, execCreate.ID)
	if err != nil {
		return captured, fmt.Errorf("docker: Compile ExecInspect: %w", err)
	}

	result := captured
	result.ExitCode = insp.ExitCode
	result.DurationMs = int(time.Since(start).Milliseconds())

	// On exit 0: write the compile-run marker so the bridge script (started
	// by buildCompileHoldCmd in Create) detects success and exec's spec.Run.
	// On non-zero: do NOT write the marker — the bridge continues polling and
	// the worker's compile-gate will tear down the job before run executes.
	if insp.ExitCode == 0 {
		markerCtx, markerCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer markerCancel()
		markerExec, markerErr := s.cli.ContainerExecCreate(markerCtx, s.containerID, container.ExecOptions{
			User:         sandboxUser,
			WorkingDir:   sandboxWorkDir,
			Cmd:          []string{"sh", "-c", "touch " + compileRunMarker},
			AttachStdout: false,
			AttachStderr: false,
			AttachStdin:  false,
		})
		if markerErr == nil {
			_ = s.cli.ContainerExecStart(markerCtx, markerExec.ID, container.ExecStartOptions{})
			// Brief pause to give the shell script time to detect the marker and
			// exec the run command. The bridge polls every 50 ms; 200 ms is four
			// iterations — enough on a loaded host without meaningfully delaying
			// the session start.
			time.Sleep(200 * time.Millisecond)
		}
	}

	return result, nil
}

// writerFunc adapts a plain function to io.Writer so stdcopy.StdCopy can tap
// each demuxed frame (for live forwarding + interleaved capture).
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// isNotFound reports whether err is a Docker "not found" error (container
// already removed). Uses the containerd errdefs package exposed by the moby
// client errors.go.
func isNotFound(err error) bool {
	return client.IsErrNotFound(err)
}
