package transcript

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultFileMaxBytes bounds one text preview. A bundle can carry a much
	// larger workspace file, so ReadFile stops at the bound and reports it
	// rather than holding the whole file in memory.
	DefaultFileMaxBytes int64 = 2 << 20

	// maxFileEntries caps a directory listing. A coding session can archive
	// tens of thousands of files; the browser needs a bounded list, not every
	// one of them.
	maxFileEntries = 2000

	// workspacePrefix is the archive prefix the runtime gives the agent
	// workspace. Everything a session wrote lives under it.
	workspacePrefix = "files/"
)

// Errors a bundle file read reports. A caller distinguishes them to answer
// "bad request" or "not found" instead of "unreadable bundle".
var (
	// ErrFileNotFound reports that the bundle has no such workspace file.
	ErrFileNotFound = errors.New("file not found in bundle")
	// ErrInvalidPath reports a path that is not a plain workspace-relative
	// path, such as an absolute path or one with a ".." segment.
	ErrInvalidPath = errors.New("invalid workspace path")
)

// FileEntry is one regular file in the stored workspace.
type FileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// FileContent is one workspace file, or as much of it as a preview holds.
// Binary is true when the file carries a NUL byte or invalid UTF-8; Content is
// empty then. Truncated is true when the file is larger than the preview
// bound, and Content holds the first bytes.
type FileContent struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
	Content   string `json:"content,omitempty"`
}

// ListFiles lists the regular files the runtime archived under files/, with
// the prefix removed. Entries are sorted by path and capped at 2000. A
// directory, a symlink, an unsafe name, and any member outside files/ are
// ignored rather than reported.
//
// The reader stops after the cap, so a large workspace does not make the
// listing read the whole archive.
func ListFiles(r io.Reader) ([]FileEntry, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("read bundle: %w", err)
	}
	defer func() { _ = gz.Close() }()

	out := make([]FileEntry, 0, 32)
	tr := tar.NewReader(gz)
	for len(out) < maxFileEntries {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read bundle: %w", err)
		}
		if !hdr.FileInfo().Mode().IsRegular() {
			continue
		}
		rel, ok := workspaceEntry(hdr.Name)
		if !ok {
			continue
		}
		out = append(out, FileEntry{Path: rel, Size: hdr.Size})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ReadFile reads one workspace file from the bundle. relPath is relative to
// the workspace root and must be clean, non-empty, without a NUL byte or a
// leading slash, and without a ".." segment.
//
// At most maxBytes are returned; a larger file sets Truncated. maxBytes of
// zero or less means DefaultFileMaxBytes. A binary file returns Binary with an
// empty Content, because the preview never carries bytes that are not text.
func ReadFile(r io.Reader, relPath string, maxBytes int64) (FileContent, error) {
	rel, err := cleanPath(relPath)
	if err != nil {
		return FileContent{}, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultFileMaxBytes
	}

	gz, err := gzip.NewReader(r)
	if err != nil {
		return FileContent{}, fmt.Errorf("read bundle: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return FileContent{}, fmt.Errorf("read bundle: %w", err)
		}
		if !hdr.FileInfo().Mode().IsRegular() {
			continue
		}
		member, ok := workspaceEntry(hdr.Name)
		if !ok || member != rel {
			continue
		}
		// One byte over the bound tells a full file from a truncated one
		// without reading the rest.
		raw, err := io.ReadAll(io.LimitReader(tr, maxBytes+1))
		if err != nil {
			return FileContent{}, fmt.Errorf("read %s: %w", rel, err)
		}
		out := FileContent{Path: rel, Size: hdr.Size}
		if int64(len(raw)) > maxBytes {
			out.Truncated = true
			// The bound can cut a multi-byte rune in half. The preview is
			// text, so drop the incomplete rune instead of carrying it.
			raw = trimPartialRune(raw[:maxBytes])
		}
		out.Binary = isBinary(raw)
		if !out.Binary {
			out.Content = string(raw)
		}
		return out, nil
	}
	return FileContent{}, ErrFileNotFound
}

// cleanPath validates and normalizes a caller-supplied workspace path.
func cleanPath(relPath string) (string, error) {
	if strings.ContainsRune(relPath, 0) || strings.HasPrefix(relPath, "/") {
		return "", ErrInvalidPath
	}
	for _, segment := range strings.Split(relPath, "/") {
		if segment == ".." {
			return "", ErrInvalidPath
		}
	}
	rel := path.Clean(relPath)
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", ErrInvalidPath
	}
	return rel, nil
}

// workspaceEntry maps an archive member name to a workspace file. It reports
// false for a member outside files/ and for an unsafe name.
func workspaceEntry(name string) (string, bool) {
	name = strings.TrimPrefix(name, "./")
	for _, segment := range strings.Split(name, "/") {
		if segment == ".." {
			return "", false
		}
	}
	if strings.HasPrefix(name, "/") || !strings.HasPrefix(name, workspacePrefix) {
		return "", false
	}
	rel := path.Clean(name[len(workspacePrefix):])
	if rel == "." || !safeRelPath(rel) {
		return "", false
	}
	return rel, true
}

// safeRelPath reports whether a cleaned path is a plain relative path.
func safeRelPath(rel string) bool {
	if rel == "" || strings.ContainsRune(rel, 0) || strings.HasPrefix(rel, "/") {
		return false
	}
	for _, segment := range strings.Split(rel, "/") {
		if segment == ".." {
			return false
		}
	}
	return true
}

// isBinary reports whether a preview is not text. A NUL byte or an invalid
// UTF-8 sequence is decisive. A truncated preview arrives with its incomplete
// trailing rune already removed, so the check sees only whole runes.
func isBinary(data []byte) bool {
	if bytes.IndexByte(data, 0) >= 0 {
		return true
	}
	return !utf8.Valid(data)
}

// trimPartialRune drops one incomplete trailing UTF-8 sequence.
func trimPartialRune(data []byte) []byte {
	for back := 1; back <= utf8.UTFMax && back <= len(data); back++ {
		start := data[len(data)-back]
		switch {
		case start < utf8.RuneSelf:
			return data
		case utf8.RuneStart(start):
			if !utf8.FullRune(data[len(data)-back:]) {
				return data[:len(data)-back]
			}
			return data
		}
	}
	return data
}
