# AGENTS.md

Guidelines for contributors and coding agents working in `BlackbirdWorks/gopowerwall`.

## Documentation

- `README.md` is a concise user guide for human readers covering connection modes, installation, CLI quick start, proxy highlights, and Go library usage.
- `ARCHITECTURE.md` holds deeper technical documentation: transport failover, upstream `pypowerwall` parity notes, `GET /event` inference logic, `/stream` SSE details, proxy route surface, and the full `PW_*` environment variable table. Put deep internals and agent/maintainer reference material in `ARCHITECTURE.md` rather than expanding `README.md`.

## Conventions

See `.agent/rules/workspace.md` for full repository coding and testing rules:

- Tests must be table-driven.
- All code must pass `make lint` and unit/integration test suites.
- Use sentinel errors and pull `log/slog` loggers from context.
- Keep common helpers under `pkgs/`.
- Avoid `nolint` suppressions unless no other fix is available.
