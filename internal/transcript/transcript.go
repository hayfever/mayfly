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

// maxMemberBytes bounds one transcript member. The conversation is the only
// member this reader holds in memory, so the bound covers it and the small
// session header.
const maxMemberBytes = 64 << 20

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

// Read reads the members a transcript needs and ignores the rest. A missing
// conversation.jsonl is an empty conversation, not an error: a session can
// finish before the model runs. Only the top-level members count, and the
// first one wins: the agent's workspace is archived under files/ after them,
// so a workspace file named conversation.jsonl cannot replace the transcript.
//
// The reader stops as soon as both members are decoded. The workspace is
// archived after them and can be far larger than the transcript, so reading to
// the end of the archive would make a normal coding session fail on its own
// output.
func Read(r io.Reader) (Bundle, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return Bundle{}, fmt.Errorf("read bundle: %w", err)
	}
	defer func() { _ = gz.Close() }()
	var (
		out          Bundle
		sessionSeen  bool
		conversation bool
	)
	tr := tar.NewReader(gz)
	for !(sessionSeen && conversation) {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Bundle{}, fmt.Errorf("read bundle: %w", err)
		}
		if !hdr.FileInfo().Mode().IsRegular() {
			continue
		}
		switch path.Clean(strings.TrimPrefix(hdr.Name, "./")) {
		case "session.json":
			if sessionSeen {
				continue
			}
			session, err := decodeSession(io.LimitReader(tr, maxMemberBytes+1))
			if err != nil {
				return Bundle{}, err
			}
			out.Session = session
			sessionSeen = true
		case "conversation.jsonl":
			if conversation {
				continue
			}
			msgs, err := decodeConversation(io.LimitReader(tr, maxMemberBytes+1))
			if err != nil {
				return Bundle{}, err
			}
			out.Conversation = msgs
			conversation = true
		}
	}
	if !sessionSeen && !conversation {
		return Bundle{}, errors.New("bundle has neither session.json nor conversation.jsonl")
	}
	return out, nil
}

// decodeSession reads one session.json member. The limit argument is one byte
// over maxMemberBytes, so a member at the bound is accepted and one past it is
// an error rather than a truncated read.
func decodeSession(r io.Reader) (Session, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return Session{}, fmt.Errorf("read session.json: %w", err)
	}
	if int64(len(raw)) > maxMemberBytes {
		return Session{}, fmt.Errorf("session.json exceeds %d bytes", maxMemberBytes)
	}
	var s bundleSession
	if err := json.Unmarshal(raw, &s); err != nil {
		return Session{}, fmt.Errorf("decode session.json: %w", err)
	}
	return Session{
		ID:        s.ID,
		Agent:     s.Agent,
		Model:     s.Model,
		Title:     s.Title,
		System:    s.System,
		CreatedAt: s.CreatedAt,
	}, nil
}

func decodeConversation(r io.Reader) ([]llm.Message, error) {
	var (
		msgs  []llm.Message
		total int64
	)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for line := 1; sc.Scan(); line++ {
		text := bytes.TrimSpace(sc.Bytes())
		if len(text) == 0 {
			continue
		}
		total += int64(len(text)) + 1
		if total > maxMemberBytes {
			return nil, fmt.Errorf("conversation.jsonl exceeds %d bytes", maxMemberBytes)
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
