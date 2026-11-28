# wallbridge

[![ci](https://github.com/lazariv/wallbridge/actions/workflows/ci.yml/badge.svg)](https://github.com/lazariv/wallbridge/actions/workflows/ci.yml)

**wallbridge** turns an **AXITEC AXIbox 11K** wallbox (EN+ AC011K hardware) into a §14a EnWG
controllable device ("steuerbare Verbrauchseinrichtung") for the German grid. It is one small Go
program, usually run on a Raspberry Pi next to the box. It:

- takes the grid operator's power limit from the **Steuerbox** over **EEBus** (use case LPC);
- applies the limit to the wallbox over **OCPP 1.6J**, and checks that the box really follows it;
- shows the box in **Home Assistant** over MQTT, with charging controls and a session history;
- keeps a **control log** of every limit and every action.

```mermaid
flowchart LR
  SB["Steuerbox<br/>(grid operator)"] -- "EEBus LPC<br/>port 4712" --> WB["wallbridge<br/>(Raspberry Pi)"]
  WB -- "OCPP 1.6J<br/>port 8887" --- BOX["AXIbox 11K<br/>(WiFi)"]
  WB -- "MQTT" --> HA["Home Assistant"]
  WB -. "HTTP API<br/>127.0.0.1:7071" .- YOU["curl / scripts"]
```

## Why

The AXIbox speaks OCPP, but in ways a generic OCPP integration doesn't expect. It sets only a few
fixed currents. It doesn't resume after a 0 A pause. Its MeterValues always say 16 A offered. After a
reconnect it replays old status messages. wallbridge was built around this box's measured behaviour
([docs/axibox.md](docs/axibox.md)):

- It reads the current the box really offers the car from the box's own vendor report (the pilot
  signal), and corrects the box when that doesn't match.
- It rounds to the box's current steps, and learns them.
- It resumes a pause without unplugging, so a full car can still heat or cool.
- It survives restarts of itself and of the box without losing the session.

It can take over **evcc's EEBus identity**: same certificate, so the same SKI the grid operator
registered. Switching between evcc and wallbridge needs no re-pairing. `ems-switch` switches with one
command.

## Status

- In daily use on one AXIbox 11K (firmware gateway V3.2.685, charger V1.1.888) since November 2026,
  with Home Assistant.
- The EEBus side is tested against eebus-go's simulated Energy Guard (the Steuerbox side). **A test
  with a real Steuerbox is still to come.**
- Other EN+ AC011K boxes sold under other names probably behave the same, but are untested. For other
  wallboxes, use [evcc](https://evcc.io).

> [!IMPORTANT]
> **Use at your own risk.** This is a hobby project, provided as is and without any warranty (see the
> [disclaimer](#disclaimer)).
>
> - §14a control is a legal obligation between you, your grid operator and your metering operator.
>   wallbridge is not certified by anyone. Check with your grid operator what they accept.
> - The wallbox's control jumper must be set correctly
>   ([docs/axibox.md](docs/axibox.md#before-you-start-the-cn7-jumper)), otherwise the box charges on its
>   own and ignores every limit. That is work inside a mains-connected device: leave it to an
>   electrician.
> - The box-level tricks in [docs/axibox.md](docs/axibox.md) are unofficial. Read its warnings first:
>   some of them can make a box unreachable or unusable.

## Quick start

Try it without a wallbox, against the built-in box simulator (needs Go 1.26):

```bash
make                                   # bin/wallbridge, bin/boxsim, bin/mqttcheck
cat > /tmp/wb.yaml <<'EOF'
ocpp: {port: 18887, station_id: SN1234567890ABCD}
data_dir: /tmp/wallbridge
http: {listen: 127.0.0.1:7071, test_api: true}
EOF
bin/wallbridge -config /tmp/wb.yaml &
bin/boxsim -url ws://127.0.0.1:18887 -report 2s &
curl -X POST '127.0.0.1:7072/plug?phases=3'                 # plug in a 3-phase car
curl 127.0.0.1:7071/api/state                               # the bridge started a session: 16 A
curl -X POST '127.0.0.1:7071/api/test/gridlimit?w=4200'     # a simulated §14a limit
curl 127.0.0.1:7071/api/state                               # paused: 4.2 kW / 3 phases < the box's 8 A minimum
```

To install it for real on a Raspberry Pi, see [docs/install.md](docs/install.md).

## Documentation

| | |
|---|---|
| [docs/install.md](docs/install.md) | Install on a Pi, point the box at it, switch from evcc, update |
| [docs/configuration.md](docs/configuration.md) | Every config key |
| [docs/control.md](docs/control.md) | How the allowed current is decided, verified and resumed |
| [docs/eebus.md](docs/eebus.md) | The Steuerbox: identity, commissioning, LPC failsafe, control log |
| [docs/home-assistant.md](docs/home-assistant.md) | MQTT setup, entities, topics |
| [docs/http-api.md](docs/http-api.md) | The local HTTP API |
| [docs/axibox.md](docs/axibox.md) | What we know about the AXIbox / EN+ AC011K and its OCPP quirks |
| [docs/development.md](docs/development.md) | Code layout, tests, the box simulator, releases |
| [CHANGELOG.md](CHANGELOG.md) | Versions |

## Built on

- [lorenzodonini/ocpp-go](https://github.com/lorenzodonini/ocpp-go): OCPP 1.6J.
- [enbility/eebus-go](https://github.com/enbility/eebus-go), ship-go and spine-go: EEBus. Pinned to the
  forks and versions evcc uses (see `go.mod`), which carry fixes for real Steuerboxes.
- [eclipse/paho.mqtt.golang](https://github.com/eclipse/paho.mqtt.golang): MQTT;
  [mochi-mqtt](https://github.com/mochi-mqtt/server) as the broker in the tests.
- [evcc](https://github.com/evcc-io/evcc): the LPC state machine follows evcc's, and evcc's
  findings about EN+ boxes helped.

## Contributing

Issues and pull requests are welcome. Reports from other EN+ AC011K boxes are especially useful:
firmware versions, OCPP traces (`ocpp.trace: true`; remove your station ID and card IDs first), and
which current steps and resume method your box has. Run `make test` before sending a change.

## Disclaimer

wallbridge and its documentation are provided "as is", without warranty of any kind (see
[LICENSE](LICENSE)). You use them at your own risk.

- **Electrical work** (opening the wallbox, jumpers, wiring) is for qualified electricians only.
- **Changing your wallbox** (its settings, its OCPP server, its firmware) uses unofficial interfaces,
  may void its warranty, and can make the box unreachable or unusable. The authors can't help you
  recover it and accept no liability for damage to the wallbox, the car, the installation or anything
  else.
- **§14a EnWG and your grid operator's rules** are your responsibility. wallbridge is not a certified
  or approved control device, and nothing here is legal advice.
- The information about the AXIbox comes from one box and may be wrong for yours.

## License and trademarks

MIT, see [LICENSE](LICENSE).

AXITEC, AXIbox, EN+, evcc and EEBus are trademarks of their owners. This project is not affiliated
with or endorsed by any of them.
