# Changelog

## 0.4.2 (2026-11-28)

- EEBus: no more data race with the Steuerbox's writes. eebus-go hands out limit data that shares
  memory with its own, and applies a write in whichever goroutine approves last (LPC and LPP both
  approve every write). The bridge now holds one lock around every read of that data and every
  approval it gives, so its reads are ordered before the writes that follow. It also no longer reads
  the limit right after approving (it could see the old value there); the read after the write,
  on DataUpdateLimit, is the one that counts, as it already was. A denied write no longer restarts
  the running limit's duration.
- Open-source release: module path `github.com/lazariv/wallbridge`, documentation in `docs/`, MIT
  license, CI and release workflows, `make dist`.
- `wallbridge -eebus-new-identity <dir>` creates an EEBus certificate and key, and prints the SKI.
- `install.sh` works from a release folder: any binary name, keeps an existing config, installs the
  example config on a first install.

## 0.4.1 (2026-11-28)

- A session the box ended without a matching stop is dropped, so the next plug-in starts charging
  again. Cases: a newer StopTransaction under another ID, Preparing or Available after the session's
  start, a rejected RemoteStop. Ended IDs are never taken over again from MeterValues.

## 0.4.0 (2026-11-27)

- Session history: the last 20 sessions in `state.json` (box clock, box energy register), rebuilt from
  the control log on the first start. Home Assistant: `sensor.wallbox_session_energy` and
  `sensor.wallbox_last_session` with the list as attributes.

## 0.3.3 (2026-11-27)

- Car state and pilot are cleared on Available: the box sends no pilot report without a car.

## 0.3.2 (2026-11-26)

- Home Assistant templates use `.get()` for optional fields (no template warnings).

## 0.3.1 (2026-11-22)

- The box's current steps are learned from its reports.
- `box.resume_method` in the config; `restart` for the AXIbox.
- The simulator reconnects after 1–2 s, like the real box.

## 0.3.0 (2026-11-22)

Fixes from the first test with the real box:

- A card stop is never mistaken for a pause to resume; each profile is verified once.
- Current steps (`box.current_steps`, default 8/10/13/16 A).
- A known `restart` resume runs at once.
- No session start in the first 5 s after a connect; stale StatusNotifications are ignored.
- TriggerMessage MeterValues after each profile.
- Sessions the box started offline with a card are accepted.

## 0.2.4 (2026-11-11)

- After a bridge restart during a session, the running session is taken over from the box's reports,
  and limits go out as a TxProfile for it.

## 0.2.3 (2026-11-11)

- Once a TxProfile was needed for a session, every later limit for it is a TxProfile too: in OCPP 1.6
  it outranks the default profile.

## 0.2.2 (2026-11-11)

- `ocpp.trace` logs every OCPP message.

## 0.2.0 (2026-11-11)

- First version: OCPP 1.6J central system, decision logic, verification by the pilot report, resume
  ladder, Home Assistant over MQTT, EEBus LPC, control log, box simulator and end-to-end tests.
