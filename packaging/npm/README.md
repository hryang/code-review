# `@hryang/cr`

Thin npm wrapper that forwards CLI invocations to the static `cr` Go binary (`CGO_ENABLED=0`).

## Binary Resolution Order

1. `CR_BINARY_PATH` environment variable (if set).
2. `vendor/<goos>_<goarch>/cr` (or `cr.exe` on Windows), populated when publishing platform release artifacts.
3. `bin/cr` (or `bin/cr.exe`).

## Installing the Static Binary Directly

```sh
curl -fsSL https://raw.githubusercontent.com/hryang/code-review/main/scripts/install.sh | sh
cr skill setup
```

See the [repository README](../../README.md) for full documentation, `~/.cr/` state layout, and configuration.
