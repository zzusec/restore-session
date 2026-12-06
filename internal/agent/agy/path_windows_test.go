package agy

import "testing"

func TestPreflightAcceptsWindowsDataDirectoryCase(t *testing.T) {
	if err := New(`C:\Users\me\.Gemini\Antigravity-CLI`).Preflight(); err != nil {
		t.Errorf("Preflight() = %v", err)
	}
}

func TestWindowsDatabaseDSNAndWorkspaceURI(t *testing.T) {
	if got, want := databaseDSN(`C:\Users\me\.gemini\antigravity-cli\conversation_summaries.db`),
		`file:///C:/Users/me/.gemini/antigravity-cli/conversation_summaries.db?mode=ro`; got != want {
		t.Errorf("databaseDSN() = %q, want %q", got, want)
	}
	if got, want := unescapeFileURI(`file:///C:/Users/me/my%20app`), `C:\Users\me\my app`; got != want {
		t.Errorf("unescapeFileURI() = %q, want %q", got, want)
	}
}
