# Graceful drain for Bee

A Bee stops cleanly when its process context ends (SIGINT/SIGTERM/SIGHUP or a
closing stdin under `--stop-with-parent`):

1. It stops taking new work and tells Hive the device is draining.
2. It keeps its tunnel and its in-flight work alive until that work finishes,
   bounded by `drainTimeout` (5 minutes).
3. While waiting, the local control interface can cancel draining
   (`PUT /v1/drain {"draining": false}`) and the Bee resumes taking work.
4. When there is no in-flight work left (or the deadline passes), it closes
   the Hive connection with a close frame naming the reason and exits.

## State machine (Bee)

States are owned by `agent.drainController`, exposed through `runStatus`:

```
running --(stop signal / PUT draining=true)--> draining
draining --(PUT draining=false)--> running
draining --(active work == 0)--> stopping(CloseDrained) --> exit
draining --(drainTimeout)--> stopping(CloseStopping) --> exit
```

`generation` increments on every state change so a stale wait loop can never
close a Bee that was resumed. `stopping` is terminal.

In-flight work counted while draining:

- Every stream served by the tunnel: AI egress streams and residential egress
  streams (`egressConfig.activeStreamCount`).
- Running Agent review tasks (`reviewWorker.active`).

New work is refused locally as well as by Hive:

- `egressConfig.serveStream` rejects a non-lease stream while draining and
  resets the refused stream, so the caller can tell it apart from a normal
  close. A residential stream keeps running or is admitted only on a lease
  this Bee had admitted when the drain began (a snapshot taken at the
  transition), so a lease first seen after draining started cannot extend
  shutdown and no Hive clock comparison is needed.
- `reviewWorker` stops claiming while draining and leaves a task that it
  received in the race window unreported for Hive to reclaim.

## Bee <-> Hive protocol (backward compatible)

- `X-Bee-Controls` gains `drain` (the Bee supports reporting its drain state).
- `X-Bee-Draining: 1` on the connect request says the Bee is already draining
  when it (re)connects, so a reconnect never looks like fresh supply.
- `X-Bee-Drain-Seq` and `X-Bee-Drain-Run` (with `X-Bee-Draining`) and `"seq"`
  and `"run"` in the PUT body carry the sequence and process identity of the
  state being reported. Every Bee transition increments the sequence; a
  reconnect handshake carries the snapshot for the same process run, and a new
  Bee process starts a new run with sequence 1. Hive ignores a report from
  another run, and within a run ignores a sequence at or below the one it
  already accepted, so a delayed PUT cannot cross a restart, undo a later
  transition, or undo a reconnect. A handshake whose sequence predates a local
  transition cannot confirm the current state, so the latest state is still
  reported. An older Bee omits both and still applies.
- `PUT /api/bee/drain` with device auth and body
  `{"draining": true|false, "seq": N, "run": "..."}` updates the live
  connection's flag and returns the effective state, even for stale reports.
  Bee retries until the returned run, sequence and flag match. An older
  Hive (404/405) is accepted as unsupported and does not affect local drain.
- Close codes: `CloseDrained = 4004` for a completed drain; `CloseStopping`
  (4001) stays for a forced stop (including a drain timeout).

## Supervisors

A graceful stop can take `drainTimeout` (default 5m) plus a 2s report grace,
a 1s close handshake and up to 7s for review cleanup. A Bee process that never
completed a Hive handshake, and has none in progress, skips the report grace,
since Hive holds no connection its report could change. Supervisors must allow
that whole budget:

- The desktop app passes `--drain-timeout 10s` and allows 25s before killing Bee.
- Linux `install-handoff` waits for the verified worker's configured
  `--drain-timeout` (default 5m; menu and `start` workers use the default)
  plus the 2s report grace, 1s close handshake, 7s review cleanup and 5s margin.
- The systemd unit sets `KillMode=mixed` so the initial stop signal reaches
  Bee alone while review children keep running, and `TimeoutStopSec=330`.
  Managed service inspection also accepts units from an older installer that
  lack either directive and prompts the user to rerun `install.sh`; when
  present they must be exactly `mixed` and `330`.
- Review CLIs run in a session of their own (`withoutTerminal`), so terminal
  Ctrl-C or hangup reaches Bee alone while a drain waits for them; cancelling
  the review context at the drain deadline kills the CLI process group.
  On exit Bee allows 5s for cleanup commands and result delivery, then
  cancels them and allows another 2s for workers to return.

## Hive behaviour

Each live `beeConnection` has a `draining` flag under `bees.mu`. While draining:

- Subscription and dynamic account candidates are refused with
  `device_draining` (`credentialCandidates`, `candidateSupplies`).
- Official API keys are not offered (`officialAPISnapshot`).
- Agent review claims are refused and the Bee is not counted as an online
  executor or announced.
- Residential egress offers hide the seller (`Service.Sellers()` filters
  `Seller.Draining`), but the connection stays online for `sweep()` so
  already-issued leases keep running and settle normally. `EgressDial` keeps
  serving existing leases.
- Supply status reports `device_draining` for the device.

Resuming clears the flag and the regular dispatch paths pick the device up
again. If the connection ends, the existing cleanup removes the live entry;
its close code or transport error is recorded as before with an `exit_kind`
field for future provider reliability scoring (graceful drain vs. stopped vs.
stalled vs. transport loss).

## Deferred

- Residential ByteCap state sync between Bee and Hive (the error frame and
  pre-CONNECT 200 delay described in the proxy test report) is not part of this
  change.
