# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

docker-logger collects stdout/stderr logs from Docker containers and forwards them to rotated local files and/or remote syslog. It watches for container start/stop events and automatically manages log streams.

## Build and Test Commands

```bash
# build
cd app && go build -o /tmp/docker-logger -ldflags "-X main.revision=dev" && cd ..

# run all tests
go test ./... -count=1

# run tests with race detector
go test -race -timeout=60s ./...

# run a single test
go test -run TestEvents ./app/discovery/

# test coverage
go test -cover ./...

# lint (golangci-lint v2 config)
golangci-lint run

# generate mocks (run from repo root)
go generate ./...

# vendor dependencies
go mod vendor
```

## Architecture

Single-binary Go application in `app/` package (uses `package main`, not a library).

**Control flow**: `main()` → `do()` → `runEventLoop()` which listens on `EventNotif.Channel()` for container events and creates/destroys `LogStreamer` instances. Exits on context cancellation or when events channel is closed (e.g., docker event listener failure). Uses `closeStreamer` helper for resource cleanup.

### Packages

- **`app/`** — entry point, CLI options (`go-flags`), event loop, log writer factory (`makeLogWriters` returns `logWriter, errWriter, error`). Wires discovery events to log streamers. Creates `MultiWriter` combining file (lumberjack) and syslog destinations. Uses `writeNopCloser` wrapper to prevent double-close when syslog writer is shared between log and err MultiWriters.
- **`app/discovery/`** — `EventNotif` watches Docker daemon for container start/stop events via `go-dockerclient`. `NewEventNotif(client, EventNotifOpts)` accepts filtering options via struct. Emits `Event` structs on a channel; closes the channel on listener failure. Subscribes with `Since` taken before the initial scan, so the daemon replays the events fired between the scan and the subscription; snapshot entries are stamped with the container's `Created` time. Handles include/exclude filtering by name lists and regex patterns. Extracts group name from image path.
- **`app/logger/`** — `LogStreamer` attaches to a container's log stream (blocking `Logs()` call in a goroutine). `MultiWriter` fans out writes to multiple `io.WriteCloser` destinations, optionally wrapping in JSON envelope.
- **`app/syslog/`** — platform-specific syslog writer. Build-tagged: real implementation on unix, stub on windows.

### Key Patterns

- **Docker client interface**: `discovery.DockerClient` and `logger.LogClient` are consumer-side interfaces wrapping `go-dockerclient`. Mocks generated with `moq` into `mocks/` subdirectories.
- **LogStreamer lifecycle**: `Go(ctx)` starts streaming in a goroutine, `Close()` cancels context and waits, `Wait()` blocks until the streaming goroutine exits, `Exited()` reports that without blocking, `WaitExit(d)` waits for it up to `d`, a stream that ends by itself releases its context after it has exited, `LastWrite()` gives the second of the last line written (or `Since`, or zero, when nothing was written) from `Go()` on, `Wrote()` tells whether any line was written, `Err()` retrieves the error (if any) after `Wait()` returns. A stream that fails with anything but a daemon refusal (4xx, 501) or a raw TTY stream ("unrecognized stream") is reopened with a 1s–30s backoff, with `Since` set to the second of the last line written (by docker-logger's clock) and an empty `Tail`. A reopen may repeat that second's lines; lines the daemon stamped earlier but had not delivered when the stream dropped are skipped.
- **Resume on restart**: a streamer starts with the last 10 lines, or with `Since` (unix seconds) and a `Tail` of 5000 when set: an empty `Tail` would make the daemon decode the whole log up to `Since`, and lines from `Since` beyond the last 5000 are not read. `runEventLoop` keeps the non-zero `LastWrite()` of each closed or replaced streamer by container ID (`resumePoints`; storing a point prunes the ones stored more than an hour ago, since discovery reports a removed container's `destroy` as a plain stop) and sets it as `Since` on that container's next start, so a restart reads on from the last line written instead of re-reading the tail. A streamer that had written nothing when the stop came and is still following after the drain follows a run that began after the stop, as a replayed stop finds at startup: it leaves its `Since` or, without one, the stop's second, whatever it wrote during the drain; one that ended by itself without writing and had no `Since` leaves no point, so the next start gets the tail; one started from a point passes that point on. It has the limits of a reopen: that second's lines may repeat, lines stamped earlier but undelivered at the close are skipped, and docker-logger's and the daemon's clocks have to roughly agree.
- **Stop drain**: a stop for a streamer that has written nothing waits up to a second (`stopDrainWait`) for its stream to end by itself, as the daemon ends it once a stopped container's log is sent, so a short-lived run keeps its output; a streamer that has written is closed at once, and its next start resumes from the last write.
- **Event reordering**: the docker client delivers each event from its own goroutine and the startup replay repeats events, so `runEventLoop` keeps the start stamp of each mapped streamer. A start for a mapped ID whose streamer has exited replaces it; a start for a running one is a dbl-start but advances the stamp; a stop stamped before the stamp is ignored. Not recovered: a start delivered after the stop of the same run (the streamer exits at once and stays mapped until the container's next event), and a newer start that arrives while the previous run's stream is still ending (unlogged until the next start). The daemon keeps the last 256 events, so a startup interval with more than that still loses the oldest.
- **MultiWriter**: ignores individual write errors unless all writers fail. `Close()` collects errors via `go-multierror`.
- **Container filtering**: supports name lists (`--exclude`/`--include`) and regex patterns (`--exclude-pattern`/`--include-pattern`), mutually exclusive within each group and across groups (e.g., `--include` + `--exclude-pattern` is also invalid).

## Dependencies

- `github.com/fsouza/go-dockerclient` — Docker API client
- `github.com/go-pkgz/lgr` — logging
- `github.com/jessevdk/go-flags` — CLI flags with env var support
- `github.com/pkg/errors` — error wrapping
- `github.com/hashicorp/go-multierror` — error accumulation
- `gopkg.in/natefinch/lumberjack.v2` — log rotation
- Vendored in `vendor/`

## Testing Notes

- Tests use `moq`-generated mocks in `mocks/` subdirectories
- Most `app/` tests use mocks; no live Docker needed. `Test_Do` requires a live Docker daemon but is skipped unless `TEST_DOCKER` env var is set
- Channel-based synchronization preferred over `time.Sleep` for race-free tests; use `require.Eventually` with condition checks for async operations
- Uses `t.TempDir()` for temporary files and `t.Context()` for test contexts
- Sentinel event technique: send a known event after the one being tested, wait for it via `require.Eventually` to confirm both events were processed
