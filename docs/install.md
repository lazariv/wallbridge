# Install

wallbridge runs on any Linux machine with systemd that the wallbox can reach. It's tested on a
Raspberry Pi 4 with Raspberry Pi OS Lite 64-bit (Debian trixie). It needs very little: about 16 MB of
RAM and almost no CPU.

> [!IMPORTANT]
> Use at your own risk: see the [disclaimer](../README.md#disclaimer). Work inside the wallbox is for
> an electrician; changes to the box itself are described, with their risks, in [axibox.md](axibox.md).

## What you need

- The **AXIbox with jumper CN7 in the "controlled by ESP32" position**, set by an electrician
  ([axibox.md](axibox.md#before-you-start-the-cn7-jumper)). In the other position the box charges by
  itself and ignores OCPP limits.
- The box on WiFi, and able to reach the Pi on TCP port 8887.
- For §14a: a network link from the Pi to the Steuerbox, usually an Ethernet cable to the Steuerbox's
  LAN port. A second Ethernet port (USB adapter) keeps the Steuerbox off your home LAN.
- Optional: Home Assistant with an MQTT broker (the Mosquitto add-on).

## 1. Get the files

Every [release](https://github.com/lazariv/wallbridge/releases) has a ready-to-install package per
machine type; there is nothing to build. Run these on the Pi (logged in over SSH).

**Which package?** `uname -m` tells you:

| `uname -m` says | Package | Typical machine |
|---|---|---|
| `aarch64` | `arm64` | Raspberry Pi 3/4/5 with a 64-bit OS (Raspberry Pi OS 64-bit) |
| `armv7l` | `armv7` | Raspberry Pi 2/3/4 with a 32-bit OS |
| `x86_64` | `amd64` | a PC or server |

**Download, check, unpack.** Set `V` to the newest version on the releases page and `A` to your
package:

```bash
V=0.4.2 A=arm64
curl -fLO https://github.com/lazariv/wallbridge/releases/download/v$V/wallbridge-$V-linux-$A.tar.gz
curl -fLO https://github.com/lazariv/wallbridge/releases/download/v$V/SHA256SUMS
sha256sum -c --ignore-missing SHA256SUMS
tar xzf wallbridge-$V-linux-$A.tar.gz
cd wallbridge-$V-linux-$A
```

The `sha256sum` line must print `wallbridge-…tar.gz: OK`. If it says `FAILED`, the download is
damaged or not the published file: delete it and download it again. Don't install a package that
fails this check.

The folder now holds the program (`wallbridge`), `install.sh`, the systemd unit, `ems-switch`,
`config.example.yaml`, README and LICENSE.

Other ways to get it:

- **From another computer:** download the package in a browser, then
  `scp wallbridge-*-linux-arm64.tar.gz pi@raspberrypi.local:` and unpack it on the Pi as above.
- **Build it yourself** (developers, other machine types; Go 1.26): `make dist` writes the same
  packages to `dist/`.

## 2. Config and secrets

In the unpacked folder on the Pi, copy `config.example.yaml` to `config.yaml` and edit it. See
[configuration.md](configuration.md). At least set:

- `ocpp.station_id`: the box's OCPP identity, normally its serial number. It's the last part of the
  URL the box connects to; the bridge logs it (`connect_refused`) if it doesn't match.
- `ocpp.allowed_tags`: your RFID cards. With an empty list any card can start and stop charging. The
  bridge logs the cards it sees (`card` events in the journal and in
  `/var/lib/wallbridge/events-*.jsonl`, and the card of each session), so you can tap yours once and
  copy its ID.
- `mqtt`: broker, user and `password_file` for Home Assistant, or an empty `broker` to switch it off.

Secrets go into a `secrets/` folder next to `install.sh`. The installer moves them to `/etc/wallbridge`
(readable by root and the service only), then shreds the copies:

```bash
install -d -m700 secrets
printf '%s' 'the-mqtt-password' > secrets/mqtt-password     # better: type it with an editor
```

For EEBus also put the identity there, `secrets/eebus-cert.pem` and `secrets/eebus-key.pem`.
[eebus.md](eebus.md#the-identity) explains how to create a new one, or how to take over evcc's.

## 3. Install

```bash
sudo sh install.sh
```

It creates the system user `wallbridge`, installs `/usr/local/bin/wallbridge` and `ems-switch`,
`/etc/wallbridge/`, the systemd unit, and a drop-in so evcc and wallbridge never run at the same time.
It adds you to the `wallbridge` group, so you can read the control log in `/var/lib/wallbridge`.
It doesn't start anything. Then:

```bash
sudo systemctl enable --now wallbridge     # or, next to evcc: sudo ems-switch bridge
journalctl -u wallbridge -f
curl 127.0.0.1:7071/api/state
```

## 4. Point the box at the bridge

If the box already talks to evcc on the same Pi, port 8887, there's nothing to do: it reconnects to
wallbridge within about a minute.

Otherwise set the box's OCPP server to `ws://<pi-address>:8887/` (no TLS). The box has no web page.
The ways that work are in [axibox.md](axibox.md#setting-the-ocpp-server). **Read the warnings there
and save the box's current settings first**: they are your way back. Then check that it's connected:

```bash
curl -s 127.0.0.1:7071/api/state | grep -E '"(connected|station_id|status)"'
```

## Switching between evcc and wallbridge

Both listen on port 8887 for the box. With the same EEBus identity they also look the same to the
Steuerbox (port 4712, same SKI and SHIP ID). `ems-switch` stops one and enables the other, now and
after every reboot:

```bash
sudo ems-switch bridge   # wallbridge
sudo ems-switch evcc     # evcc
ems-switch               # which one runs
```

Both set their limit as a TxDefaultProfile at stack level 5, so each replaces the other's.

## Updating

Unpack the new version, copy your `config.yaml` into the folder only if you changed it, and run
`sudo sh install.sh` again. It keeps the old config as `config.yaml.<date>` if it replaces it, and
restarts a running bridge.

Don't update while you're plugging in the car. The box can lose track of a session that starts while
the bridge restarts. wallbridge cleans that up (0.4.1), but the first plug-in may not start charging.

## Uninstall

```bash
sudo systemctl disable --now wallbridge
sudo rm /etc/systemd/system/wallbridge.service /etc/systemd/system/evcc.service.d/conflicts.conf
sudo rm /usr/local/bin/wallbridge /usr/local/bin/ems-switch
sudo systemctl daemon-reload
```

`/etc/wallbridge` (config, secrets) and `/var/lib/wallbridge` (control log, state) are left. Delete them
yourself once you no longer need the log.
