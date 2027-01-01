# Contributing to Nexus Dispatch

Thanks for your interest in contributing to NXD! This guide will help you get started.

## Before your first commit

NXD is a public repo. Two foot-guns to avoid:

1. **Use a personal commit identity, not a work email.** Run `git config user.email <personal-email>` and `git config user.name <name>` in your clone. Commit author lives in git forever and is searchable.
2. **Run `bash scripts/check-leaks.sh` before pushing.** It blocks merge if private terms (client names, internal hostnames, personal `$HOME` paths) slip in. Add new forbidden terms to the script as you discover them — never relax the existing ones.

## Development Setup

### macOS / Linux

```bash
# Clone
git clone https://github.com/tzone85/nexus-dispatch.git
cd nexus-dispatch

# Build
make build

# Install locally
make install

# Run tests
make test

# Run linter
make lint
```

### Windows (native PowerShell)

```powershell
git clone https://github.com/tzone85/nexus-dispatch.git
cd nexus-dispatch

# Build to %USERPROFILE%\.local\bin\nxd.exe (matches the Unix layout when
# WSL2 shares your home dir). Adjust the output path if you prefer
# %GOPATH%\bin.
go build -o "$env:USERPROFILE\.local\bin\nxd.exe" ./cmd/nxd
go test ./...
```

The `Makefile` is bash-only — use the `go` commands above on native Windows
shells, or run `make` inside WSL2.

### Cross-compiling a Windows binary from macOS / Linux

```bash
GOOS=windows GOARCH=amd64 go build -o dist/nxd.exe ./cmd/nxd
```

The resulting `.exe` is a valid PE32+ binary; copy it onto a Windows host or
launch it through WSL's `/mnt/c/...` mount.

### Prerequisites

- Go 1.26+
- SQLite (via `mattn/go-sqlite3` — requires cgo)
- tmux (for agent session management)
- Ollama (for local LLM inference) — or configure cloud providers

## Running Tests

```bash
# All tests with race detection
go test -race -count=1 ./...

# Specific package
go test ./internal/engine/ -v

# With coverage
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out
```

## Code Style

- Follow standard Go conventions (`gofmt`, `go vet`)
- Use `golangci-lint` for linting
- Keep functions small and focused
- Write table-driven tests where possible
- Document exported types and functions

## Commit Messages

Follow conventional commits:

```
feat: add Bayesian adaptive routing
fix: prevent hallucination pass-through in QA
test: boost engine coverage to 72%
docs: update architecture overview
refactor: extract monitor polling into separate goroutine
chore: update dependencies
```

## Pull Request Process

1. Fork the repository
2. Create a feature branch (`feat/my-feature` or `fix/my-bug`)
3. Keep each PR focused and **at most 20 changed files** — break larger work into smaller, independently reviewable PRs
4. Write tests for your changes
5. Ensure all tests pass: `make test`
6. Ensure linting passes: `make lint`
7. Submit a PR with a clear description

### PR Checklist

- [ ] **≤ 20 changed files** (larger efforts split into focused chunks)
- [ ] Tests added/updated
- [ ] Documentation updated (if applicable)
- [ ] No new linting warnings
- [ ] Commit messages follow conventional format
- [ ] PR description explains the "why"

## Architecture Overview

See [docs/guides/architecture.md](docs/guides/architecture.md) for the full architecture guide.

Key packages:
- `internal/engine/` — Core orchestration (planner, dispatcher, monitor, reviewer, QA, merger)
- `internal/llm/` — LLM provider abstraction (Ollama, Anthropic, OpenAI, Google)
- `internal/state/` — Event-sourced state management
- `internal/routing/` — Bayesian adaptive agent routing
- `internal/runtime/` — Agent session management (Aider, Claude Code, Codex, Gemma)

## Reporting Issues

- Use GitHub Issues for bug reports and feature requests
- Include: Go version, OS, NXD version, steps to reproduce, expected vs actual behavior
- For security issues, email security@tzone85.dev (do not use public issues)

## License

By contributing, you agree that your contributions will be licensed under the project's Apache 2.0 License.
