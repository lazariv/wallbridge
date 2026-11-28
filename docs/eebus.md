# The Steuerbox (EEBus, §14a EnWG)

Under §14a EnWG a grid operator may limit a wallbox to 4.2 kW while the grid is under stress. The
signal comes from a **Steuerbox** (control box) at the smart meter. The Steuerbox speaks **EEBus** with
the use case **LPC** (Limitation of Power Consumption) to an energy management system in the home.

wallbridge is that system: an EEBus *Controllable System* for LPC. It also announces LPP (the
production side) with no limit, as evcc does. It uses the same EEBus stack as evcc (forks pinned in
`go.mod`).

## The identity

A Steuerbox trusts one device, identified by its **SKI**: a hash of its certificate's public key. Your
metering operator or grid operator registers the SKI when the Steuerbox is installed. The certificate
and key are the identity: **keep the key file safe**, because a new key means a new SKI and a new
registration.

### A new identity

```bash
wallbridge -eebus-new-identity ./secrets
# created ./secrets/eebus-cert.pem and eebus-key.pem
# SKI 0123456789abcdef0123456789abcdef01234567
```

It never overwrites existing files. Give the SKI to whoever installs the Steuerbox.

### Taking over evcc's identity

If evcc was paired with the Steuerbox, use evcc's certificate and key, and the Steuerbox sees no
difference. Then you can switch between the two (`ems-switch`).

- **Where evcc keeps them:** in older setups, `evcc.yaml` under `eebus: certificate: public/private`. In
  newer ones they are in evcc's database, in the `settings` table under the key `eebus`
  (`sqlite3 /var/lib/evcc/evcc.db "select value from settings where key = 'eebus'"`).
- Write the two PEM blocks to `eebus-cert.pem` and `eebus-key.pem`.
- Set `eebus.ship_id` to evcc's SHIP ID (`EVCC-` plus 16 hex digits, in the same settings and in evcc's
  log).
- Check that the SKI is unchanged:

  ```bash
  WALLBRIDGE_EEBUS_DIR=/abs/path/to/secrets WALLBRIDGE_EEBUS_SKI=<the registered SKI> \
    go test ./internal/eebus -run KeepsIdentity -v
  ```

  The bridge also logs its SKI at start (`eebus_start`).

Never run evcc and wallbridge at the same time with the same identity. The systemd units exclude each
other.

## Commissioning

1. Put the identity in `/etc/wallbridge` ([install.md](install.md#2-config-and-secrets)). Set
   `eebus.enabled: true`.
2. Set `eebus.interfaces` to the interface facing the Steuerbox, e.g. `[eth1]`. Without it, mDNS
   announces the bridge on every network. On Raspberry Pi OS the bridge uses Avahi if it's running.
   Allow TCP 4712 and mDNS (UDP 5353) on that interface.
3. Set `eebus.steuerbox_ski` to the Steuerbox's SKI (from its label or the installer). **Until it is set,
   no Steuerbox is trusted, and no limit and no failsafe apply** (state `not commissioned`). That's
   right as long as no Steuerbox is installed: there is no §14a obligation yet.
4. Restart and check:

   ```bash
   curl 127.0.0.1:7071/api/eebus     # connected: true, state: normal or limited
   ```

## What the bridge does (LPC)

- **Failsafe at start, and whenever the Steuerbox's heartbeat has been missing for 120 s:** the
  failsafe limit applies (`failsafe_limit`, 4.2 kW, or what the Steuerbox set). So **a commissioned
  bridge that can't reach its Steuerbox limits charging**. That's what LPC requires.
- **Leaving failsafe:** on a heartbeat followed by a new limit write, or 120 s after the heartbeat
  returned.
- **A limit applies** until the Steuerbox releases it, or until its duration runs out. Limits are
  approved; negative ones are refused (`lpc_limit_denied`).
- The Steuerbox may change the failsafe limit and duration; the bridge takes them over.
- Known edge: if a Steuerbox writes an active limit without clearing an expired duration, the library
  reads it as inactive (LPC guideline 2.2). The bridge logs `lpc_limit_readback_inactive` when that
  happens.

The limit then goes through the normal decision ([control.md](control.md)): power ÷ (230 V × phases),
rounded down to the box's steps, verified against the box's pilot report. If the box doesn't follow a
§14a limit, the bridge stops the session.

## The control log

Every step goes to `data_dir/events-YYYY-MM.jsonl`, one JSON object per line, and to the journal.
Grid operators may ask for a record of control actions. The bridge never deletes these files; your
grid operator's rules say how long to keep them.

```json
{"event":"lpc_limit","time":"2026-12-02T10:15:03.2+01:00","active":true,"w":4200,"duration_s":0}
{"event":"lpc_state","time":"2026-12-02T10:15:03.2+01:00","from":"normal","to":"limited","why":"limit active","failsafe_w":4200,"limit_w":4200}
{"event":"grid_limit","time":"2026-12-02T10:15:03.2+01:00","active":true,"w":4200,"source":"eebus"}
{"event":"target","time":"2026-12-02T10:15:03.2+01:00","a":8,"phases":2,"grid_limited":true,"reason":"§14a limit 4200 W on 2 phase(s) -> 9 A, box step 8 A"}
{"event":"profile_send","time":"2026-12-02T10:15:03.3+01:00","a":8,"purpose":"TxDefaultProfile","tx":4711}
{"event":"verified","time":"2026-12-02T10:15:24.9+01:00","pilot_a":8,"after_s":21.6}
```

The events relevant for §14a:

| Event | |
|---|---|
| `eebus_start` | own SKI, SHIP ID, port, trusted Steuerbox SKI |
| `steuerbox_connected` / `steuerbox_disconnected` | the Steuerbox's SKI |
| `lpc_heartbeat_first`, `lpc_heartbeat_back` | heartbeat seen / back after a gap |
| `lpc_limit`, `lpc_limit_denied` | a limit written by the Steuerbox |
| `lpc_failsafe_limit`, `lpc_failsafe_duration` | failsafe values written by the Steuerbox |
| `lpc_state` | `failsafe` / `normal` / `limited` / `not commissioned`, with the reason |
| `grid_limit` | the limit handed to the box control |
| `target`, `profile_send`, `profile_answer` | the current decided and sent to the box |
| `verified`, `pilot_too_high`, `safety_stop` | what the box really did |
