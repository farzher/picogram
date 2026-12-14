# Picogram

- Prefer less code, fewer files, and no new dependencies.
- Minimize RAM use on slow servers. Run at most one Pi process, only on demand.
- No tests, benchmarks, fixtures, harnesses, or CI.
- Verify builds with `build.bat` on Windows or `bash build.sh` elsewhere. Never install or start the service for verification.

## Non-obvious constraints

- Pi can still be working after `agent_end`. Wait for `agent_settled` unless Pi returns `handled`.
- Never replay interrupted jobs: tools may already have changed state. Retry delivery without rerunning Pi.
- Stop the daemon if Pi’s cgroup cleanup fails. The cgroup is not a sandbox.
- Never log the Telegram token or pass it to Pi.
