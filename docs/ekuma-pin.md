# Ekuma pin

| Field | Value |
| --- | --- |
| Module | `github.com/hajimehoshi/ekuma` |
| Version | `v0.6.0` (release tag) |
| Commit | `f1a8b4b8873e17caba8e8cf27f3c1f7623800505` |
| Tagged | 2026-12-20 06:39 UTC |
| Go | Ekuma requires `go 1.27`; built and tested with go1.27.5 linux/amd64 |

Ekuma's own `go.mod` requires `github.com/ebitengine/purego`. Only the `intl` package and the darwin and android locale files import it. ajar does not import `ekuma/intl`, so purego is never compiled on Linux. It shows up in `go.sum` only as part of the module graph.

To move the pin, change the version in `go.mod`, update this file, rerun `go run ./spike/m0probe` and the test suite, and note any behaviour change in `docs/DECISIONS.md`.
