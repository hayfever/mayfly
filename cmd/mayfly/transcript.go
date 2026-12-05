package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hayfever/mayfly/internal/transcript"
)

// renderTranscript writes a header, the agent prompt, and each message. Tool
// results name the call they answer, so a reader can follow a call into its
// output without matching IDs.
func renderTranscript(out io.Writer, b transcript.Bundle) error {
	// Every string here comes from the session, including page text an agent
	// read, so terminal control sequences are removed before printing.
	w := cleanWriter{out}
	var head strings.Builder
	head.WriteString("session " + orDash(b.Session.ID))
	if b.Session.Agent != "" {
		head.WriteString("  agent " + b.Session.Agent)
	}
	if b.Session.Model != "" {
		head.WriteString("  model " + b.Session.Model)
	}
	head.WriteString("\n")
	if b.Session.Title != "" {
		head.WriteString("title " + b.Session.Title + "\n")
	}
	if !b.Session.CreatedAt.IsZero() {
		head.WriteString("created " + b.Session.CreatedAt.UTC().Format(time.RFC3339) + "\n")
	}
	_, _ = fmt.Fprintf(&head, "messages %d\n", len(b.Conversation))
	if _, err := io.WriteString(w, head.String()); err != nil {
		return err
	}
	if strings.TrimSpace(b.Session.System) != "" {
		// The runtime builds the system message from this prompt, the
		// environment, and the skills. Only the prompt is in the bundle.
		_, _ = fmt.Fprintf(w, "\nsystem prompt (agent prompt only; the environment block and skill bodies are not recorded)\n%s\n%s\n", rule(), strings.TrimRight(b.Session.System, "\n"))
	}
	names := map[string]string{}
	for _, m := range b.Conversation {
		for _, call := range m.ToolCalls {
			names[call.ID] = call.Function.Name
		}
	}
	for i, m := range b.Conversation {
		label := m.Role
		if m.Role == "tool" {
			name := names[m.ToolCallID]
			if name == "" {
				name = "unknown call"
			}
			label = "tool (" + name + ")"
		}
		_, _ = fmt.Fprintf(w, "\n[%d] %s\n", i+1, label)
		if content := strings.TrimRight(m.Content, "\n"); content != "" {
			_, _ = fmt.Fprint(w, prettyJSON(content)+"\n")
		}
		for _, call := range m.ToolCalls {
			_, _ = fmt.Fprintf(w, "calls %s\n", call.Function.Name)
			if args := strings.TrimSpace(call.Function.Arguments); args != "" {
				_, _ = fmt.Fprint(w, prettyJSON(args)+"\n")
			}
		}
	}
	return nil
}

// cleanWriter drops terminal control characters: C0 controls other than tab
// and newline (ESC included), DEL, C1 controls, and bidirectional overrides.
// Each write is one complete formatted string, so no rune is split.
type cleanWriter struct{ w io.Writer }

func (c cleanWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(c.w, sanitizeTerminal(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

func sanitizeTerminal(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
			return -1
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			return -1
		case r == utf8.RuneError:
			return -1
		}
		return r
	}, s)
}

func prettyJSON(text string) string {
	trimmed := strings.TrimSpace(text)
	if !json.Valid([]byte(trimmed)) || (trimmed[0] != '{' && trimmed[0] != '[') {
		return text
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return text
	}
	pretty, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return text
	}
	return string(pretty)
}

func rule() string { return strings.Repeat("-", 72) }

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// transcriptFlags holds the flags of mayfly transcript. The command reads one
// ID and prints text, so the flag set is empty.
type transcriptFlags struct {
	*flag.FlagSet
}

// newTranscriptFlags builds the flag set that mayfly transcript parses.
func newTranscriptFlags() *transcriptFlags {
	return &transcriptFlags{FlagSet: flag.NewFlagSet("transcript", flag.ContinueOnError)}
}

func cmdTranscript(args []string) error {
	f := newTranscriptFlags()
	positional, err := parseArgs(f.FlagSet, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return errors.New("usage: mayfly transcript ID")
	}
	body, err := openArtifact(positional[0])
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(body, 64<<20))
	if err != nil {
		return fmt.Errorf("read bundle: %w", err)
	}
	b, err := transcript.Read(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	return renderTranscript(os.Stdout, b)
}
