# Ekuma pin

| Field | Value |
| --- | --- |
| Module | `github.com/hajimehoshi/ekuma` |
| Version | `v0.6.0` (release tag) |
| Commit | `f1a8b4b8873e17caba8e8cf27f3c1f7623800505` |
| Tagged | 2026-12-20 06:39 UTC |
| Go | Ekuma requires `go 1.27`; built and tested with go1.27.5 linux/amd64 |

Ekuma's own `go.mod` requires `github.com/ebitengine/purego`. Only `ekuma/intl` uses it, through its darwin and android locale detection. ajar imports `ekuma/intl` only in the opt-in package `platform/intl`. That is why `go.mod` lists purego as `// indirect`. It is compiled only into darwin and android programs that import `platform/intl`. A test (`TestDefaultGraphExcludesIntl`) checks that no other ajar package depends on `ekuma/intl` or purego.

To move the pin, change the version in `go.mod`, update this file, rerun `go run ./spike/m0probe` and the test suite, and note any behaviour change in `docs/DECISIONS.md`.
