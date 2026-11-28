# Home Assistant

wallbridge publishes the box to Home Assistant over MQTT, with auto-discovery: the device and its
entities appear by themselves. Home Assistant is display and convenience only:

- §14a never depends on it. While a §14a limit is active, Home Assistant can lower the current, but
  not raise it.
- When the bridge stops, its entities show as unavailable (MQTT last will).

## Setup

1. Install the **Mosquitto broker** add-on in Home Assistant (Settings → Add-ons), and the **MQTT**
   integration if Home Assistant doesn't offer it by itself.
2. Create a Home Assistant user for the bridge (Settings → People → Users; no admin rights needed).
   The Mosquitto add-on accepts Home Assistant users.
3. Put its password into a file (e.g. `secrets/mqtt-password` before `install.sh`), and set `mqtt` in
   the config:

   ```yaml
   mqtt:
     broker: tcp://homeassistant.local:1883
     username: wallbridge
     password_file: /etc/wallbridge/mqtt-password
   ```

4. Check the login without starting the bridge:

   ```bash
   bin/mqttcheck -broker tcp://homeassistant.local:1883 -user wallbridge -password-file /etc/wallbridge/mqtt-password
   ```

The device is called `Wallbox` (`mqtt.device_name`). Its entity IDs start with `wallbox_`, e.g.
`sensor.wallbox_power`. For the Energy dashboard, use `sensor.wallbox_energy` (the box's energy
register, kWh, `total_increasing`).

## Entities

| Entity | |
|---|---|
| `sensor.wallbox_status` | OCPP status (Available, Preparing, Charging, SuspendedEV, Finishing, …) or `offline` |
| `sensor.wallbox_power` | W |
| `sensor.wallbox_energy` | kWh, the box's register (unknown until the box has reported it) |
| `sensor.wallbox_session_energy` | kWh of the running session |
| `sensor.wallbox_last_session` | kWh of the newest finished session. Attributes: `start`, `end`, `minutes`, `card`, `reason`, and `sessions` (the last 20, for a dashboard table) |
| `sensor.wallbox_current_l1` … `_l3` | A |
| `sensor.wallbox_voltage_l1` … `_l3` | V (diagnostic) |
| `sensor.wallbox_pilot` | the current the box offers the car (from its pilot report) |
| `sensor.wallbox_allowed`, `sensor.wallbox_allowed_reason` | the current the bridge allows, and why |
| `sensor.wallbox_car_state` | not connected / connected / charging |
| `sensor.wallbox_phases` | phases the car uses in this session |
| `sensor.wallbox_grid_limit_w`, `sensor.wallbox_grid_limit_source` | the §14a limit and where it came from (`eebus`, `failsafe`, `test`) |
| `sensor.wallbox_problem` | a short text when something needs you (e.g. "unplug and plug in again") |
| `sensor.wallbox_rssi`, `sensor.wallbox_temperature` | the box's WiFi signal and temperature (diagnostic) |
| `sensor.wallbox_resume_method`, `sensor.wallbox_transaction` | diagnostic |
| `binary_sensor.wallbox_connected` | the box is connected to the bridge |
| `binary_sensor.wallbox_grid_limited` | a §14a limit is active |
| `binary_sensor.wallbox_verified` | the box's pilot confirms the last setting |
| `binary_sensor.wallbox_user_stopped` | stopped by a card or by you; no automatic restart until unplugged |
| `select.wallbox_mode` | `fast` / `off` |
| `number.wallbox_max_current` | your maximum (A); the box maximum means "no limit" |
| `button.wallbox_start`, `button.wallbox_stop` | start or stop the session |
| `button.wallbox_reboot` | soft reset of the box (ends a running session) |
| `number.wallbox_box_metervaluesampleinterval`, `number.wallbox_box_heartbeatinterval` | the box's OCPP settings |
| `switch.wallbox_box_localauthorizeoffline`, `switch.wallbox_box_allowofflinetxforunknownid` | whether cards work while the box is offline |

With EEBus enabled:

| Entity | |
|---|---|
| `binary_sensor.wallbox_steuerbox_connected` | |
| `sensor.wallbox_lpc_state` | `failsafe`, `normal`, `limited`, `not commissioned` |
| `sensor.wallbox_lpc_limit`, `sensor.wallbox_lpc_failsafe_limit` | W |
| `sensor.wallbox_lpc_heartbeat_age` | s since the Steuerbox's last heartbeat |
| `sensor.wallbox_eebus_ski` | the bridge's own SKI |

## MQTT topics

With `mqtt.topic: wallbridge`:

| Topic | |
|---|---|
| `wallbridge/status` | `online` / `offline` (retained, last will) |
| `wallbridge/state` | the full state as JSON, the same as `GET /api/state` (plus `eebus`): retained, on every change (checked every 2 s) and at least once a minute |
| `wallbridge/box_config` | the box's OCPP settings shown in Home Assistant (retained) |
| `wallbridge/set/mode` | `fast` or `off` |
| `wallbridge/set/max_current` | amps; the box maximum or more = no user limit |
| `wallbridge/set/session` | `start` or `stop` |
| `wallbridge/set/reboot` | `soft` |
| `wallbridge/set/box_config/<Key>` | a new value for one of the box settings above (no other keys) |
| `homeassistant/<component>/wallbridge_wallbridge/<id>/config` | discovery (retained), sent again when Home Assistant restarts |
