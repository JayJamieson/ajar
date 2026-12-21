---
paths:
  - "platform/**"
---

# platform

## Installers

- `Core()` runs `Console`, `Timers`, `Encoding`, `StructuredClone`, `Performance`, `Crypto` and `URL`. `performance.now()` counts from when its installer ran.
- `Console` maps `log` and `info` to Info, `warn` to Warn, `error` to Error and `debug` to Debug on the sandbox's logger, and reports each line as a `Host.Effect` named `console.<level>`.
- `DTS()` declares what `Core` installs. A test compares the declared names with what `Core` adds to a bare VM, so update both together.

## URL

- `URL` and `URLSearchParams` are a Go port of the WHATWG URL state machine in `platform/internal/whatwg`. They do not use `net/url`.
- Hostnames go through `golang.org/x/net/idna` with the URL Standard's "domain to ASCII" options: UTS #46, `CheckHyphens=false`, `CheckBidi=true`, `CheckJoiners=true`, `UseSTD3ASCIIRules=false`, `Transitional_Processing=false` and `VerifyDnsLength=false`.
- `TestWPT` runs every case in the web-platform-tests data under `testdata/`. The 785 cases ajar fails are listed in `testdata/known_failures.json` and skipped. A listed case that passes, or one missing from the data, fails the test. So a parser change that fixes a case fails until you regenerate the list with `go test ./platform/internal/whatwg -run WPT -update-known-failures`.
- Every known failure is a hostname that `x/net/idna` rejects and WPT expects to pass: `xn--` labels that are not valid Punycode, `xn--` labels whose decoded form breaks a UTS #46 rule, and 16 plane-3 code points, probably from a Unicode version difference. None comes from the state machine. The stricter `idna` behaviour is intended.
- `testdata/README.md` says how to update the WPT data.
- Some editors turn `\u` escapes into literal characters, byte-order marks included. Check Go and JSON test data byte for byte after editing it.

## Other globals

- `TextDecoder` is UTF-8 only.
- Ekuma has no `DOMException`. An error the web raises as a `DOMException` is an `Error` with the `DOMException`'s name, such as `InvalidCharacterError` or `DataCloneError`.
- `structuredClone` is written in JavaScript, because Ekuma's Go API cannot enumerate an object's keys. It clones primitives, plain objects and arrays, `Date`, `RegExp`, `Map`, `Set`, `ArrayBuffer`, typed arrays, `DataView`, errors and primitive wrappers, and keeps shared and cyclic references. It does not support the `transfer` option.

## Intl

- `platform/intl` is the only package that imports `ekuma/intl`. Importing it turns `Intl` on in every VM in the program, because Ekuma has no per-VM switch. `intl.Install(locale)` sets one sandbox's default locale.
- `TestDefaultGraphExcludesIntl` fails if `sandbox`, `platform`, `clock`, `source` or `limits` depends on `ekuma/intl` or `purego`. Keep `Intl` out of `Core`.
