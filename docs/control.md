# How wallbridge controls the box

The decision is pure logic (`internal/control`). The OCPP side (`internal/box`) carries it out and
checks the result against what the box reports.

## The allowed current

```
allowed = min(box max, user maximum, §14a limit ÷ (voltage × phases))   in whole amps, rounded down
          then rounded down to the box's current steps
          below the box minimum → 0 A (pause)
```

- **The §14a limit** comes from the Steuerbox ([eebus.md](eebus.md)), or from `/api/test/gridlimit` in
  tests. While it is active, Home Assistant and the API can lower the current, but not raise it.
- **Phases** are measured per session from the box's currents; the highest number seen counts. Until
  then `assume_phases` (3) is used: the safe side for any car.
  - 4.2 kW on a 2-phase car: 9 A, rounded to the box's step 8 A (3.7 kW).
  - 4.2 kW on a 3-phase car: 6 A, below the box's minimum of 8 A, so the car pauses. §14a accepts "the
    next technically possible value", and for this box that is 0.
- **Current steps:** the AXIbox sets only 8, 10, 13 and 16 A. A request between two steps is rounded
  down, and the bridge then expects exactly that step.
  - It also **learns** steps from the box's reports (`steps_seen` / `steps_not` in `state.json`; the list
    in use is `steps` in `/api/state`). If a new setting moves the pilot to a lower value that isn't 0,
    that value is a step, and every whole amp between it and the request is not. A wrong or missing
    list corrects itself.
- **Mode** `off` offers 0 A. `fast` offers the allowed maximum.
- **A full car keeps its session and the pilot on**, so the car can heat or cool from the grid at any
  time.

## Sending and checking

- Limits go to the box as a **TxDefaultProfile** (stack level 5). If the session needed a TxProfile to
  resume, every later limit for that session goes out as a TxProfile too: in OCPP 1.6 a TxProfile
  outranks the default profile.
- **Every change is checked** against the pilot current the box reports in its vendor message
  `cpChargingParameterRpt`, not against MeterValues. The AXIbox's `Current.Offered` always says 16 A.
  - The check uses a report from at least 15 s after the box accepted the profile.
  - A few seconds after each change the bridge asks for fresh values (TriggerMessage MeterValues),
    because the box sometimes reports only every 90 s.
  - Pilot too high: send again. Still too high under a §14a limit: **stop the session** (§14a has
    priority over charging).
  - Pilot lower but not 0: accepted, and learned as a step (see above).
  - Pilot unchanged: one resend, then accepted without learning.
- After every (re)connect or box reboot the current limit is sent again at once.

## Resuming after a pause

The AXIbox keeps the pilot at 0 after a 0 A pause, even when it accepts a higher current later. It
resumes **only with a new session**. The bridge knows four methods:

1. `resend`: send the higher current again;
2. `txprofile`: a TxProfile for the running session;
3. `availability`: ChangeAvailability Inoperative, then Operative;
4. `restart`: RemoteStopTransaction, then RemoteStartTransaction while the car stays plugged in.

With `box.resume_method: ""` it tries them in this order and remembers which one worked in `state.json`.
Once `restart` is known (or configured, as for the AXIbox), a resume does it at once: the default
profile with the new current first, then RemoteStop + RemoteStart, about 20 s in total. If nothing
works, the `problem` field says "unplug and plug in again".

Only a pilot drop to 0 that the bridge caused starts a resume. A drop by an RFID card or by the end of
a session doesn't.

## Sessions

- **Plug-in:** in mode `fast` the bridge starts a session by RemoteStartTransaction when the box reports
  Preparing.
- **Cards:** only `allowed_tags` may start or stop. A tap during a session ends it. The bridge then
  doesn't start again until you unplug, or until a start from Home Assistant or the API. That's also
  true if one of its own restarts was running.
- **Sessions the bridge didn't see start** (the box started one with a card from its own list while the
  bridge was away) are accepted afterwards. Refusing them would only stop the car.
- **Bridge restart during a session:** the bridge takes over the running session from the transaction
  ID in the box's reports (`session_adopted`).
- **Reconnect and boot:** the box first replays queued status messages, some of them days old. The
  bridge starts no session during the first 5 s after a connect and ignores a status stamped earlier
  than the last one it applied (`status_stale`).
- **Sessions the box ended without telling us** are dropped (0.4.1):
  - A StopTransaction under another ID than ours, but newer than our session's start, ends ours. The
    box did this after its StartTransaction met a freshly restarted bridge: it kept its own local ID.
    An older one is a replay from the box's queue and is ignored.
  - Preparing or Available, stamped after our session's start, means there is no session: it's
    dropped (history: partial), and the plug-in gets its RemoteStart.
  - A RemoteStop the box rejects means it has no such session: dropped as well.
  - An ended session's ID is never taken over again from MeterValues; the box keeps tagging them with
    it.
- **History:** the last 20 sessions, with start and end from the box's clock and kWh from the box's
  energy register (StartTransaction `meterStart` → StopTransaction `meterStop`). "auto" means the
  bridge started it on plug-in; otherwise it's the card. Sessions the bridge took over are marked
  partial. On the first start the history is rebuilt from the control log.
