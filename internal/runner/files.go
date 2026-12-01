package runner

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"path"
	"strings"

	"github.com/teovillanueva/code-runner/packages/contract/gen/go/wire"
)

// decodeFileContent returns the raw bytes of a FileInput, interpreting
// f.Content according to f.Encoding.
//
//   - "" (absent) or "utf8" → the content string is taken verbatim as bytes
//     (back-compat: every existing text caller is unaffected).
//   - "base64"               → the content string is base64-decoded; a clear
//     error is returned on malformed input.
//
// The worker never trusts the API's validation, so this is the single decode
// path used by both the DockerSocketRunner and the ZygoteRunner relay.
func decodeFileContent(f wire.FileInput) ([]byte, error) {
	// content is now *string (a FileInput carries EXACTLY ONE of content/ref).
	// A nil Content here means the file was a blob ref that should have been
	// resolved into inline content BEFORE the runner saw it (the worker's
	// resolveBlobRefs runs first). Reaching here with nil Content is a
	// programming error, not user input — fail loud rather than write an empty
	// file. An empty inline string (Content set to "") is legitimate (a
	// zero-byte file) and handled by the "" pointer-deref below.
	if f.Content == nil {
		return nil, fmt.Errorf("file %q: has neither inline content nor a resolved blob (unresolved ref?)", f.Name)
	}
	content := *f.Content
	switch f.Encoding {
	case "", wire.FileInputEncodingUtf8:
		return []byte(content), nil
	case wire.FileInputEncodingBase64:
		raw, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, fmt.Errorf("file %q: invalid base64 content: %w", f.Name, err)
		}
		return raw, nil
	default:
		return nil, fmt.Errorf("file %q: unknown encoding %q (want utf8 or base64)", f.Name, f.Encoding)
	}
}

// SanitizeWorkspacePath converts a caller-supplied wire file name into a safe
// relative path anchored at the workspace root. Subdirectories are preserved
// (e.g. "data/input.csv"); absolute paths and any ".." traversal are rejected
// rather than silently collapsed, because the threat model is host-escape-only
// and a path that tries to escape is a signal, not noise.
//
// Wire paths are always forward-slash, so this uses the `path` package (not
// `filepath`) to stay platform-independent regardless of the worker's OS.
func SanitizeWorkspacePath(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("file name is empty")
	}
	if path.IsAbs(name) {
		return "", fmt.Errorf("file name %q is absolute; only relative workspace paths are allowed", name)
	}
	// Reject any ".." segment outright rather than silently collapsing it.
	// path.Clean("/"+"../x") would fold to "/x" (inside the root), but the
	// threat model treats an attempted traversal as a signal, not noise: the
	// worker never trusts the path, so a "../" anywhere is an error.
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", fmt.Errorf("file name %q contains a '..' traversal segment", name)
		}
	}
	// Clean folds redundant "." and "//" while preserving legitimate subdirs.
	clean := path.Clean("/" + name)
	rel := strings.TrimPrefix(clean, "/")
	if rel == "" || rel == "." {
		return "", fmt.Errorf("file name %q does not resolve to a file inside the workspace", name)
	}
	return rel, nil
}

// inputDigests records the sha256 of every input file's materialized bytes,
// keyed by its sanitized workspace-relative path (the same form artifact capture
// sees, e.g. "main.py" or "data/salida.csv"). Each sandbox fills it when it
// materializes the job's files, and ReadArtifacts uses it to tell an input the
// program left untouched (excluded) from one it rewrote (returned as an artifact).
//
// Excluding inputs by name alone was wrong: a program that rewrites a file it
// also received as input (e.g. salida.csv produced by an earlier run and sent
// back) would never get the new content returned.
type inputDigests map[string][sha256.Size]byte

// record stores the digest of one materialized input.
func (d inputDigests) record(rel string, content []byte) {
	d[rel] = sha256.Sum256(content)
}

// unchanged reports whether rel is a job input whose current bytes are identical
// to what was materialized. A path that was not an input is never "unchanged".
func (d inputDigests) unchanged(rel string, data []byte) bool {
	want, ok := d[rel]
	if !ok {
		return false
	}
	return sha256.Sum256(data) == want
}

// digestInputs computes inputDigests for a set of wire files without building a
// tar (used by the zygote tier, whose agent materializes the files itself from
// the same decoded bytes). Files whose path or content fails validation are
// skipped: the runner rejects them before the program ever runs.
func digestInputs(files []wire.FileInput) inputDigests {
	d := make(inputDigests, len(files))
	for _, f := range files {
		rel, err := SanitizeWorkspacePath(f.Name)
		if err != nil {
			continue
		}
		content, err := decodeFileContent(f)
		if err != nil {
			continue
		}
		d.record(rel, content)
	}
	return d
}

// skipArtifact is the single capture filter shared by both tiers. It drops:
//   - the compile bridge marker (by basename, regardless of the caller),
//   - any path in exclude (full relative path OR basename: compile output binary,
//     marker, and anything else the worker must never return),
//   - a job input whose bytes are unchanged since materialization.
//
// A job input the program rewrote is NOT skipped: it is returned with its new
// content.
func skipArtifact(rel string, data []byte, exclude map[string]bool, inputs inputDigests) bool {
	base := path.Base(rel)
	if base == path.Base(compileRunMarker) {
		return true
	}
	if exclude != nil && (exclude[rel] || exclude[base]) {
		return true
	}
	return inputs.unchanged(rel, data)
}
