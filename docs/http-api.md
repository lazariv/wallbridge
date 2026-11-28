# Local HTTP API

On `http.listen`, `127.0.0.1:7071` by default. It has **no authentication**: keep it on localhost, or
behind something that adds it. All answers are JSON; errors are `{"error": "..."}` with status 400.

```bash
curl 127.0.0.1:7071/api/state                           # everything: box, session, decision, history
curl 127.0.0.1:7071/api/eebus                           # Steuerbox / LPC state (eebus.enabled only)

curl -X POST 127.0.0.1:7071/api/mode/off                # or fast
curl -X POST 127.0.0.1:7071/api/maxcurrent/10           # user maximum in A; 0 = no user limit
curl -X POST 127.0.0.1:7071/api/session/start           # e.g. after a card stop
curl -X POST 127.0.0.1:7071/api/session/stop

curl 127.0.0.1:7071/api/box/config                      # all OCPP keys of the box
curl '127.0.0.1:7071/api/box/config?keys=HeartbeatInterval,MeterValueSampleInterval'
curl -X POST '127.0.0.1:7071/api/box/config?key=MeterValueSampleInterval&value=10'
curl -X POST 127.0.0.1:7071/api/box/reset/soft          # or hard; ends a running session

# only with http.test_api: true - a simulated §14a limit
curl -X POST '127.0.0.1:7071/api/test/gridlimit?w=4200&for=10m'
curl -X DELETE 127.0.0.1:7071/api/test/gridlimit
```

The mode, maximum and session endpoints answer with the new state.

## `GET /api/state`

```json
{
  "connected": true,
  "station_id": "SN1234567890ABCD",
  "status": "Charging",
  "transaction_id": 4711,
  "car_state": "C",
  "pilot_a": 16,
  "currents_a": [15.1, 15.0, 0.1],
  "voltages_v": [231, 230, 232],
  "power_w": 6950,
  "energy_wh": 27920,
  "phases": 2,
  "rssi": -44,
  "temp_c": 21,
  "mode": "fast",
  "user_max_a": 0,
  "grid_limit": {"active": false, "w": 0},
  "target": {"current_a": 16, "phases_used": 2, "grid_limited": false, "reason": "box maximum 16 A"},
  "user_stopped": false,
  "verified": true,
  "resume_method": "restart",
  "steps": [8, 10, 13, 16],
  "session_kwh": 2.31,
  "sessions": [
    {"tx": 4710, "start": "2026-11-20T18:05:10+01:00", "end": "2026-11-21T07:12:40+01:00", "kwh": 6.42,
     "minutes": 787, "card": "auto", "reason": "EVDisconnected", "meter_start_wh": 19190}
  ]
}
```

- `car_state`: the IEC 61851 state from the pilot report: `A` no car, `B` connected, `C` charging,
  `D` charging with ventilation.
- `target`: what the bridge allows and why. `verified`: the box's pilot confirms it.
- `problem` (only when set): something that needs you.
- `sessions`: the last 20 finished sessions, newest first. `card` is `auto` for sessions the bridge
  started on plug-in. `partial` marks sessions it didn't see from start to end.
