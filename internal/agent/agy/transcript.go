package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzusec/restore-session/internal/jsonl"
	"github.com/zzusec/restore-session/internal/session"
)

// headScanLines caps how far Discover scans into a transcript when recovering
// an opening user prompt or inferring a project from early tool calls.
const headScanLines = 400

type transcriptLine struct {
	StepIndex       int             `json:"step_index"`
	Source          string          `json:"source"`
	Type            string          `json:"type"`
	CreatedAt       string          `json:"created_at"`
	Content         string          `json:"content"`
	Media           []mediaItem     `json:"media"`
	ToolCalls       json.RawMessage `json:"tool_calls"`
	TruncatedFields []string        `json:"truncated_fields"`
}

type mediaItem struct {
	MimeType string `json:"mime_type"`
}

type transcriptHead struct {
	created   time.Time
	firstUser string
	signals   map[string]int
}

// scanTranscript reads only as much of transcript.jsonl as the listing needs:
// line 0 always gives the session's start time; further lines are read only
// when the summary database had no title or when the session started in ~ and
// needs project inference.
func scanTranscript(path, userHome string, needTitle, needProject bool) transcriptHead {
	file, err := os.Open(path)
	if err != nil {
		return transcriptHead{}
	}
	defer file.Close()

	var out transcriptHead
	homePrefix := cleanPrefix(userHome)
	scanner := jsonl.NewScanner(file)
	for lineno := 0; lineno < headScanLines && scanner.Scan(); lineno++ {
		line := scanner.Bytes()
		if lineno == 0 {
			var first struct {
				CreatedAt string `json:"created_at"`
			}
			if json.Unmarshal(line, &first) == nil {
				out.created = parseTime(first.CreatedAt)
			}
			if !needTitle && !needProject {
				// Fast path: title and workspace are already known from SQLite.
				if !bytes.Contains(line, []byte(`"USER_INPUT"`)) {
					return out
				}
			}
		}

		if !needTitle && !needProject {
			break
		}

		isUser := bytes.Contains(line, []byte(`"USER_INPUT"`))
		isModel := needProject && bytes.Contains(line, []byte(`"tool_calls"`))
		if !isUser && !isModel {
			continue
		}

		var entry transcriptLine
		if json.Unmarshal(line, &entry) != nil {
			continue
		}

		if entry.Type == "USER_INPUT" {
			prompt := extractUserRequest(entry.Content)
			if out.firstUser == "" && prompt != "" {
				out.firstUser = prompt
				if !needProject {
					needTitle = false
				}
			}
			if needProject && homePrefix != "" {
				tallyPaths(&out.signals, prompt, homePrefix, 2)
			}
		}

		if needProject && homePrefix != "" && len(entry.ToolCalls) > 0 {
			tallyToolPaths(&out.signals, entry.ToolCalls, homePrefix)
		}
	}
	return out
}

func cleanPrefix(userHome string) string {
	if userHome == "" {
		return ""
	}
	return filepath.ToSlash(filepath.Clean(userHome)) + "/"
}

// tallyToolPaths extracts path mentions under userHome from JSON tool_calls.
func tallyToolPaths(signals *map[string]int, raw json.RawMessage, homePrefix string) {
	var text strings.Builder
	// Unescape JSON string values by decoding into generic structures so
	// escaped slashes or unicode project names match cleanly.
	var calls []struct {
		Args map[string]any `json:"args"`
	}
	if json.Unmarshal(raw, &calls) == nil {
		for _, call := range calls {
			for _, v := range call.Args {
				if s, ok := v.(string); ok {
					text.WriteString(s)
					text.WriteByte('\n')
				}
			}
		}
		tallyPaths(signals, text.String(), homePrefix, 1)
		return
	}
	tallyPaths(signals, string(raw), homePrefix, 1)
}

// tallyPaths scans text for paths starting with homePrefix and credits the
// top-level project path to signals.
func tallyPaths(signals *map[string]int, text, homePrefix string, weight int) {
	if text == "" || homePrefix == "" {
		return
	}
	normalized := strings.ReplaceAll(text, `\`, `/`)
	search := normalized
	for {
		idx := strings.Index(search, homePrefix)
		if idx < 0 {
			break
		}
		rest := search[idx+len(homePrefix):]
		end := strings.IndexAny(rest, "/ \t\r\n\"'`<>()[]{},;:|")
		seg := rest
		if end >= 0 {
			seg = rest[:end]
		}
		if seg != "" && !strings.HasPrefix(seg, ".") {
			if *signals == nil {
				*signals = make(map[string]int)
			}
			candidate := filepath.FromSlash(strings.TrimSuffix(homePrefix, "/") + "/" + seg)
			(*signals)[candidate] += weight
		}
		if end < 0 {
			break
		}
		search = rest[end:]
	}
}

// extractUserRequest strips Antigravity's <USER_REQUEST> wrapper and trailing
// <ADDITIONAL_METADATA> / <USER_SETTINGS_CHANGE> blocks so only what the user
// actually typed is shown.
func extractUserRequest(content string) string {
	const (
		openTag  = "<USER_REQUEST>"
		closeTag = "</USER_REQUEST>"
	)
	if start := strings.Index(content, openTag); start >= 0 {
		body := content[start+len(openTag):]
		if end := strings.Index(body, closeTag); end >= 0 {
			return strings.TrimSpace(body[:end])
		}
		// If the compact transcript truncated content before </USER_REQUEST>,
		// strip any trailing metadata block that might still be present.
		if meta := strings.Index(body, "<ADDITIONAL_METADATA>"); meta >= 0 {
			body = body[:meta]
		}
		return strings.TrimSpace(body)
	}
	return strings.TrimSpace(content)
}

// readMessages reconstructs the human-facing conversation from transcript.jsonl,
// consulting transcript_full.jsonl for any turn whose content was truncated in
// the compact log.
func readMessages(ctx context.Context, compactPath, fullPath string) ([]session.Message, error) {
	file, err := os.Open(compactPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	entries, truncatedSteps, err := collectTurns(ctx, file)
	if err != nil {
		return nil, err
	}
	if len(truncatedSteps) > 0 && fullPath != "" {
		fillTruncated(ctx, fullPath, truncatedSteps, entries)
	}

	var found []session.Message
	for _, entry := range entries {
		switch entry.Type {
		case "USER_INPUT":
			text := extractUserRequest(entry.Content)
			images := countImages(entry.Media)
			if msg, ok := session.NewMessage(session.User, text, images); ok {
				found = append(found, msg)
			}
		case "PLANNER_RESPONSE":
			if msg, ok := session.NewMessage(session.Assistant, entry.Content, 0); ok {
				found = append(found, msg)
			}
		}
	}
	return found, nil
}

func collectTurns(ctx context.Context, r io.Reader) ([]transcriptLine, map[int][]int, error) {
	var entries []transcriptLine
	truncated := make(map[int][]int)

	scanner := jsonl.NewContextScanner(ctx, r)
	for scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) &&
			!bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
			continue
		}
		var entry transcriptLine
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		if entry.Type != "USER_INPUT" && !(entry.Source == "MODEL" && entry.Type == "PLANNER_RESPONSE") {
			continue
		}
		idx := len(entries)
		entries = append(entries, entry)
		for _, field := range entry.TruncatedFields {
			if field == "content" {
				truncated[entry.StepIndex] = append(truncated[entry.StepIndex], idx)
				break
			}
		}
	}
	return entries, truncated, scanner.Err()
}

func fillTruncated(ctx context.Context, fullPath string, wanted map[int][]int, entries []transcriptLine) {
	file, err := os.Open(fullPath)
	if err != nil {
		return
	}
	defer file.Close()

	remaining := len(wanted)
	scanner := jsonl.NewContextScanner(ctx, file)
	for remaining > 0 && scanner.Scan() {
		line := scanner.Bytes()
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) &&
			!bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
			continue
		}
		var entry struct {
			StepIndex int    `json:"step_index"`
			Content   string `json:"content"`
		}
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		targets, ok := wanted[entry.StepIndex]
		if !ok {
			continue
		}
		for _, pos := range targets {
			entries[pos].Content = entry.Content
		}
		delete(wanted, entry.StepIndex)
		remaining--
	}
}

func countImages(media []mediaItem) int {
	images := 0
	for _, item := range media {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(item.MimeType)), "image/") {
			images++
		}
	}
	return images
}
