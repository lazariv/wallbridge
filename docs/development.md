# Development

Go 1.26. `make` builds `bin/wallbridge`, `bin/boxsim` and `bin/mqttcheck`; `make test` runs vet and
every test with the race detector (about a minute).

## Layout

| | |
|---|---|
| `cmd/wallbridge` | the program: config, wiring, the HTTP API |
| `cmd/boxsim` | the box simulator as a program, with a small control API |
| `cmd/mqttcheck` | checks an MQTT login, without printing the password |
| `internal/control` | the decision: allowed current from mode, user maximum, §14a limit, phases, steps. Pure logic. |
| `internal/box` | the OCPP 1.6J central system: sessions, profiles, verification, resume, learning, history |
| `internal/enplus` | decodes the EN+ vendor reports (DataTransfer) |
| `internal/eebus` | the Steuerbox side: EEBus LPC controllable system, failsafe state machine, identity |
| `internal/ha` | Home Assistant: MQTT discovery, state, commands |
| `internal/eventlog` | the control log (`events-YYYY-MM.jsonl`) |
| `internal/boxsim` | a simulated AXIbox, built from the real box's logs and quirks |
| `internal/e2e` | end-to-end tests |
| `deploy` | systemd unit, installer, `ems-switch`, example config |

## Tests

- **Unit tests** for the decision (every combination of mode, limit, phases and steps), the box
  controller (sessions, history, stale sessions), the vendor reports and the EEBus identity.
- **End-to-end tests** run the real bridge code against:
  - the simulated AXIbox (`internal/boxsim`) over a real OCPP-J WebSocket. It has the box's quirks:
    fixed current steps, no resume after 0 A unless restarted, replayed status messages, offline card
    sessions, reboots;
  - an embedded MQTT broker standing in for Home Assistant;
  - a simulated Steuerbox (eebus-go's Energy Guard side), found through an in-memory mDNS. Go's
    zeroconf hangs on macOS, so the tests swap in an in-memory provider.

A change in box behaviour belongs in the simulator first, with a test that fails, then in the bridge.

## The simulator

```bash
bin/boxsim -url ws://127.0.0.1:18887 -report 2s -resume-by restart
curl -X POST '127.0.0.1:7072/plug?phases=3'      # car plugged in; then:
curl -X POST '127.0.0.1:7072/full?on=1'          # car full (climate: /climate?on=1)
curl -X POST '127.0.0.1:7072/tap?tag=a1b2c3d4'   # RFID card
curl -X POST 127.0.0.1:7072/reboot
curl -X POST 127.0.0.1:7072/unplug
curl 127.0.0.1:7072/state
```

`-resume-by` sets what resumes the simulated box after 0 A: `txprofile`, `restart`, `availability` or
`none`. `-min` sets its minimum current, `-id` its station ID.

## Releases

1. Add the version to [CHANGELOG.md](../CHANGELOG.md).
2. Tag and push: `git tag v0.5.0 && git push origin v0.5.0`.
3. The release workflow runs the tests, builds the tarballs (`make dist`) and creates the GitHub
   release with them.

The version comes from the tag (`-X main.version`); `wallbridge -version` prints it.
