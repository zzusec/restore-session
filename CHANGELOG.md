# Changelog

## v0.10.0 - 2026-12-06

### Added
- Support Google Antigravity CLI (`agy`) session browsing, search, project inference, empty/orphan session cleanup, and one-key resume (`agy --resume <id>`).
- Add `--agy-home` option (defaults to `~/.gemini/antigravity-cli`).
- Restore working directory (`s.Cwd`) before handing off terminal on session resume when available.

### Fixed
- Merge Codex continuation rollout shards sharing the same session ID so large paginated conversations appear once with combined byte size.

## v0.9.0 - 2026-09-16

### Added
- Infer project ownership from session command/transcript paths when launched from `$HOME`.
