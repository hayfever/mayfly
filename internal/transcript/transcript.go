// Package transcript reads a session bundle's transcript members. The bundle
// holds JSON files written by the runtime: session.json is the config the
// runtime ran with, conversation.jsonl is every message the model saw. Both
// the CLI transcript command and the control plane's transcript route read
// them through this package, so the two views cannot drift.
package transcript

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/hayfever/mayfly/internal/llm"
)

// bundleSession is the part of session.json a transcript shows. The file
// carries the whole runtime config; the remaining fields are not a reading
// view.
type bundleSession struct {
	ID        string    `json:"session_id"`
	Agent     string    `json:"agent"`
	Model     string    `json:"model"`
	Title     string    `json:"title"`
	System    string    `json:"system_prompt"`
	CreatedAt time.Time `json:"created_at"`
}

// Bundle is a decoded session transcript.
type Bundle struct {
	Session      Session
	Conversation []llm.Message
}

// Session is the transcript-visible subset of the runtime's session.json.
type Session struct {
	ID        string    `json:"id"`
	Agent     string    `json:"agent,omitempty"`
	Model     string    `json:"model,omitempty"`
	Title     string    `json:"title,omitempty"`
	System    string    `json:"system_prompt,omitempty"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// maxDecompressedBytes bounds the members a transcript reads. A bundle is
// uploaded by a session runtime and served to a browser, so a small archive
// must not expand into an unbounded read. The bound covers session.json and
// the whole conversation.
const maxDecompressedBytes = 64 << 20

// Read reads the members a transcript needs and ignores the rest. A missing
// conversation.jsonl is an empty conversation, not an error: a session can
// finish before the model runs. Only the top-level members count, and the
// first one wins: the agent's workspace is archived under files/ after them,
// so a workspace file named conversation.jsonl cannot replace the transcript.
func Read(r io.Reader) (Bundle, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return Bundle{}, fmt.Errorf("read bundle: %w", err)
	}
	defer func() { _ = gz.Close() }()
	var out Bundle
	found := false
	seen := map[string]bool{}
	limited := &io.LimitedReader{R: gz, N: maxDecompressedBytes}
	tr := tar.NewReader(limited)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, io.ErrUnexpectedEOF) && limited.N <= 0 {
			return Bundle{}, fmt.Errorf("bundle exceeds %d decompressed bytes", maxDecompressedBytes)
		}
		if err != nil {
			return Bundle{}, fmt.Errorf("read bundle: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if !hdr.FileInfo().Mode().IsRegular() || seen[name] {
			continue
		}
		// The transcript reads only these two members, so a bundle whose
		// workspace holds a large file costs no memory here.
		if name != "session.json" && name != "conversation.jsonl" {
			continue
		}
		seen[name] = true
		switch name {
		case "session.json":
			raw, err := io.ReadAll(io.LimitReader(tr, 16<<20))
			if err != nil {
				return Bundle{}, fmt.Errorf("read session.json: %w", err)
			}
			var s bundleSession
			if err := json.Unmarshal(raw, &s); err != nil {
				return Bundle{}, fmt.Errorf("decode session.json: %w", err)
			}
			out.Session = Session{
				ID:        s.ID,
				Agent:     s.Agent,
				Model:     s.Model,
				Title:     s.Title,
				System:    s.System,
				CreatedAt: s.CreatedAt,
			}
			found = true
		case "conversation.jsonl":
			msgs, err := decodeConversation(tr)
			if err != nil {
				return Bundle{}, err
			}
			out.Conversation = msgs
			found = true
		}
	}
	if !found {
		return Bundle{}, errors.New("bundle has neither session.json nor conversation.jsonl")
	}
	return out, nil
}

func decodeConversation(r io.Reader) ([]llm.Message, error) {
	var msgs []llm.Message
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for line := 1; sc.Scan(); line++ {
		text := bytes.TrimSpace(sc.Bytes())
		if len(text) == 0 {
			continue
		}
		var m llm.Message
		if err := json.Unmarshal(text, &m); err != nil {
			return nil, fmt.Errorf("decode conversation.jsonl line %d: %w", line, err)
		}
		msgs = append(msgs, m)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read conversation.jsonl: %w", err)
	}
	return msgs, nil
}
