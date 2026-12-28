# Changelog

## 0.4.0: More reliable telemetry and token refresh (2026-12-28)

- The gateway renews the Tesla access token ten minutes before it expires. A command can keep using the current token while the refresh runs.
- The gateway syncs saved files to disk before replacing the previous copy, then syncs the directory. This protects the rotated refresh token and saved vehicle state during a power loss.
- The enrollment wizard reports errors saving its settings. A command that hits a rate limit after a token refresh can still retry once within the existing delay limit.
- A delayed speed reading from before a shift to park can no longer restart a drive when the car supplied reliable timestamps for both readings. Fields from one telemetry message enter the store together.
- The gateway tracks overlapping vehicle connections during network changes. It caches vehicle names across restarts, flushes state on shutdown and closes TeslaMate streams before exiting.
- Telemetry logs now hide origin and destination coordinates, including when the gateway drops an older reading.
- Home Assistant discovery sends configurations in batches. The gateway skips rebuilding unchanged state until the next refresh. The MQTT client is now Paho 1.5.2.
- The local Fleet API uses Go's HTTP router. Compose and the Home Assistant add-on allow 30 seconds for shutdown. The setup wizard now asks for a hostname without a port.

## 0.3.3: Home Assistant controls follow the car (2026-12-28)

- **Command results.** A car can refuse a command even when the request returns HTTP 200. The gateway now reports the reason and lets you try again immediately. A reply that confirms the requested setting is already in effect still counts as success.
- **Sleeping cars.** When telemetry shows no connection, the gateway checks with Tesla before waking the car. After a wake, fresh telemetry can confirm the car is online. The gateway retries while the proxy explicitly says the car is still offline or asleep.
- **Home Assistant updates.** The gateway groups readings that arrive within 250 ms and publishes state at most once a second per car. The periodic refresh still runs. Waiting for a GPS acknowledgment no longer holds up another car's state.
- **Controls follow the car.** The seat heater selects, climate keeper, steering wheel heater, cabin overheat protection, guest mode and charging amps showed the last value set in Home Assistant, so a change made in the car never appeared. They now read the values the car streams, and show unknown until it has sent one. After a command, the controls update when the car reports the new value. The balanced profile sets intervals of 15 seconds for charging amps, 60 seconds for climate controls and 5 minutes for guest mode. Preconditioning (max) still shows the last command.
- **Front seat coolers.** Two new selects, seat cooler front left and front right, set off, low, medium or high and show the level the car reports. Each appears once that seat reports a valid cooling level, including off.
- **Build updates.** The gateway and add-on now build with Go 1.26.12. Updated the Go networking, synchronization and text libraries.

## 0.3.2: no phantom drive after a park (2026-12-09)

- **No phantom drive after a park.** As a car shuts down after parking it sends Gear as invalid. The gateway treated that as no gear at all, so the speed backstop ignored the park and reported a drive for up to 2 minutes after it: Home Assistant showed D, and TeslaMate opened a short drive of about 50 m after many parks. An invalid Gear now keeps the time the last real gear took effect, so the P still ends the drive. The same P coming back after an invalid reading is not a new shift either, so it does not end a drive whose gear is stuck at P (unless the gateway restarted in between).
- **A restored charge state no longer comes back on unrelated readings.** After a restart the gateway ignores the saved charge state until the car sends something. Any reading ended that, so a charge that finished while the gateway was down came back as charging with the first cabin temperature. Driving and charging now use only values the car has sent since the restart; the saved values are still shown.
- **Recordings can be replayed as tests.** With `recording.enabled`, lines now also carry the car's own timestamp (`created_at`) when it sent one and mark resends. Readings the gateway dropped as older than the value it holds are recorded and marked, and connectivity events are recorded too. `go run ./cmd/replaycut` cuts one car's time window into a fixture with a synthetic VIN, times moved to 2026-01-01, the route replaced by a straight line with the same step distances, the odometer restarted at 10000, and navigation, name, heading and lifetime energy fields dropped. `internal/replay` plays every fixture back second by second against the driving spans written for it. A rotation whose rename fails now appends instead of truncating the recording.

## 0.3.1: Gear is resent, and a resent P no longer ends a drive (2026-12-08)

- **Gear is resent every minute.** The car sends Gear only when it changes. While it moves from Wi-Fi to cellular it can hold two connections for a minute, and a shift sent on the one that drops is lost, so Home Assistant showed P for a whole drive. Balanced and live now ask the car to resend Gear every 60 seconds while it is awake, so a lost shift is corrected at the next resend that arrives; eco already resent it every 4 minutes. A car that stays awake all day (Sentry Mode) sends up to 1,440 more signals a day. Enroll again (steps 6b and 7) to apply it.
- **A resent Gear no longer ends a drive.** When Gear reads P while VehicleSpeed and Location show the car moving, the gateway reports a drive so TeslaMate records it. A P the car resent unchanged used to end that drive. The check now uses the time Gear last changed. The drive ends on a real shift to P, or once 2 minutes pass with no speed reading of 3 or more and no change in Location or Odometer. `/debug/state` shows `changed_age_s` for each field.
- **A parked car no longer stays in a drive on unrelated readings.** When the last low-speed reading of a drive was lost, any reading that kept arriving (a cabin temperature, a resent Gear) held the car in that drive. The steady-speed check now needs Location or Odometer to change within 2 minutes.
- **Telemetry config check after an enroll.** Each enroll leaves a car `not_synced` until it next connects. The daily check then kept reporting that in `/healthz` for up to a day after the car had synced. Once a check finds a car `not_synced`, the next one runs within the hour instead of a day later, until the car has synced.

## 0.3.0: Home Assistant entity cleanup, wizard sign-in, and reliability fixes (2026-12-07)

**Breaking changes (Home Assistant entities)**
- **Clean entity IDs and retired duplicates.** Curated and generic telemetry entities now use snake_case keys (`binary_sensor.<car>_driver_seat` instead of `driver_present`, `binary_sensor.<car>_lock` instead of `locked`, `binary_sensor.<car>_sentry_mode` instead of `sentry`, `binary_sensor.<car>_charge_cable` instead of `plugged_in`). Generic entities drop the `raw_` prefix from their discovery topics and unique IDs, switch to snake_case keys, and strip trailing `Mph`/`Miles` unit tokens where present (directional suffixes like `_f` stay). Home Assistant treats renamed entities as new entities without old history. Update automations and dashboards that reference the old IDs:
  - `binary_sensor.<car>_locked` -> `binary_sensor.<car>_lock`
  - `binary_sensor.<car>_sentry` -> `binary_sensor.<car>_sentry_mode`
  - `binary_sensor.<car>_plugged_in` -> `binary_sensor.<car>_charge_cable` (if you also run another Tesla integration, HA may suffix a collision as `_charge_cable_2`)
  - `binary_sensor.<car>_driver_present` -> `binary_sensor.<car>_driver_seat`
  - `sensor.<car>_sentry_mode` -> `sensor.<car>_sentry_mode_state` (disabled by default; `binary_sensor.<car>_sentry_mode` replaces it for on/off checks)
  - `binary_sensor.<car>_charging` and `binary_sensor.<car>_at_home` removed (`sensor.<car>_charging_state` and `device_tracker.<car>_location` cover them)
  - `binary_sensor.<car>_online` is kept.
  - On first start, the gateway clears retained discovery topics for the retired IDs once and writes a marker file in the data directory so stale entities drop out cleanly.

**Onboarding wizard**
- **Sign in with Tesla.** Set `onboard.redirect_uri` (`TGW_ONBOARD_REDIRECT_URI` or the add-on `redirect_uri` option) to a redirect URI registered in your Tesla app to run the OAuth authorization-code flow from step 5. The page at that URI need not exist; paste the redirected URL back into the wizard. It requests `vehicle_location` for location signals and requests command scopes only when commands are enabled. Pasting a refresh token still works.
- **Separate telemetry hostname.** Step 6b now has a telemetry hostname field that defaults to the partner domain, for setups where the public key goes through a tunnel while the car connects directly to a second host under the same root domain.
- **Enrollment response reporting.** Step 7 and `/admin/enroll` now parse Tesla's `updated_vehicles` and `skipped_vehicles` response and list any skipped VINs and reasons (`missing_key`, `max_configs`, `unsupported_firmware`).
- **Wizard hardening.** `X-Ingress-Path` is trusted only from the Home Assistant Supervisor ingress proxy (`172.30.32.2`) and validated as a single-slash path. Step 1 validates domain and Fleet API URL before saving, and step 6b validates bare hostnames.

**Telemetry and MQTT**
- **Out-of-order and future-clock protection.** Each field tracks the vehicle timestamp so late readings from a network handoff do not overwrite newer ones. Readings stamped more than 30 seconds in the future drop their source timestamp and fall back to arrival order (fleet-telemetry #386), and restored snapshots drop future timestamps on load.
- **Shift state parsing.** Rejects `ShiftStateInvalid`, `ShiftStateUnknown`, and `ShiftStateSNA` instead of misreading them as `D`, and handles numeric protobuf enum values (`2=P, 3=R, 4=N, 5=D`).
- **MQTT efficiency and accuracy.** State and tracker publishes are deduplicated in memory with a 60-second QoS-0 refresh, cutting idle broker traffic. `OnConnectHandler` runs asynchronously with a publish timeout so reconnect storms cannot stall the Paho callback thread. `WindowStateInvalid` reports unknown instead of open, `charger_power` zeros when not charging, unknown `climate_on` no longer carries forward a stale on state, and `destination`/`origin` trackers clear their retained payloads when cleared.
- **TeslaMate mapping.** Added `IdealBatteryRange`, `ChargeCurrentRequest`, `ChargeCurrentRequestMax`, and `ChargerPhases` mapping; unified `DrivePower` between REST and WSS so residual DC power while parked no longer appears as charging power; bounded WebSocket read size and write deadlines.
- **Store persistence.** Periodic snapshot saves skip disk writes when state has not changed since the last save. State snapshots and recordings are written `0600`.

**Commands and health**
- **Command relay fixes.** An HTTP 401 from the proxy invalidates the cached access token and refreshes once immediately instead of failing until expiry. Rejected commands no longer consume the hourly rate-limit bucket. Proxy TLS now clones `http.DefaultTransport` so timeouts and HTTP/2 stay enabled.
- **Health and config.** `/healthz` follows derived state (so `report_asleep_when_idle` does not trip false 503 stalls), prints only the 4-character VIN tail in stall reasons, and runs the daily telemetry-config check even when the local Fleet API listener is disabled. Added `TGW_STREAM_PROXY_PORT` env override, graceful HTTP shutdown on SIGTERM, and pipe-safe embedded subprocess logging.
- **Dependencies and CI.** `gorilla/websocket` pinned to commit `d67f418` for GO-2026-6278. Release workflow now runs `golangci-lint` and `govulncheck` before building images.

## 0.2.2: the add-on wizard opens from the sidebar (2026-11-23)

- **Doors, windows and the lock within seconds.** Eco sent `DoorState`, `Locked` and the four windows at most every 5 minutes, and balanced and live every minute, so a door opened and closed stayed open in Home Assistant until the interval passed. Every profile now sends them when they change, at most every 5 seconds, and resends them every 10 minutes as eco did. The wizard's estimate rises more than the bill, because it assumes a value that changes at every interval. Enroll again (steps 6b and 7) to apply it.
- **Add-on wizard through the sidebar.** The wizard served only loopback when no password was set, but the Supervisor's ingress proxy connects from `172.30.32.2`, so the add-on answered every sidebar request with "forbidden: set a password to use the wizard over the network", and the add-on has no password option (#13). In the add-on the wizard now also serves that one address; other hosts on the hassio network are still refused, and standalone installs are unchanged.
- **Entity IDs on Home Assistant 2026.4 and later.** Home Assistant stopped reading `object_id` in MQTT discovery, so entity IDs followed the device and entity names instead of the keys: the battery level became `sensor.<car>_battery`, not `sensor.<car>_battery_level`. Discovery now also sends `default_entity_id` (`<domain>.<car>_<key>`, lowercase), which names new entities as before. `object_id` stays for older versions. Entities that already exist keep their IDs.
- **Wizard client secret from config.** The wizard used the client secret only from its own form, so `TGW_TESLA_CLIENT_SECRET` and its `_FILE` form did nothing there and the secret had to be typed into a web page. It now uses the configured secret when none was saved in the wizard; a secret saved in the wizard still wins, as its Fleet API URL does.
- **Wizard with the public key only.** When the private key lives only with the vehicle-command proxy, as in `docker-compose.yml` (`./proxy/private-key.pem`), the wizard saw no keypair: step 2 offered "Generate keypair", and generating replaced the registered public key without the confirmation. The public key on disk now counts as an existing keypair.
- **The wizard enrolls the configured cars.** Step 7 enrolled every car on the account, so a gateway configured for some of them paid for streams from the others. With vehicles configured (`TGW_VINS`), it enrolls those that are on the account, and step 7 lists them; with none configured, every listed car, as before.
- **eco sends the car's state.** Fields that no category named fell into "diagnostic", which eco turns off, so eco never sent the odometer, sentry mode, seat belts or hazard lights, 47 fields in all. They are now a "state" category: eco sends each when it changes, at most every 5 minutes, and never resends it, which adds a few cents a month per car. Balanced and live keep their cadence. Enroll again (step 7) to apply it.
- **Telemetry config check.** Tesla deletes a car's telemetry config at the billing limit, and configs expire. Either way the car stops streaming and looks asleep. With `fleet_api_url` set, the gateway reads each configured car's config once a day (`telemetry_config_check_hours`) and reports it in `/healthz` as `telemetry_config`: `ok`, or the problem per car (`missing`, `limit_reached`, `expired`, `expires_in_3d`). The read does not wake the car.
- **The command proxy's certificate is checked.** The gateway sends your OAuth token to the vehicle-command proxy with every command and used to accept any certificate. It now checks the certificate and its host name against `proxy_ca_file` (`TGW_TESLA_PROXY_CA_FILE`). `docker-compose.yml` mounts `./proxy/tls/cert.pem` for this, and the certificate must name `vehicle-command-proxy`. The add-on trusts the certificate it makes for its own proxy. `proxy_insecure_skip_verify` turns checking off and logs a warning on every start. `/healthz` shows `commands_proxy`.
- **Number ranges.** Charge limit, charging amps, climate temperature and speed limit refuse values outside their range instead of passing them to the car. Charging amps uses the maximum the car reports (`ChargeCurrentRequestMax` telemetry, or a fetched `vehicle_data`), otherwise 48 A. It was advertised as 32 A, which capped 48 A cars. The charge limit uses the car's reported minimum and maximum when known, otherwise 50 to 100%. Home Assistant's sliders show the same ranges, and update when the car reports new ones.
- **Unread states show as unknown.** A lock, binary sensor or plugged-in state that has never had a reading shows as unknown. It used to show unlocked, closed or unplugged. Lock, switch and cover states still keep their last real value through a short gap, such as a firmware install.
- **Drives with a stuck gear.** A car can report P and then drive with its gear never leaving P while speed and location keep streaming. TeslaMate saw a parked car and lost the whole drive. A speed of 3 or more that arrives after the last gear reading now counts as driving, and the car is reported in D. A later P or an active charge ends it. Home Assistant's shift state sensor reports D too.

- **Command guards.** Remote start needs the button's `PRESS` and a software install needs `INSTALL`; any payload used to run them. A VIN that is not letters and digits is refused before it reaches a URL. `NaN` and infinity are refused as numbers. The speed limit value needs the speed-limit PIN, like the speed limit switch. The trunk does not toggle on state restored from disk after a restart. A car's command queue holds at most 32 waiting commands.
- **Command topics.** A `state_topic_base` with more than one level (`teslafleet/home`) dropped every command. Two cars whose names give the same id (`Road Car`, `Road-Car`) are refused instead of sending to the first.
- **Wizard.** Requests from a sibling subdomain are refused like cross-site ones. Generating a key asks for confirmation whenever a private key file exists. Pasting a refresh token with no `token_cache` path is an error instead of "saved". Saves no longer share one temp file.

## 0.2.1: the add-on can use a real certificate (2026-10-18)

- **Add-on certificate.** New `tls_cert` and `tls_key` options read a certificate from Home Assistant's `/ssl` folder, `fullchain.pem` and `privkey.pem` by default. The wizard sends that chain to Tesla without a paste. The add-on had no way to set a certificate, so the car could not connect to it.
- **Certificate warning.** Without a certificate, or with files that do not load as a certificate and key, the gateway warns on every start that the car will not accept the self-signed fallback. It used to call this "tunnel mode", but a tunnel cannot carry the car's connection.
- **Pinned Tesla images.** The add-on image and `docker-compose.yml` use fleet-telemetry v0.9.5 and vehicle-command 0.4.1 by tag and digest, so a rebuild ships the same binaries. They used `latest`.

## 0.2.0: first release of the maintained fork (2026-10-18)

Changes since upstream's last add-on image, 0.1.8.

**Commands**
- **One at a time.** Commands for a car run in arrival order. A waiting set-state command takes a newer value, so a slider ends where it was released. Concurrent commands used to race.
- **Per-car limits.** At most 10 of one command and 10 wakes an hour, and no repeat of a set-state command within 60 seconds. Each limit is configurable; 0 turns it off.
- **Strict payloads.** Each actuator accepts only payloads it knows. `LOCK` with a trailing newline used to unlock the car, and an unknown payload turned Sentry, valet mode or PIN to Drive off.
- **Frunk and trunk.** Both covers show real state, and a close command no longer opens the frunk.
- **Retained commands.** A retained message on a command topic is an old request. It is dropped.
- **Rate limits.** A 429 from Tesla is retried once, after the delay it names.
- **Bundled proxy.** The add-on starts the vehicle-command proxy it ships. Commands never worked in the add-on before.
- **One token owner.** Tesla rotates the refresh token on every use. With commands on, the wizard uses the relay's token instead of refreshing its own. A rotated token that could not be saved shows in `/healthz`.

**Home Assistant**
- **Locks.** A locked car showed as unlocked.
- **Availability.** Entities go unavailable when the gateway stops. State is retained, so it survives broker and Home Assistant restarts.
- **Missing values.** A sensor the car stops sending, or reports as invalid, shows as unknown instead of its last value. Switch, cover and lock states keep their last value through short gaps, such as a firmware install.
- **Enum sensors.** An absent value no longer logs a warning on every message.
- **Rediscovery.** Every entity returns after the broker loses its retained configs.
- **Charging and plug state.** Residual DC power no longer reads as charging. A stale charge-port latch no longer reports a cable.
- **Online sensor.** Follows the car's state. It read true for a sleeping car.

**TeslaMate**
- **Car model.** `car_type` comes from the VIN. It was hard-coded to Model 3.
- **Drive power.** Reported from pack voltage and current while driving. It was always 0. Requires `PackVoltage` and `PackCurrent` in the enrollment.
- **Battery level.** Displayed and usable charge are separate and rounded as the Fleet API rounds them, so the cold-battery indicator works.
- **Positions.** Frames carry the time of the observation. A stalled feed was stamped as a run of fresh positions at the end of a drive.
- **Climate.** `is_climate_on` is reported.
- **Discovered cars.** A car found on the stream no longer crashes `vehicle_data`, and it can stream.
- **Restarts.** A restored snapshot no longer holds a sleeping car online or in gear.

**Onboarding and add-on**
- **Enrollment.** Step 7 sends the `{vins, config}` envelope with the certificate chain Tesla requires. It used to crash the proxy ([upstream #1](https://github.com/LasseLegarth/community-teslafleet/issues/1)).
- **Fleet API URL.** Step 1 and the add-on options take the regional URL ([upstream #3](https://github.com/LasseLegarth/community-teslafleet/issues/3)).
- **Add-on options.** Client ID, client secret, refresh token and Fleet API URL can be set, so commands can be turned on.
- **Signing key.** Replacing the key asks for confirmation. Every paired car trusts the old one.

**Security**
- **Endpoints.** `/debug/state` is off by default. Enrollment and paid Fleet API fetches require a token.
- **Wizard.** Without a password, it answers only on loopback; Home Assistant ingress still works (Wrong; see 0.2.2.) Cross-site form posts are refused.
- **Secrets.** Any string setting can be read from `<VAR>_FILE`. Tokens are kept out of logs, and child processes no longer inherit credentials.
- **WebSocket.** A browser `Origin` must match the host.
- **Dependencies.** Go 1.26.9, go-chi 5.5.0 and current `golang.org/x` packages. govulncheck is clean.

**Reliability**
- **Health check.** `/healthz` reports readiness per car. It returned a fixed `ok`.
- **Startup and shutdown.** A down MQTT broker no longer blocks startup. The state snapshot is saved before exit.
- **Errors.** Write and flush failures are logged instead of dropped.
- **CI.** Tests, lint and govulncheck run on every push. A release publishes images only after its tests pass.

**Docs**
- **Cloudflare Tunnel.** It cannot carry the car's connection, which uses mutual TLS. The README said it could. It still works for the public key.

The detailed record of each change is [FORK.md as of 0.2.0](https://github.com/sqmagellan/community-teslafleet/blob/2f2c8b5/FORK.md).
