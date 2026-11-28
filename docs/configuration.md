# Configuration

One YAML file, `/etc/wallbridge/config.yaml` by default (`wallbridge -config <file>`).
[`deploy/config.example.yaml`](../deploy/config.example.yaml) lists every key. Every key is optional;
the defaults below match an AXIbox 11K.

Keep secrets out of this file: the MQTT password goes into `mqtt.password_file`, and the EEBus key into
its own file.

## ocpp

| Key | Default | |
|---|---|---|
| `port` | `8887` | TCP port of the OCPP-J server. The box connects to `ws://<host>:<port>/<station_id>`. evcc uses 8887 too, so the box needs no change when you switch. |
| `station_id` | `""` | Accept only this charge point ID, normally the box's serial number. Empty accepts any box: don't leave it empty on a shared network. |
| `id_tag` | `wallbridge` | The idTag of the sessions the bridge starts by RemoteStartTransaction. |
| `allowed_tags` | `[]` | RFID cards that may start and stop sessions. Empty = any card (a warning is logged). |
| `trace` | `false` | Log every OCPP message (`msg=ocpp dir=send\|recv frame=[...]`). Useful for box tests; verbose. |

## box

| Key | Default | |
|---|---|---|
| `min_current` | `8` | The lowest current the box applies (A). Below it the bridge pauses (0 A). |
| `max_current` | `16` | The highest current of box and installation (A). |
| `voltage` | `230` | Nominal phase voltage, for converting a power limit to amps. |
| `assume_phases` | `3` | The car's phases until they are measured. 3 is always safe under a §14a limit. |
| `current_steps` | `[8, 10, 13, 16]` | The pilot currents the box can set. The bridge rounds down to them, and learns more steps from the box's reports. `[]` = any whole amp between min and max. |
| `resume_method` | `""` | How the box resumes after a 0 A pause: `resend`, `txprofile`, `availability` or `restart`. Empty = try them in this order and remember what worked. The AXIbox needs `restart`. See [control.md](control.md#resuming-after-a-pause). |

## General

| Key | Default | |
|---|---|---|
| `start_mode` | `fast` | `fast` (charge on plug-in) or `off`. Used on the first start only; afterwards the last mode set from Home Assistant or the API is kept in `state.json`. |
| `data_dir` | `/var/lib/wallbridge` | The control log `events-YYYY-MM.jsonl` and `state.json` (mode, learned behaviour, session history). |
| `log_level` | `info` | `info` or `debug`. |

## http

| Key | Default | |
|---|---|---|
| `listen` | `127.0.0.1:7071` | Local HTTP API ([http-api.md](http-api.md)). Empty = off. It has no authentication: keep it on localhost. |
| `test_api` | `false` | Enables `/api/test/gridlimit`, a simulated §14a limit, for tests. |

## mqtt (Home Assistant)

| Key | Default | |
|---|---|---|
| `broker` | `""` | e.g. `tcp://homeassistant.local:1883`. Empty = no Home Assistant link. |
| `username` | `""` | |
| `password_file` | `""` | File with the password (trailing newline is ignored). |
| `password` | `""` | The password inline; prefer `password_file`. |
| `topic` | `wallbridge` | Base topic for state and commands. |
| `client_id` | `wallbridge` | MQTT client ID, and the Home Assistant device identity. Keep it when you move the bridge to another machine, and the entities stay the same. |
| `device_name` | `Wallbox` | The device name in Home Assistant; entity names follow it. |

## eebus (Steuerbox, §14a)

Read [eebus.md](eebus.md) before you set `enabled: true`.

| Key | Default | |
|---|---|---|
| `enabled` | `false` | Start the EEBus service. |
| `port` | `4712` | SHIP port (evcc's default). |
| `cert_file`, `key_file` | | The EEBus identity (PEM). `wallbridge -eebus-new-identity <dir>` creates one; or use evcc's. |
| `ship_id` | `""` | The SHIP ID. Empty = `WALLBRIDGE-` + the first 16 hex digits of the SKI. When taking over evcc's identity, set evcc's SHIP ID here. |
| `steuerbox_ski` | `""` | The SKI of the Steuerbox to trust (40 hex digits). Without it no Steuerbox is trusted, and no limit and no failsafe apply ("not commissioned"). |
| `interfaces` | `[]` | Network interfaces for mDNS, e.g. `[eth1]` for the Steuerbox port. Empty = all. |
| `failsafe_limit` | `4200` | W. Applies when the Steuerbox's heartbeat is missing, until the Steuerbox sets its own value. |
| `failsafe_duration` | `2h` | The minimum failsafe duration, until the Steuerbox sets its own. |
| `nominal_max` | `11000` | W. The box's maximum, reported to the Steuerbox. |

The vendor, brand, model and mDNS name default to evcc's (`EVCC`, `EVCC`, `HEMS`, `EVCC_HEMS_01`), so a
Steuerbox paired with evcc sees no change.
