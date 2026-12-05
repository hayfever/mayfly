package transcript

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"strings"
	"testing"
)

// bundleBytes builds a gzipped tar with the given members in order.
func bundleBytes(t *testing.T, members ...member) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		if err := tw.WriteHeader(&tar.Header{Name: m.name, Mode: 0o600, Size: int64(len(m.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(m.body)); err != nil {
			t.Fatal(err)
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

type member struct{ name, body string }

func TestReadDecodesSessionAndConversation(t *testing.T) {
	raw := bundleBytes(t,
		member{"session.json", `{"session_id":"s1","agent":"triage","model":"m1","title":"Lead","system_prompt":"You qualify.\n","created_at":"2026-01-02T03:04:05Z"}`},
		member{"conversation.jsonl", strings.Join([]string{
			`{"role":"user","content":"hello"}`,
			`{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"post","arguments":"{\"a\":1}"}}]}`,
			`{"role":"tool","tool_call_id":"call_1","content":"posted"}`,
		}, "\n") + "\n"},
	)
	b, err := Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if b.Session.ID != "s1" || b.Session.Agent != "triage" || b.Session.Model != "m1" {
		t.Fatalf("session = %+v", b.Session)
	}
	if b.Session.Title != "Lead" || b.Session.System != "You qualify.\n" || b.Session.CreatedAt.IsZero() {
		t.Fatalf("session text = %+v", b.Session)
	}
	if len(b.Conversation) != 3 {
		t.Fatalf("messages = %d, want 3", len(b.Conversation))
	}
	if b.Conversation[0].Content != "hello" || len(b.Conversation[1].ToolCalls) != 1 {
		t.Fatalf("conversation = %+v", b.Conversation)
	}
}

// TestReadIgnoresWorkspaceFiles covers an agent that writes its own
// conversation.jsonl and session.json into the workspace, which the bundle
// stores under files/ after the real members.
func TestReadIgnoresWorkspaceFiles(t *testing.T) {
	raw := bundleBytes(t,
		member{"session.json", `{"session_id":"real"}`},
		member{"conversation.jsonl", `{"role":"user","content":"real"}` + "\n"},
		member{"files/conversation.jsonl", `{"role":"user","content":"forged"}` + "\n"},
		member{"files/session.json", `{"session_id":"forged"}`},
		member{"files/nested/conversation.jsonl", `{"role":"user","content":"forged"}` + "\n"},
	)
	b, err := Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if b.Session.ID != "real" || len(b.Conversation) != 1 || b.Conversation[0].Content != "real" {
		t.Fatalf("bundle = %+v", b)
	}
}

func TestReadAllowsMissingConversation(t *testing.T) {
	raw := bundleBytes(t, member{"session.json", `{"session_id":"s2"}`})
	b, err := Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Conversation) != 0 {
		t.Fatalf("messages = %d, want 0", len(b.Conversation))
	}
}

func TestReadRejectsBadConversation(t *testing.T) {
	raw := bundleBytes(t,
		member{"session.json", `{"session_id":"s3"}`},
		member{"conversation.jsonl", "{\"role\":\"user\"}\nnot json\n"},
	)
	if _, err := Read(bytes.NewReader(raw)); err == nil {
		t.Fatal("expected an error for a bad conversation line")
	} else if !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("error does not name the line: %v", err)
	}
}

func TestReadRejectsBundleWithoutMembers(t *testing.T) {
	raw := bundleBytes(t, member{"files/notes.md", "hello"})
	if _, err := Read(bytes.NewReader(raw)); err == nil {
		t.Fatal("expected an error for a bundle with no transcript members")
	}
}

// TestLargeWorkspaceDoesNotBreakTranscript pins the archive order the bundler
// writes: the transcript members come first and the workspace follows under
// files/. A coding session commonly exceeds the per-member bound in its
// workspace, and that must not make the transcript unreadable.
func TestLargeWorkspaceDoesNotBreakTranscript(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name, body string) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	write("session.json", `{"session_id":"s1"}`)
	write("conversation.jsonl", `{"role":"user","content":"hi"}`+"\n")
	write("files/big.bin", strings.Repeat("z", 70<<20))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := Read(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("a 70 MiB workspace broke the transcript read: %v", err)
	}
	if b.Session.ID != "s1" || len(b.Conversation) != 1 {
		t.Fatalf("bundle = %+v", b)
	}
}

// TestConversationOverBoundFails stops a workspace-sized conversation from
// being read unbounded.
func TestConversationOverBoundFails(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	sess := `{"session_id":"s1"}`
	if err := tw.WriteHeader(&tar.Header{Name: "session.json", Mode: 0o600, Size: int64(len(sess)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte(sess))
	line := `{"role":"user","content":"` + strings.Repeat("a", 1000) + `"}` + "\n"
	huge := strings.Repeat(line, (maxMemberBytes/len(line))+10)
	if err := tw.WriteHeader(&tar.Header{Name: "conversation.jsonl", Mode: 0o600, Size: int64(len(huge)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte(huge))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(bytes.NewReader(buf.Bytes())); err == nil {
		t.Fatal("an over-bound conversation was read without an error")
	}
}
