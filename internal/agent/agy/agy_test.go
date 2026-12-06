package agy_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/zzusec/restore-session/internal/agent"
	"github.com/zzusec/restore-session/internal/agent/agy"
	"github.com/zzusec/restore-session/internal/execx"
	"github.com/zzusec/restore-session/internal/i18n"
	"github.com/zzusec/restore-session/internal/session"
)

const schema = `
CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT "",
	preview TEXT NOT NULL DEFAULT "",
	step_count INTEGER NOT NULL DEFAULT 0,
	last_modified_time DATETIME NOT NULL,
	workspace_uris TEXT NOT NULL DEFAULT "[]",
	status TEXT NOT NULL DEFAULT "",
	source TEXT NOT NULL DEFAULT "",
	project_id TEXT NOT NULL DEFAULT "",
	agent_name TEXT NOT NULL DEFAULT "",
	parent_conversation_id TEXT NOT NULL DEFAULT "",
	nesting_depth INTEGER NOT NULL DEFAULT 0,
	last_user_input_time DATETIME NOT NULL
);
CREATE TABLE conversation_parents (
	conversation_id TEXT PRIMARY KEY,
	parent_id TEXT NOT NULL
) WITHOUT ROWID;
CREATE VIRTUAL TABLE conversations_fts USING fts5(
	conversation_id UNINDEXED,
	archived UNINDEXED,
	title,
	workspace,
	project,
	user_body,
	agent_body
);`

const (
	rootID   = "11111111-2222-3333-4444-555555555555"
	childID  = "22222222-3333-4444-5555-666666666666"
	emptyID  = "33333333-4444-5555-6666-777777777777"
	workerID = "44444444-5555-6666-7777-888888888888"
)

func buildHome(t *testing.T, ddl string, setup func(userHome, dataDir string, db *sql.DB)) (userHome, dataDir string) {
	t.Helper()
	userHome = t.TempDir()
	dataDir = filepath.Join(userHome, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(userHome, dataDir, db)
	}
	return userHome, dataDir
}

func execSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func writeTranscript(t *testing.T, dataDir, id, filename string, lines ...string) {
	t.Helper()
	dir := filepath.Join(dataDir, "brain", id, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeSessionDB(t *testing.T, dataDir, id string, size int) {
	t.Helper()
	dir := filepath.Join(dataDir, "conversations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".db"), make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeAnnotation(t *testing.T, dataDir, id, content string) {
	t.Helper()
	dir := filepath.Join(dataDir, "annotations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".pbtxt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverHierarchyAnnotationsAndEmptySessions(t *testing.T) {
	t.Parallel()

	userHome, dataDir := buildHome(t, schema, func(userHome, dataDir string, db *sql.DB) {
		ws := `["file://` + filepath.ToSlash(filepath.Join(userHome, "simbrowser")) + `"]`
		execSQL(t, db, `INSERT INTO conversation_summaries
			(conversation_id, title, step_count, last_modified_time, workspace_uris, agent_name, parent_conversation_id, nesting_depth, last_user_input_time)
			VALUES
			(?, 'Summary title', 12, '2026-12-05 10:00:00+00:00', ?, '', '', 0, '2026-12-05 09:00:00+00:00'),
			(?, 'Research subagent', 6, '2026-12-05 09:30:00+00:00', ?, 'research', ?, 1, '2026-12-05 09:05:00+00:00'),
			(?, '', 0, '2026-12-04 08:00:00+00:00', '[]', '', '', 0, '2026-12-04 08:00:00+00:00'),
			(?, 'Workflow worker', 4, '2026-12-03 08:00:00+00:00', '[]', 'self', '', 0, '2026-12-03 08:00:00+00:00')`,
			rootID, ws, childID, ws, rootID, emptyID, workerID)

		writeSessionDB(t, dataDir, rootID, 4096)
		writeSessionDB(t, dataDir, childID, 1024)
		writeAnnotation(t, dataDir, rootID, "title:\"自定义标题\"\narchived: true\n")
		writeTranscript(t, dataDir, rootID, "transcript.jsonl",
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-05T08:59:00Z","content":"<USER_REQUEST>\nhello\n</USER_REQUEST>"}`)
	})

	found, err := agy.New(dataDir, agy.WithUserHome(userHome)).Discover(t.Context())
	if err != nil {
		t.Fatalf("Discover() = %v", err)
	}
	if len(found) != 4 {
		t.Fatalf("found %d sessions, want 4", len(found))
	}

	byID := map[string]session.Session{}
	for _, s := range found {
		byID[s.ID] = s
	}

	root := byID[rootID]
	if root.Title != "自定义标题" {
		t.Errorf("root.Title = %q, want annotation override", root.Title)
	}
	if !root.Archived {
		t.Error("root should be marked archived from annotation")
	}
	if root.Size != 4096 {
		t.Errorf("root.Size = %d, want 4096", root.Size)
	}
	if root.Cwd != filepath.Join(userHome, "simbrowser") {
		t.Errorf("root.Cwd = %q", root.Cwd)
	}
	if root.Noise || root.SideThread {
		t.Errorf("root flags: noise=%v sideThread=%v", root.Noise, root.SideThread)
	}

	child := byID[childID]
	if !child.SideThread || child.Parent != rootID || child.Client != "subagent:research" {
		t.Errorf("child = %+v", child)
	}

	empty := byID[emptyID]
	if !empty.Noise {
		t.Error("0-step unopened session should be marked Noise (empty)")
	}

	worker := byID[workerID]
	if !worker.SideThread || worker.Parent != "" || worker.Client != "subagent:self" {
		t.Errorf("workflow worker = %+v", worker)
	}
}

func TestProjectInferenceAndOpeningPromptFallback(t *testing.T) {
	t.Parallel()

	userHome, dataDir := buildHome(t, schema, func(userHome, dataDir string, db *sql.DB) {
		homeURI := `["file://` + filepath.ToSlash(userHome) + `"]`
		execSQL(t, db, `INSERT INTO conversation_summaries
			(conversation_id, title, step_count, last_modified_time, workspace_uris, last_user_input_time)
			VALUES (?, '', 5, '2026-12-06 04:00:00+00:00', ?, '2026-12-06 03:55:00+00:00')`,
			rootID, homeURI)

		projFile := filepath.ToSlash(filepath.Join(userHome, "restore-session", "cmd", "main.go"))
		writeTranscript(t, dataDir, rootID, "transcript.jsonl",
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-06T03:55:00Z","content":"<USER_REQUEST>\n帮我升级项目支持 agy\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-06\n</ADDITIONAL_METADATA>"}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-06T03:55:05Z","tool_calls":[{"name":"read_file","args":{"Path":"`+projFile+`"}}]}`,
		)
	})

	found, err := agy.New(dataDir, agy.WithUserHome(userHome)).Discover(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("Discover() = %v, %v", found, err)
	}
	got := found[0]
	if got.Title != "帮我升级项目支持 agy" {
		t.Errorf("Title = %q, want opening prompt without metadata", got.Title)
	}
	if got.Project != "restore-session" {
		t.Errorf("Project = %q, want restore-session", got.Project)
	}
}

func TestMessagesExtractsHumanTurnsAndRestoresTruncatedContent(t *testing.T) {
	t.Parallel()

	_, dataDir := buildHome(t, schema, func(_, dataDir string, db *sql.DB) {
		execSQL(t, db, `INSERT INTO conversation_summaries
			(conversation_id, title, step_count, last_modified_time, workspace_uris, last_user_input_time)
			VALUES (?, 'Talk', 4, '2026-12-06 04:00:00+00:00', '[]', '2026-12-06 03:55:00+00:00')`,
			rootID)

		writeTranscript(t, dataDir, rootID, "transcript.jsonl",
			`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-06T03:55:00Z","content":"<USER_REQUEST>\n看一下截图\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nmeta\n</ADDITIONAL_METADATA>","media":[{"mime_type":"image/png"},{"mime_type":"application/pdf"}]}`,
			`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-06T03:55:01Z","thinking":"secret thoughts","tool_calls":[{"name":"run_command"}]}`,
			`{"step_index":2,"source":"MODEL","type":"GENERIC","created_at":"2026-12-06T03:55:02Z","content":"Command exited with code 0"}`,
			`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-06T03:55:03Z","content":"short...","truncated_fields":["content"]}`,
		)
		writeTranscript(t, dataDir, rootID, "transcript_full.jsonl",
			`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-06T03:55:03Z","content":"完整的最终回复内容"}`,
		)
	})

	a := agy.New(dataDir)
	found, err := a.Discover(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("Discover() = %v, %v", found, err)
	}

	msgs, err := a.Messages(t.Context(), found[0])
	if err != nil {
		t.Fatalf("Messages() = %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2: %+v", len(msgs), msgs)
	}
	if msgs[0].Role != session.User || msgs[0].Text != "看一下截图" || msgs[0].Images != 1 {
		t.Errorf("user message = %+v", msgs[0])
	}
	if msgs[1].Role != session.Assistant || msgs[1].Text != "完整的最终回复内容" {
		t.Errorf("assistant message = %+v", msgs[1])
	}
}

func TestMessagesForEmptySessionWithoutTranscript(t *testing.T) {
	t.Parallel()

	_, dataDir := buildHome(t, schema, func(_, _ string, db *sql.DB) {
		execSQL(t, db, `INSERT INTO conversation_summaries
			(conversation_id, title, step_count, last_modified_time, workspace_uris, last_user_input_time)
			VALUES (?, '', 0, '2026-12-06 04:00:00+00:00', '[]', '2026-12-06 04:00:00+00:00')`,
			emptyID)
	})

	a := agy.New(dataDir)
	found, err := a.Discover(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("Discover() = %v, %v", found, err)
	}
	msgs, err := a.Messages(t.Context(), found[0])
	if err != nil || len(msgs) != 0 {
		t.Errorf("Messages() = %v, %v; want empty nil error", msgs, err)
	}
}

func TestDiscoverWithNoDatabaseYet(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	found, err := agy.New(dir).Discover(t.Context())
	if err != nil || len(found) != 0 {
		t.Errorf("Discover() = %v, %v; want nil", found, err)
	}
}

func TestPreflightAndDeleteValidation(t *testing.T) {
	t.Parallel()

	bad := agy.New("/tmp/wrong-dir", agy.WithRunner(func(context.Context, execx.Command) error {
		t.Error("runner should not execute on invalid home")
		return nil
	}))
	if err := bad.Preflight(); !errors.Is(err, agent.ErrUnusableHome) {
		t.Errorf("Preflight() = %v, want ErrUnusableHome", err)
	}
	if err := bad.Delete(t.Context(), session.Session{ID: rootID}); !errors.Is(err, agent.ErrUnusableHome) {
		t.Errorf("Delete() = %v, want ErrUnusableHome", err)
	}

	good := agy.New("/tmp/u/.gemini/antigravity-cli", agy.WithRunner(func(context.Context, execx.Command) error {
		t.Error("runner should not execute on malformed id")
		return nil
	}))
	if err := good.Preflight(); err != nil {
		t.Errorf("Preflight() on valid suffix = %v", err)
	}
	if err := good.Delete(t.Context(), session.Session{ID: "../bad"}); !errors.Is(err, agent.ErrBadSessionID) {
		t.Errorf("Delete() = %v, want ErrBadSessionID", err)
	}
}

func TestDeleteDelegatesRetriesAndSettlesAgainstDatabase(t *testing.T) {
	t.Parallel()

	userHome, dataDir := buildHome(t, schema, func(_, _ string, db *sql.DB) {
		execSQL(t, db, `INSERT INTO conversation_summaries
			(conversation_id, title, step_count, last_modified_time, workspace_uris, last_user_input_time)
			VALUES (?, 'Talk', 2, '2026-12-06 04:00:00+00:00', '[]', '2026-12-06 04:00:00+00:00')`,
			rootID)
	})

	var (
		mu    sync.Mutex
		calls []execx.Command
	)
	a := agy.New(dataDir, agy.WithRunner(func(_ context.Context, cmd execx.Command) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, cmd)
		if len(calls) == 1 {
			return i18n.Raw("SQLITE_BUSY: database is locked")
		}
		return nil
	}))

	if err := a.Delete(t.Context(), session.Session{ID: rootID}); err != nil {
		t.Fatalf("Delete() = %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("ran %d times, want 2", len(calls))
	}
	if strings.Join(calls[0].Args, " ") != "conversations clean --yes "+rootID {
		t.Errorf("args = %v", calls[0].Args)
	}
	if calls[0].Env["HOME"] != userHome {
		t.Errorf("HOME = %q, want %q", calls[0].Env["HOME"], userHome)
	}
}

func TestCapabilities(t *testing.T) {
	t.Parallel()

	a := agy.New("/tmp/u/.gemini/antigravity-cli")
	if _, ok := any(a).(agent.Archiver); ok {
		t.Error("Antigravity CLI has no archive subcommand, so Archiver must not be implemented")
	}
	meta := a.Meta()
	if meta.EmptyLabel == 0 || meta.OrphanLabel == 0 {
		t.Errorf("expected both EmptyLabel and OrphanLabel set, got %+v", meta)
	}
}
