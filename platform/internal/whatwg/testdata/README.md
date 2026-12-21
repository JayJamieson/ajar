<!-- SPDX-License-Identifier: BSD-3-Clause -->
# web-platform-tests URL data

These files are copied unchanged from [web-platform-tests](https://github.com/web-platform-tests/wpt) at commit `d581171fe9abf74946bfce26e7ca9320bbd99040` (2026-12-20). They are under the 3-Clause BSD License, whose text is in `LICENSE-wpt.md`. The JSON files carry no SPDX header, because JSON has no comments.

| File | Upstream path | SHA-256 |
| --- | --- | --- |
| `urltestdata.json` | `url/resources/urltestdata.json` | `3a3b289969b327a7801c62cc05001a441bb4b8acd64ef33c4b8b761f04640af3` |
| `setters_tests.json` | `url/resources/setters_tests.json` | `662918385b1998218f8bf3df324662bb61d3efa1d74f65b4777579f410126972` |
| `IdnaTestV2.json` | `url/resources/IdnaTestV2.json` | `84de621e5239676e59e5a3e68ef3e2b1acde9da5480a633d2ef446ef03238b76` |

`known_failures.json` is ajar's own file. It lists the cases ajar's parser fails, which `wpt_test.go` skips; a listed case that passes fails the test. To regenerate it, run `go test ./platform/internal/whatwg -run WPT -update-known-failures`.

To update the data, copy the three files from a newer commit, update this README, and regenerate the known failures.
