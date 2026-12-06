package agy

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	// Pure-Go SQLite driver shared with OpenCode, keeping builds CGO-free.
	_ "modernc.org/sqlite"
)

func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", databaseDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func databaseDSN(path string) string {
	uriPath := filepath.ToSlash(path)
	volume := filepath.VolumeName(path)
	if len(volume) == 2 && volume[1] == ':' && !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	dsn := url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro"}
	return dsn.String()
}

type row map[string]any

func rows(result *sql.Rows) ([]row, error) {
	columns, err := result.Columns()
	if err != nil {
		return nil, err
	}
	var found []row
	for result.Next() {
		cells := make([]any, len(columns))
		for i := range cells {
			cells[i] = new(any)
		}
		if err := result.Scan(cells...); err != nil {
			return nil, err
		}
		record := make(row, len(columns))
		for i, name := range columns {
			record[name] = *(cells[i].(*any))
		}
		found = append(found, record)
	}
	return found, result.Err()
}

func (r row) text(name string) string {
	switch value := r[name].(type) {
	case string:
		return strings.TrimSpace(value)
	case []byte:
		return strings.TrimSpace(string(value))
	}
	return ""
}

func (r row) integer(name string) int64 {
	switch value := r[name].(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	}
	return 0
}

var sqliteTimeLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05-07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05",
}

func (r row) moment(name string) time.Time {
	switch value := r[name].(type) {
	case time.Time:
		if value.IsZero() {
			return time.Time{}
		}
		return value.Local()
	case int64:
		if value <= 0 {
			return time.Time{}
		}
		return time.UnixMilli(value).Local()
	case float64:
		if value <= 0 {
			return time.Time{}
		}
		return time.UnixMilli(int64(value)).Local()
	case string:
		return parseTime(value)
	case []byte:
		return parseTime(string(value))
	}
	return time.Time{}
}

func parseTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range sqliteTimeLayouts {
		if when, err := time.Parse(layout, raw); err == nil {
			if when.Year() <= 1 {
				return time.Time{}
			}
			return when.Local()
		}
	}
	return time.Time{}
}

// parentLinks reads the optional side table Antigravity keeps alongside
// conversation_summaries. Missing or empty tables simply yield nil.
func parentLinks(ctx context.Context, db *sql.DB) map[string]string {
	result, err := db.QueryContext(ctx, "SELECT conversation_id, parent_id FROM conversation_parents")
	if err != nil {
		return nil
	}
	defer result.Close()

	links := make(map[string]string)
	for result.Next() {
		var id, parent string
		if result.Scan(&id, &parent) == nil && id != "" && parent != "" {
			links[id] = parent
		}
	}
	return links
}

// archivedSet checks conversations_fts for any rows flagged archived, backing
// up the per-conversation pbtxt annotation files.
func archivedSet(ctx context.Context, db *sql.DB) map[string]bool {
	result, err := db.QueryContext(ctx,
		"SELECT DISTINCT conversation_id FROM conversations_fts WHERE archived != 0 AND archived != '0' AND archived != ''")
	if err != nil {
		return nil
	}
	defer result.Close()

	archived := make(map[string]bool)
	for result.Next() {
		var id string
		if result.Scan(&id) == nil && id != "" {
			archived[id] = true
		}
	}
	return archived
}

// parseWorkspaceURIs decodes the JSON array of file:// workspace URLs stored
// in conversation_summaries.workspace_uris.
func parseWorkspaceURIs(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var uris []string
	if json.Unmarshal([]byte(raw), &uris) != nil {
		return nil
	}
	out := make([]string, 0, len(uris))
	for _, uri := range uris {
		if decoded := unescapeFileURI(uri); decoded != "" {
			out = append(out, decoded)
		}
	}
	return out
}

func unescapeFileURI(raw string) string {
	const scheme = "file://"
	if !strings.HasPrefix(raw, scheme) {
		return ""
	}
	rest := raw[len(scheme):]
	decoded, err := url.PathUnescape(rest)
	if err != nil || decoded == "" {
		return ""
	}
	// file:///C:/work/app decodes to /C:/work/app; drop the leading slash
	// before converting separators on Windows.
	if len(decoded) >= 3 && decoded[0] == '/' &&
		((decoded[1] >= 'A' && decoded[1] <= 'Z') || (decoded[1] >= 'a' && decoded[1] <= 'z')) &&
		decoded[2] == ':' {
		decoded = decoded[1:]
	}
	return filepath.FromSlash(decoded)
}

var (
	pbtxtTitle    = regexp.MustCompile(`(?m)^\s*title\s*:\s*("(?:\\.|[^"\\])*")`)
	pbtxtArchived = regexp.MustCompile(`(?m)^\s*archived\s*:\s*true\b`)
)

// readAnnotation extracts user-editable fields from annotations/<id>.pbtxt.
func readAnnotation(path string) (title string, archived bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	text := string(data)
	archived = pbtxtArchived.MatchString(text)
	if match := pbtxtTitle.FindStringSubmatch(text); match != nil {
		if unquoted, err := strconv.Unquote(match[1]); err == nil {
			title = strings.TrimSpace(unquoted)
		}
	}
	return title, archived
}
