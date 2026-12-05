package transcript

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"strings"
	"testing"
)

// rawBundle builds a gzipped tar from explicit headers, so a test can add a
// directory, a symlink, or an unsafe name that bundleBytes cannot express.
func rawBundle(t *testing.T, headers []*tar.Header, bodies []string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for i, hdr := range headers {
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if i < len(bodies) && bodies[i] != "" {
			if _, err := tw.Write([]byte(bodies[i])); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestListFilesListsWorkspaceOnly(t *testing.T) {
	raw := bundleBytes(t,
		member{"session.json", `{"session_id":"s1"}`},
		member{"conversation.jsonl", `{"role":"user","content":"hi"}` + "\n"},
		member{"files/postmortem.md", "# Postmortem\n"},
		member{"files/src/main.go", "package main\n"},
		member{"files/nested/deep/review.md", "review\n"},
		member{"manifest.json", `{"version":1}`},
	)
	entries, err := ListFiles(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := []FileEntry{
		{Path: "nested/deep/review.md", Size: 7},
		{Path: "postmortem.md", Size: 13},
		{Path: "src/main.go", Size: 13},
	}
	if len(entries) != len(want) {
		t.Fatalf("entries = %+v, want %+v", entries, want)
	}
	for i := range want {
		if entries[i] != want[i] {
			t.Fatalf("entry %d = %+v, want %+v", i, entries[i], want[i])
		}
	}
}

// TestListFilesSkipsUnsafeAndIrregular covers a bundle that carries a
// directory, a symlink, an absolute name, and a ".." member. None of them is a
// workspace file, so none is listed.
func TestListFilesSkipsUnsafeAndIrregular(t *testing.T) {
	regular := func(name, body string) (*tar.Header, string) {
		return &tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}, body
	}
	dir := &tar.Header{Name: "files/dir/", Mode: 0o755, Typeflag: tar.TypeDir}
	link := &tar.Header{Name: "files/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}
	okHeader, okBody := regular("files/keep.txt", "keep")
	traversal, traversalBody := regular("files/../../etc/passwd", "root")
	absolute, absoluteBody := regular("/files/absolute.txt", "abs")
	raw := rawBundle(t, []*tar.Header{dir, link, okHeader, traversal, absolute}, []string{"", "", okBody, traversalBody, absoluteBody})

	entries, err := ListFiles(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Path != "keep.txt" {
		t.Fatalf("entries = %+v, want only keep.txt", entries)
	}
}

func TestListFilesCapsEntries(t *testing.T) {
	headers := make([]*tar.Header, 0, maxFileEntries+50)
	var bodies []string
	for i := range maxFileEntries + 50 {
		name := "files/f" + leftPad(i) + ".txt"
		headers = append(headers, &tar.Header{Name: name, Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})
		bodies = append(bodies, "x")
	}
	entries, err := ListFiles(bytes.NewReader(rawBundle(t, headers, bodies)))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxFileEntries {
		t.Fatalf("entries = %d, want %d", len(entries), maxFileEntries)
	}
	if entries[0].Path != "f"+leftPad(0)+".txt" {
		t.Fatalf("first path = %q, so the list is not sorted", entries[0].Path)
	}
}

// leftPad renders a number as four digits, so lexical order equals numeric
// order in the cap test.
func leftPad(n int) string {
	digits := "0000"
	text := ""
	for {
		text = string(rune('0'+n%10)) + text
		n /= 10
		if n == 0 {
			break
		}
	}
	for len(text) < len(digits) {
		text = "0" + text
	}
	return text
}

func TestReadFileReturnsContent(t *testing.T) {
	raw := bundleBytes(t,
		member{"session.json", `{"session_id":"s1"}`},
		member{"files/postmortem.md", "# Postmortem\n\nAll clear.\n"},
		member{"files/src/main.go", "package main\n"},
	)
	got, err := ReadFile(bytes.NewReader(raw), "postmortem.md", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Postmortem\n\nAll clear.\n"
	if got.Path != "postmortem.md" || got.Size != int64(len(want)) || got.Content != want {
		t.Fatalf("content = %+v", got)
	}
	if got.Binary || got.Truncated {
		t.Fatalf("flags = binary %v truncated %v, want false false", got.Binary, got.Truncated)
	}

	nested, err := ReadFile(bytes.NewReader(raw), "src/main.go", 0)
	if err != nil {
		t.Fatal(err)
	}
	if nested.Path != "src/main.go" || nested.Content != "package main\n" {
		t.Fatalf("nested = %+v", nested)
	}
}

// TestReadFileRejectsBadPaths covers a path that must never reach the archive:
// absolute, with a ".." segment, empty, dotted, or with a NUL byte.
func TestReadFileRejectsBadPaths(t *testing.T) {
	raw := bundleBytes(t, member{"files/keep.txt", "keep"})
	for _, bad := range []string{"", ".", "/etc/passwd", "../secret", "a/../../b", "files/../keep.txt", "keep\x00.txt", "./"} {
		if _, err := ReadFile(bytes.NewReader(raw), bad, 0); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("ReadFile(%q) error = %v, want ErrInvalidPath", bad, err)
		}
	}
}

func TestReadFileMissingIsErrFileNotFound(t *testing.T) {
	raw := bundleBytes(t, member{"files/keep.txt", "keep"})
	if _, err := ReadFile(bytes.NewReader(raw), "absent.md", 0); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("error = %v, want ErrFileNotFound", err)
	}
	// A transcript member is not a workspace file.
	if _, err := ReadFile(bytes.NewReader(raw), "session.json", 0); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("error = %v, want ErrFileNotFound", err)
	}
}

func TestReadFileDetectsBinary(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"nul", "start\x00end"},
		{"invalid utf8", "start\xff\xfeend"},
	} {
		raw := bundleBytes(t, member{"files/data.bin", tc.body})
		got, err := ReadFile(bytes.NewReader(raw), "data.bin", 0)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !got.Binary || got.Content != "" {
			t.Fatalf("%s: %+v, want binary with empty content", tc.name, got)
		}
		if got.Size != int64(len(tc.body)) {
			t.Fatalf("%s: size = %d, want %d", tc.name, got.Size, len(tc.body))
		}
	}
}

func TestReadFileTruncates(t *testing.T) {
	body := strings.Repeat("a", 100)
	raw := bundleBytes(t, member{"files/big.txt", body})
	got, err := ReadFile(bytes.NewReader(raw), "big.txt", 40)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || got.Binary {
		t.Fatalf("flags = truncated %v binary %v, want true false", got.Truncated, got.Binary)
	}
	if got.Content != strings.Repeat("a", 40) {
		t.Fatalf("content length = %d, want 40", len(got.Content))
	}
	if got.Size != int64(len(body)) {
		t.Fatalf("size = %d, want %d", got.Size, len(body))
	}

	// A file exactly at the bound is complete, not truncated.
	at := bundleBytes(t, member{"files/edge.txt", strings.Repeat("b", 40)})
	edge, err := ReadFile(bytes.NewReader(at), "edge.txt", 40)
	if err != nil {
		t.Fatal(err)
	}
	if edge.Truncated || len(edge.Content) != 40 {
		t.Fatalf("edge = %+v, want a complete 40 byte file", edge)
	}
}

// TestReadFileTruncatedSplitRuneStaysText pins the UTF-8 edge: a bound in the
// middle of a multi-byte rune cuts the preview, not the file. The preview is
// still text, so it is returned rather than reported binary.
func TestReadFileTruncatedSplitRuneStaysText(t *testing.T) {
	body := strings.Repeat("é", 20) // two bytes each
	raw := bundleBytes(t, member{"files/unicode.md", body})
	got, err := ReadFile(bytes.NewReader(raw), "unicode.md", 11) // cuts the sixth rune
	if err != nil {
		t.Fatal(err)
	}
	if got.Binary {
		t.Fatalf("a split trailing rune was reported binary: %+v", got)
	}
	if got.Content != strings.Repeat("é", 5) {
		t.Fatalf("content = %q, want five runes", got.Content)
	}
	if !got.Truncated {
		t.Fatal("truncated = false, want true")
	}
}

func TestReadFileDefaultBound(t *testing.T) {
	body := strings.Repeat("c", int(DefaultFileMaxBytes)+10)
	raw := bundleBytes(t, member{"files/huge.txt", body})
	got, err := ReadFile(bytes.NewReader(raw), "huge.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Truncated || int64(len(got.Content)) != DefaultFileMaxBytes {
		t.Fatalf("content = %d bytes truncated=%v, want %d and true", len(got.Content), got.Truncated, DefaultFileMaxBytes)
	}
}

// TestReadFileUsesFirstWorkspaceMember pins the first-wins rule the transcript
// read applies: a duplicated member name does not change which bytes answer.
func TestReadFileUsesFirstWorkspaceMember(t *testing.T) {
	raw := bundleBytes(t,
		member{"files/dup.txt", "first"},
		member{"files/dup.txt", "second"},
	)
	got, err := ReadFile(bytes.NewReader(raw), "dup.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "first" {
		t.Fatalf("content = %q, want the first member", got.Content)
	}
}

func TestBundleFileReadsRejectNonGzip(t *testing.T) {
	if _, err := ListFiles(strings.NewReader("not gzip")); err == nil {
		t.Fatal("ListFiles accepted a non-gzip body")
	}
	if _, err := ReadFile(strings.NewReader("not gzip"), "a.txt", 0); err == nil {
		t.Fatal("ReadFile accepted a non-gzip body")
	}
}
