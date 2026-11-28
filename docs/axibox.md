# The AXIbox 11K (EN+ AC011K)

What wallbridge relies on, measured on one box: model `AC011K-AU-25`, firmware gateway V3.2.685,
charger V1.1.888. The AXIbox is EN+'s AC011K under the AXITEC name. Inside are an ESP32 (WiFi, OCPP;
"gateway" firmware) and a GD32 microcontroller (the charging hardware; "charger" firmware). The box
has WiFi only: no Ethernet.

> [!CAUTION]
> **Read this before you try anything on this page.**
>
> - Everything here is **unofficial**. It was worked out from EN+'s apps, the box's logs and tests on
>   **one** box. AXITEC and EN+ don't document or support any of it, and other boxes or firmware
>   versions may behave differently.
> - Commands that change settings can leave your box **unreachable**. Firmware experiments can leave it
>   **unusable for good** ("bricked").
> - Opening the box, changing its settings or replacing its firmware may **void your warranty**.
> - **You do all of this at your own risk.** The software and these notes come without any warranty
>   (see [LICENSE](../LICENSE)). The authors can't recover your box, and won't accept liability if it
>   breaks.
> - If in doubt, stop. The read-only commands below are safe. Everything marked ⚠️ is not.
>
> wallbridge itself needs only two changes to a box: the CN7 jumper in the right position, and the OCPP
> server pointed at the bridge. Everything else on this page is background.

Reports from other boxes and firmware versions are welcome (open an issue).

## The ways into the box

| Way | What it can do | Notes |
|---|---|---|
| **Evchargo** app (Bluetooth, EN+ cloud) | WiFi setup, charging via EN+'s cloud, "Remote Upgrade" (per its store description) | Can't set the OCPP server |
| **EVSE Mesh** app (EN+'s installer app; Bluetooth and the local API) | Server settings, charge mode, probably the minimum current | Gone from the iOS App Store. On Android as `com.enplus.mconfig.dev`; old phones may fail at "platform selection" |
| **Local HTTP API** (port 80, WiFi) | Device info, OCPP server, reboot, firmware update from a URL | **No password**: see [Security](#security) |
| **OCPP** (what wallbridge uses) | Charging, limits, meter values, settings, reboot, card list, firmware update by URL | Details [below](#ocpp-behaviour) |
| **Serial console** (inside the box) | OCPP server, TLS, factory server | Mains voltage inside: see below |

The box has no web page: `http://<box>/` answers "This URI doesn't exist".

## Before you start: the CN7 jumper

> [!WARNING]
> ⚠️ **Mains voltage.** Only open the box with its breaker off, and check that it's dead. Work on
> installed electrical equipment belongs to a qualified electrician (in Germany: an
> Elektrofachkraft). If you aren't one, have one do it.

Jumper **CN7** on the main board selects who controls charging:

- **Hardware autostart** (plug and play): the GD32 starts charging on plug-in by itself, outside any
  OCPP transaction. The box then accepts charging profiles but **ignores them**, and reports no
  sessions. Neither evcc nor wallbridge can limit it, so §14a control is impossible in this position.
- **Controlled by ESP32**: sessions go through OCPP, and limits work. This is the position you need.

The WARP firmware project documents the positions, with a photo:
[warp-more-hardware/esp32-firmware](https://github.com/warp-more-hardware/esp32-firmware) (AC011K
documentation, "jumper CN7"). Compare it with your board before you move anything. Don't touch the
other jumpers and switches.

After the change the box needs either an RFID card or a RemoteStartTransaction to charge. wallbridge
sends the RemoteStart on plug-in, so it still feels like plug and play. **Test that the limit works**
before you rely on it: set a low maximum current and check that the car's power drops (and that
`sensor.wallbox_pilot` / `pilot_a` follows).

## Setting the OCPP server

Out of the box the AXIbox connects to EN+'s cloud. The way that worked here is the box's local HTTP
API, with the commands EN+'s EVSE Mesh app sends. Each is a JSON `POST` to `http://<box>/device_request`
with the header `Mesh-Node-Mac`: the box's WiFi MAC, 12 lowercase hex digits without colons. The
addresses below are examples; use your own.

> [!WARNING]
> ⚠️ A wrong host or port makes the box connect nowhere: no automatic start on plug-in and no limits,
> only its own RFID cards still work. The local API stays reachable as long as the box's WiFi is unchanged, so you can
> correct it, but **write down the old values first** (step 1): they are your only way back without
> opening the box.

**0. Find the box and its MAC.** Look in your router's device list (the WiFi chip is an Espressif
one), or ask mDNS. The box announces `_EN-http._tcp`, with its MAC in the TXT record (`mac=`):

```bash
avahi-browse -rpt _EN-http._tcp
BOX=192.168.1.50 MAC=aabbccddeeff
```

**1. Read what's set now (read-only, safe).** Save the output somewhere:

```bash
curl -s -X POST "http://$BOX/device_request" -H "Mesh-Node-Mac: $MAC" -H 'Content-Type: application/json' \
  -d '{"request":"get_device_info"}'; echo     # serial number, firmware versions
curl -s -X POST "http://$BOX/device_request" -H "Mesh-Node-Mac: $MAC" -H 'Content-Type: application/json' \
  -d '{"request":"get_srv_info"}'; echo        # srv_host, srv_port, srv_path, srv_secur (1 = TLS)
```

Ours showed EN+'s cloud: `ocpp.dev.en-plus.cn`, port 33033, TLS. Yours may differ.

**2. ⚠️ Set the bridge as the server:**

```bash
curl -s -X POST "http://$BOX/device_request" -H "Mesh-Node-Mac: $MAC" -H 'Content-Type: application/json' \
  -d '{"request":"set_srv_info","srv_host":"192.168.1.10","srv_port":8887,"srv_path":"","protol_type":"false"}'; echo
```

- `srv_host`: the bridge's IP address. An IP is safer than a name: it doesn't depend on the box's DNS.
- `srv_port` as a number worked on this firmware. If step 3 still shows the old value, try it as text
  (`"srv_port":"8887"`). Change one thing at a time.
- `srv_path` stays empty: the box appends its serial number, which becomes the OCPP station ID.
- `protol_type` (EN+'s spelling) `"false"` is plain `ws://`. wallbridge doesn't speak TLS, so don't set
  `"true"`.

**3. Check, then reboot.** Run `get_srv_info` from step 1 again: it must show the new values. Only
then:

```bash
curl -s -X POST "http://$BOX/device_request" -H "Mesh-Node-Mac: $MAC" -H 'Content-Type: application/json' \
  -d '{"request":"reboot"}'; echo
```

The box connects within one or two minutes (`journalctl -u wallbridge -f`, event `box_connected`).

**The way back:** `set_srv_info` with the values you saved in step 1 (for EN+'s cloud with TLS:
`"protol_type":"true"`), then `reboot`.

**If the local API fails, the serial console.** ⚠️ It's inside the box (connector CN18: TxD, RxD, GND;
115200 baud 8N1; **3.3 V levels only**, a 5 V adapter can damage the board). Mains voltage warning as
above. Commands: `settls 0` (no TLS), `setip <ip> <port>`, `reboot`; `gwcfgrst` restores the factory
server.

## Bluetooth: WiFi and charge mode

- **WiFi is set only over Bluetooth**, with Evchargo or EVSE Mesh. Neither OCPP nor the local API can
  change it, so wallbridge can't either.
- **Once the box is on WiFi it stops advertising Bluetooth.** Switching its breaker off and on brings
  Bluetooth back for setup. (A button on the board does too, but that means working inside a live
  box: don't.)
- ⚠️ **Change the WiFi only on site.** If you enter a wrong password or move the box to a network it
  can't reach, it's cut off until you fix it with the app, standing next to it. Before you replace your
  router or change its WiFi password, plan for this.
- **Charge mode** (EVSE Mesh, Bluetooth). The app knows the modes `PLUG_AND_PLAY_MODE`, `ONE_CARD_MODE`,
  `NETWORKING_MODE`, `NORMAL_MODE`, `GREEN_MODE`, `OFF_GRID_BILLING_MODE` and `LOAD_BALANCING_MODE`.
  We haven't tested what each one does. ⚠️ Don't change it unless you know why: a plug-and-play mode
  may make the box charge outside OCPP, like the CN7 jumper does.
- **Minimum current.** The app's charge-mode settings contain a minimum charge current
  (`minChargeCurrent`). This box's minimum is 8 A. At 6 A a 3-phase car could keep charging at 4.1 kW
  under a §14a limit instead of pausing. **Not tried**: if you try it, measure the result and set
  `box.min_current` to match. Never set `box.min_current` lower than what the box really applies, or
  a §14a limit could be exceeded.
- **RS485** (connector K) is for EN+'s own load balancing with an external meter. It's not used for
  §14a.

## Security

- **The local HTTP API has no password.** Anyone on the box's network can read it, point the box at
  another OCPP server (taking §14a control away from you), reboot it, or make it download and flash
  firmware from any URL.
- **The OCPP connection is plain `ws://`** without a password. wallbridge only accepts the configured
  `station_id`, but anyone who can reach port 8887 can try.
- So keep the box on a network only you and the bridge use: a separate WiFi, or a VLAN or a separate
  access point that only the bridge can reach. Don't put it on a guest network shared with others.

## Firmware

> [!CAUTION]
> ⚠️ **Firmware is where boxes get bricked.** wallbridge needs no firmware change. Read the versions
> with `get_device_info`, and leave the firmware alone unless you're prepared to recover the box with
> a serial adapter and an ESP32 flash tool, or to replace it.

- **Official updates** come through EN+'s cloud (Evchargo's "Remote Upgrade"). According to AXITEC's
  reply to a customer in November 2025, no further updates are planned since production has ended.
  A user reports getting newer firmware (with a settings web page) from EN+ support; there's no
  public download.
- **The local API can start a firmware update from any URL** (`POST /ota/url`). Don't experiment with
  it: a wrong or damaged image can leave the box unusable.
- **WARP firmware.** [warp-more-hardware/esp32-firmware](https://github.com/warp-more-hardware/esp32-firmware)
  replaces EN+'s firmware with an open one (web page, MQTT), installed over WiFi
  with [transWARP](https://github.com/warp-more-hardware/transWARP). Before you consider it:
  - it's a community project, quiet since 2023, and it has **no EEBus**, so it doesn't help with §14a
    by itself;
  - issues report flashing that **fails on the AXIbox 11K**, OTA that fails on some gateway versions, and
    current limits that don't reach the car on some units;
  - its release notes say evcc is reported not to work with it;
  - Evchargo stops working, and the warranty is gone;
  - transWARP can save a full flash backup first, but it also has an endpoint that **erases EN+'s
    storage and installs WARP at once**, and in rare cases the helper itself can land on top of EN+'s
    firmware. Read its documentation completely before you run anything.

## OCPP behaviour

| What | Behaviour | What wallbridge does |
|---|---|---|
| Currents | Only **8, 10, 13, 16 A**; anything between is rounded down (9 → 8). Minimum 8 A. | Rounds down to the steps, learns them, pauses below 8 A |
| Pause | After a 0 A profile the pilot stays 0. Resending, a TxProfile and ChangeAvailability are accepted but change nothing. | Resumes by RemoteStop + RemoteStart (`resume_method: restart`) |
| Offered current | MeterValues `Current.Offered` always says 16 A | Reads the real pilot from `cpChargingParameterRpt` (below) |
| Reconnect | Replays queued StatusNotifications, some days old | Ignores stale ones; no session start in the first 5 s |
| Offline | Keeps the last limit and keeps charging while the central system is away; reconnects in ~4 s, same session | Re-sends the limit on every connect; takes over the session |
| Report interval | Sometimes slows from 10 s to ~90 s (seen after a card tap, and kept through a reboot) | TriggerMessage MeterValues after each change |
| Card tap during a session | Ends the session (reason Local) | Treats it as your stop: no automatic restart until unplugged |
| Card while offline | Starts charging with a card from its local list (`LocalAuthorizeOffline=true`) | Accepts such sessions afterwards |
| Soft reset | Ends the running session (reason PowerLoss) | |
| StartTransaction during a central-system restart | May keep its own local transaction ID (1) and stop under it, while MeterValues carry ours | Drops the stale session (0.4.1) |
| Pilot report | Only sent while a car is plugged in | Clears car state and pilot on Available |
| `ConnectionTimeOut` 30 | Preparing → Finishing after 30 s without a start | RemoteStart on Preparing |
| WiFi | Rejoins its access point now and then (a few times a day); OCPP is gone for 2–4 s | Harmless; the session continues |

Not supported: phase switching (`ConnectorSwitch3to1PhaseSupported=false`), `WebSocketPingInterval`.

### Configuration keys seen

`GetConfiguration` on this box (excerpt):

```
SupportedFeatureProfiles   Core,Reservation,FirmwareManagement,LocalAuthListManagement,RemoteTrigger,SmartCharging
AuthorizeRemoteTxRequests  false      (RemoteStart needs no Authorize)
LocalAuthorizeOffline      true
AllowOfflineTxForUnknownId false
LocalPreAuthorize          false
LocalAuthListEnabled       true
LocalAuthListMaxLength     10
ChargeProfileMaxStackLevel 5
ChargingScheduleAllowedChargingRateUnit  Current
ChargingScheduleMaxPeriods 5
MaxChargingProfilesInstalled 3
ConnectionTimeOut          30
MeterValueSampleInterval   10
HeartbeatInterval          60
NumberOfConnectors         1
ChargingParametersEnabled  true       (non-standard: the vendor reports below)
```

`curl 127.0.0.1:7071/api/box/config` shows your box's list. ⚠️ You can change any writable key through
the API (`POST /api/box/config`). Write down the old value first. Keys such as
`AuthorizeRemoteTxRequests`, `LocalAuthorizeOffline` or `AllowOfflineTxForUnknownId` change who can
start charging. Home Assistant offers only four harmless keys.

## EN+ vendor reports (DataTransfer, vendorId `EN+`)

Decoded in `internal/enplus`:

- **`cpChargingParameterRpt`**, every ~10 s while a car is plugged in:
  - `duty`: the pilot PWM duty in 0.1 %. Offered current = duty / 10 × 0.6 A (266 → 16 A, 133 → 8 A).
  - `cpVolt`: the pilot voltage in 10 mV (~940 = 9.4 V: state B, connected; ~640: state C, charging).
  - `transactionId`: the running session. The bridge uses it to take over a session after a restart.
  - `AMBTemp`: the box temperature.
- **`cpEsp32InfoRpt`**, once per connect: `rssi`, the box's WiFi signal.

## Related

- [evcc](https://github.com/evcc-io/evcc) supports EN+ boxes through its generic OCPP charger.
- The reverse-engineering thread on [mikrocontroller.net](https://www.mikrocontroller.net/topic/516384)
  covers the AC011K board.
