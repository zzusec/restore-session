// Package agy manages Google Antigravity CLI (agy) session history.
//
// Layout under ~/.gemini/antigravity-cli:
//
//	conversation_summaries.db                             session index and FTS
//	conversations/<uuid>.db                               per-session step store
//	annotations/<uuid>.pbtxt                              user titles / flags
//	brain/<uuid>/.system_generated/logs/transcript.jsonl  compact turn log
//
// Listing reads conversation_summaries.db in read-only mode and enriches
// entries from annotations and transcript headers without touching running
// language-server state. Deletion is delegated to `agy conversations clean`,
// which updates both the per-session files and the shared summary index while
// leaving user artifacts under brain/ intact.
package agy

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/zzusec/restore-session/internal/agent"
	"github.com/zzusec/restore-session/internal/execx"
	"github.com/zzusec/restore-session/internal/i18n"
	"github.com/zzusec/restore-session/internal/session"
)

// Identity and layout.
const (
	ID     = "agy"
	Label  = "Antigravity"
	Binary = "agy"

	ParentDirName = ".gemini"
	DataDirName   = "antigravity-cli"

	summariesDB      = "conversation_summaries.db"
	conversationsDir = "conversations"
	annotationsDir   = "annotations"
	brainDir         = "brain"
)

var sessionID = regexp.MustCompile(
	`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`,
)

var retryable = regexp.MustCompile(
	`(?i)database (?:is|table is) locked|SQLITE_BUSY`,
)

var retryDelays = []time.Duration{300 * time.Millisecond, time.Second, 2500 * time.Millisecond}

const retryJitter = 250 * time.Millisecond

var _ agent.Agent = (*Agent)(nil)

// Agent is the Antigravity CLI session store.
type Agent struct {
	home      string
	userHome  string
	run       execx.Runner
	installed func() bool
}

// Option adjusts an agent, for tests that stand in for the agy command or
// override userHome for project inference.
type Option func(*Agent)

// WithRunner sends mutations to run rather than the real agy command, and
// treats the command as installed.
func WithRunner(run execx.Runner) Option {
	return func(a *Agent) {
		a.run = run
		a.installed = func() bool { return true }
	}
}

// WithUserHome names the user home directory sessions are matched against when
// inferring project names for sessions started from ~.
func WithUserHome(home string) Option {
	return func(a *Agent) {
		if home != "" {
			a.userHome = home
		}
	}
}

// New returns the Antigravity CLI agent for home, or for DefaultHome() when
// home is empty.
func New(home string, opts ...Option) *Agent {
	a := &Agent{home: agent.Resolve(home, DefaultHome), run: execx.Run}
	a.userHome = inferUserHome(a.home)
	for _, opt := range opts {
		opt(a)
	}
	if a.installed == nil {
		a.installed = func() bool { return execx.Available(Binary) }
	}
	return a
}

func inferUserHome(dataHome string) string {
	if hasDataDirSuffix(dataHome) {
		return filepath.Dir(filepath.Dir(filepath.Clean(dataHome)))
	}
	return agent.UserHome(dataHome)
}

// DefaultHome is where Antigravity CLI stores its local state.
func DefaultHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(ParentDirName, DataDirName)
	}
	return filepath.Join(home, ParentDirName, DataDirName)
}

// CommandEnv returns the environment overrides needed so an external `agy`
// invocation targets dataHome. When dataHome is already DefaultHome(), nil is
// returned so wrappers that rely on the real $HOME to locate their vendor
// binaries keep working untouched.
func CommandEnv(dataHome string) map[string]string {
	cleaned := filepath.Clean(dataHome)
	if cleaned == filepath.Clean(DefaultHome()) {
		return nil
	}
	parentHome := filepath.Dir(filepath.Dir(cleaned))
	return map[string]string{
		"HOME":        parentHome,
		"USERPROFILE": parentHome,
	}
}

// Meta describes Antigravity CLI to the interface.
func (a *Agent) Meta() agent.Meta {
	return agent.Meta{
		ID:              ID,
		Label:           Label,
		Reply:           Label,
		Shortcut:        'a',
		Home:            a.home,
		DefaultClient:   "cli",
		EmptyLabel:      i18n.EmptySessions,
		OrphanLabel:     i18n.OrphanSessions,
		BulkConcurrency: 4,
	}
}

// Preflight refuses a directory the agy CLI could never be pointed at. Because
// agy resolves <HOME>/.gemini/antigravity-cli, any override must end with those
// two segments so mutations act on the same tree that Discover read.
func (a *Agent) Preflight() error {
	if !hasDataDirSuffix(a.home) {
		return i18n.Wrap(agent.ErrUnusableHome, i18n.AgyHomeNotDataDir, i18n.Args{
			"agent": Label, "path": a.home,
		})
	}
	return nil
}

// Writable reports whether the agy CLI is available on PATH.
func (a *Agent) Writable() bool { return a.installed() }

func (a *Agent) database() string { return filepath.Join(a.home, summariesDB) }

func (a *Agent) sessionDB(id string) string {
	return filepath.Join(a.home, conversationsDir, id+".db")
}

func (a *Agent) annotationFile(id string) string {
	return filepath.Join(a.home, annotationsDir, id+".pbtxt")
}

func (a *Agent) transcriptFile(id string) string {
	return filepath.Join(a.home, brainDir, id, ".system_generated", "logs", "transcript.jsonl")
}

func (a *Agent) fullTranscriptFile(id string) string {
	return filepath.Join(a.home, brainDir, id, ".system_generated", "logs", "transcript_full.jsonl")
}

// Discover reads every conversation recorded in conversation_summaries.db.
func (a *Agent) Discover(ctx context.Context) ([]session.Session, error) {
	if _, err := os.Stat(a.database()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, i18n.Wrap(err, i18n.UnexpectedError, i18n.Args{"error": err})
	}

	db, err := openDB(a.database())
	if err != nil {
		return nil, i18n.Wrap(err, i18n.UnexpectedError, i18n.Args{"error": err})
	}
	defer db.Close()

	result, err := db.QueryContext(ctx, "SELECT * FROM conversation_summaries")
	if err != nil {
		return nil, i18n.Wrap(err, i18n.UnexpectedError, i18n.Args{"error": err})
	}
	records, err := rows(result)
	result.Close()
	if err != nil {
		return nil, i18n.Wrap(err, i18n.UnexpectedError, i18n.Args{"error": err})
	}

	parents := parentLinks(ctx, db)
	ftsArchived := archivedSet(ctx, db)

	found := make([]session.Session, 0, len(records))
	for _, record := range records {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if s, ok := a.load(record, parents, ftsArchived); ok {
			found = append(found, s)
		}
	}

	session.SortByRecency(found)
	return found, nil
}

func (a *Agent) load(
	record row, parents map[string]string, ftsArchived map[string]bool,
) (session.Session, bool) {
	id := record.text("conversation_id")
	if !sessionID.MatchString(id) {
		return session.Session{}, false
	}

	annTitle, annArchived := readAnnotation(a.annotationFile(id))
	title := annTitle
	if title == "" {
		title = record.text("title")
	}
	if title == "" {
		title = record.text("preview")
	}

	parent := record.text("parent_conversation_id")
	if parent == "" {
		parent = parents[id]
	}
	agentName := record.text("agent_name")
	nestingDepth := record.integer("nesting_depth")
	sideThread := parent != "" || nestingDepth > 0 || agentName != ""

	client := "cli"
	if sideThread {
		if agentName != "" {
			client = "subagent:" + agentName
		} else {
			client = "subagent"
		}
	}

	workspaces := parseWorkspaceURIs(record.text("workspace_uris"))
	cwd := ""
	var workspaceSignals map[string]int
	for i, ws := range workspaces {
		if i == 0 {
			cwd = ws
		}
		if !agent.IsHomeOrEmpty(ws, a.userHome) {
			if agent.IsHomeOrEmpty(cwd, a.userHome) {
				cwd = ws
			}
			if workspaceSignals == nil {
				workspaceSignals = make(map[string]int)
			}
			workspaceSignals[ws] += 2
		}
	}

	needProject := agent.IsHomeOrEmpty(cwd, a.userHome)
	head := scanTranscript(a.transcriptFile(id), a.userHome, title == "", needProject)
	if title == "" {
		title = head.firstUser
	}

	project := ""
	if needProject {
		signals := head.signals
		for k, v := range workspaceSignals {
			if signals == nil {
				signals = make(map[string]int)
			}
			signals[k] += v
		}
		if len(signals) > 0 {
			project = agent.InferProject(a.userHome, signals)
		}
	}

	convPath := a.sessionDB(id)
	var size int64
	var fileMod time.Time
	if info, err := os.Stat(convPath); err == nil && info.Mode().IsRegular() {
		size = info.Size()
		fileMod = info.ModTime()
	} else if info, err := os.Stat(a.transcriptFile(id)); err == nil && info.Mode().IsRegular() {
		convPath = a.transcriptFile(id)
		size = info.Size()
		fileMod = info.ModTime()
	}

	updated := record.moment("last_modified_time")
	if updated.IsZero() {
		updated = fileMod
	}
	created := head.created
	if created.IsZero() {
		created = record.moment("last_user_input_time")
	}
	if created.IsZero() {
		created = updated
	}
	if updated.IsZero() {
		updated = created
	}

	stepCount := record.integer("step_count")
	empty := !sideThread && stepCount == 0 && head.firstUser == "" && title == ""

	return session.Session{
		Agent:      ID,
		Path:       convPath,
		ID:         id,
		Title:      session.Condense(title, session.MaxTitleChars),
		Client:     client,
		UpdatedAt:  updated,
		CreatedAt:  created,
		Size:       size,
		Archived:   annArchived || ftsArchived[id],
		Noise:      empty,
		SideThread: sideThread,
		Parent:     parent,
		Cwd:        cwd,
		Project:    project,
	}, true
}

// Messages reads the human-facing turns of a session.
func (a *Agent) Messages(ctx context.Context, s session.Session) ([]session.Message, error) {
	if !sessionID.MatchString(s.ID) {
		return nil, i18n.Wrap(agent.ErrBadSessionID, i18n.AgyBadSessionID, i18n.Args{
			"session_id": s.ID,
		})
	}
	compact := a.transcriptFile(s.ID)
	found, err := readMessages(ctx, compact, a.fullTranscriptFile(s.ID))
	if err == nil {
		return found, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		// An unopened 0-step session has no transcript yet: empty conversation,
		// not a read failure, provided the session itself still exists.
		if a.present(ctx, s.ID) {
			return nil, nil
		}
		return nil, i18n.Wrap(err, i18n.SessionFileMissing)
	}
	return nil, i18n.Wrap(err, i18n.UnexpectedError, i18n.Args{"error": err})
}

// Delete delegates session removal to `agy conversations clean --yes <id>`.
func (a *Agent) Delete(ctx context.Context, s session.Session) error {
	if err := a.Preflight(); err != nil {
		return err
	}
	if !sessionID.MatchString(s.ID) {
		return i18n.Wrap(agent.ErrBadSessionID, i18n.AgyBadSessionID, i18n.Args{
			"session_id": s.ID,
		})
	}

	var err error
	env := CommandEnv(a.home)
	for attempt := 0; attempt <= len(retryDelays); attempt++ {
		if attempt > 0 {
			delay := retryDelays[attempt-1] + rand.N(retryJitter)
			if err := sleep(ctx, delay); err != nil {
				return err
			}
		}
		err = a.run(ctx, execx.Command{
			Name:  Binary,
			Args:  []string{"conversations", "clean", "--yes", s.ID},
			Env:   env,
			Label: Label,
		})
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return err
		case !a.present(ctx, s.ID):
			return nil
		case !retryable.MatchString(err.Error()):
			return err
		}
	}
	return err
}

func (a *Agent) present(ctx context.Context, id string) bool {
	db, err := openDB(a.database())
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	defer db.Close()

	var found int
	err = db.QueryRowContext(ctx,
		"SELECT 1 FROM conversation_summaries WHERE conversation_id = ?", id,
	).Scan(&found)
	return !errors.Is(err, sql.ErrNoRows)
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
