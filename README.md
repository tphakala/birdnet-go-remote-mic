# BirdNET-Go Remote Mic

[![CI](https://github.com/tphakala/birdnet-go-remote-mic/actions/workflows/ci.yml/badge.svg)](https://github.com/tphakala/birdnet-go-remote-mic/actions/workflows/ci.yml)
[![codecov](https://codecov.io/gh/tphakala/birdnet-go-remote-mic/branch/main/graph/badge.svg)](https://codecov.io/gh/tphakala/birdnet-go-remote-mic)
[![Go Version](https://img.shields.io/github/go-mod/go-version/tphakala/birdnet-go-remote-mic)](go.mod)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/tphakala/birdnet-go-remote-mic/badge)](https://scorecard.dev/viewer/?uri=github.com/tphakala/birdnet-go-remote-mic)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Sponsor](https://img.shields.io/github/sponsors/tphakala?logo=githubsponsors&color=ea4aaa&label=Sponsor)](https://github.com/sponsors/tphakala)

**Stream a local microphone to [BirdNET-Go](https://github.com/tphakala/birdnet-go)
over your network.** One pure-Go binary captures audio from a microphone
attached to a small Linux host, encodes it (Opus for birdsong, raw PCM for
ultrasonic recording), and publishes it as a standard RTSP/RTP stream. Point
BirdNET-Go at that stream and it ingests the audio like any other RTSP source.

There is nothing else to run: no ffmpeg, no separate media server, no glue
scripts. Install the binary, enable a capture device from the built-in web UI,
and add the stream's RTSP URL to BirdNET-Go. It runs happily on a Raspberry Pi
Zero 2 W (arm64) or an older 32-bit Pi (arm), the same class of hardware
BirdNET-Go itself runs on.

![The BirdNET-Go Remote Mic dashboard: live per-channel level meters, per-device stream state, and copy-ready RTSP URLs](assets/dashboard.png)

## What it does

- **Captures** audio from any number of local devices (USB or I2S) with no
  transcoding glue, one binary per host serving one RTSP stream per device.
  Devices that expose only 24-bit or 32-bit PCM (such as many USB microphones)
  are captured at their native depth and reduced to 16-bit for the stream.
- **Encodes** for two jobs over one protocol:
  - *Normal audio* uses Opus at 48 kHz, mono or stereo, low bandwidth for
    ordinary birdsong.
  - *Ultrasonic* uses raw PCM (L16) at high sample rates (up to 256 or 384 kHz)
    for bat detection, where no lossy codec can carry the signal. On a LAN the
    uncompressed bandwidth is a non-issue (~4 Mbit/s at 256 kHz mono).
- **Streams** over a self-implemented RTSP/RTP server, TCP-interleaved by
  default so the audio arrives lossless and firewall-friendly. ffmpeg, VLC, and
  BirdNET-Go's own ingest client all play it.
- **Advertises itself** on the LAN over mDNS / DNS-SD with everything needed to
  adopt the stream. Automatic discovery on the BirdNET-Go side is still to come,
  so for now you add the stream to BirdNET-Go by its RTSP URL.
- **Manages itself** through a built-in HTTPS web UI: enable devices, watch live
  levels, copy RTSP URLs, and set an access token, with no config-file editing.

## Install

Prebuilt releases for Linux **amd64**, **arm64**, and **32-bit arm** (ARMv6,
for older Raspberry Pis) are on the
[releases page](https://github.com/tphakala/birdnet-go-remote-mic/releases).
Every method below installs the same `remote-mic` binary; pick whichever suits
the host.

### Homebrew (Linux)

```sh
brew install tphakala/tap/birdnet-go-remote-mic
```

Upgrade later with `brew upgrade birdnet-go-remote-mic`.

### Debian, Ubuntu, Raspberry Pi OS (.deb)

Download the `.deb` for your architecture from the
[latest release](https://github.com/tphakala/birdnet-go-remote-mic/releases/latest)
and install it:

```sh
sudo apt install ./birdnet-go-remote-mic_*_linux_arm64.deb   # or _amd64
```

The package installs `/usr/bin/remote-mic` and starts nothing on its own. Set up
the service when you are ready (see [Run at boot](#run-at-boot-systemd-service)):
run from the package, `sudo remote-mic service install` runs `/usr/bin/remote-mic`
in place, so apt is what updates the appliance. To update, download the newer
`.deb` and install it the same way; the service restarts onto the new version.
There is no APT repository yet, and no one-button update for this install.

Upgrading from a release that copied the binary to `/usr/local/bin`: after
installing the new `.deb`, run `sudo /usr/bin/remote-mic service install` once
(by its full path, since a bare `remote-mic` may resolve to the old copy). It
points the service at the packaged binary, removes the updater units and the
old copy, and restarts the service. It refuses while an update is running, and
refuses to replace a copy newer than the package unless you pass
`--allow-downgrade`. Removing the package (`apt remove`) stops and disables the
service; run `sudo remote-mic service uninstall` first to remove the unit too.

### Tarball

Download the `.tar.gz` for your architecture, unpack it, and put the binary on
your PATH:

```sh
tar xzf birdnet-go-remote-mic_*_linux_arm64.tar.gz
sudo install -m 0755 remote-mic /usr/local/bin/remote-mic
```

A binary run this way is never replaced by an update. To get one-button
updates, install it as a service with `sudo remote-mic service install` (see
[Run at boot](#run-at-boot-systemd-service)).

### Build from source

Requires Go (version in `go.mod`) and Node 26 (for the web UI; its unit tests
use Node's built-in TypeScript type stripping):

```sh
git clone https://github.com/tphakala/birdnet-go-remote-mic
cd birdnet-go-remote-mic
task build:arm64     # or build:amd64, or build:arm for 32-bit Pis
# the binary lands in bin/remote-mic-<arch>
```

Once the binary is installed, [run it at boot](#run-at-boot-systemd-service)
with `sudo remote-mic service install`, then open the web UI and enable a
device.

## Web UI

A built-in HTTPS management UI (default `:8443`) runs alongside the streams. The
**Dashboard** (shown above) lists every capture device with live per-channel
level meters, stream state, negotiated rate, channel count and capture period, the RTSP URL with
one-click copy, and counters for dropped frames and capture overruns. The
Dashboard's **Available Devices** list enumerates capture hardware on the host
that is not streaming yet, so you enable a device straight from the browser
with no config-file editing.

The UI is HTTPS only. A plain `http://<host>:8443/` request is redirected to
`https://` on the same port, and the browser then shows the self-signed
certificate warning until the certificate is trusted. Port 80 does not redirect.

A capture overrun (an ALSA xrun) means the capture fell behind the sound card
and its buffer (at least 1 s where the driver allows it) filled before it
was read, so audio was lost on every stream of that device; it usually points
at a busy host or an unstable USB connection (a
recovered system suspend counts as one too). With notifications on (the
default), five overruns within five minutes raise a warning notification, which
clears after five minutes without one. On a `file:` device an overrun means
playback fell behind real time and restarted its clock instead; no audio from
the file is skipped, and the same warning then points at a busy host or slow
storage.

![The System tab: host telemetry, per-device stream status, and network and discovery settings](assets/system.png)

The **System** tab covers host information (platform, CPU, memory, temperature,
disk), per-device stream status, the network and discovery settings, and the
Access Control card for setting or rotating the shared access token.

The **About** tab shows the running version, where to report a bug or ask a
question (with a button that copies the version and host details a bug report
needs), and the license of remote-mic and of every third-party component built
into it.

The theme menu in the header picks **System** (follow the operating system's
light or dark setting, the default), **Light**, or **Dark**. The choice is kept
per browser and applies at once in every open tab.

## Discovery

Each configured device is advertised as its own mDNS/DNS-SD `_rtsp._tcp`
instance (so `avahi-browse -r _rtsp._tcp` and `dns-sd -B _rtsp._tcp` see them
all), with TXT records that carry everything needed to adopt the stream:
`codec`, `rate`, `ch`, `path`, `auth` (`token` when an access token is required,
else `none`), and a `txtvers`. It sends goodbye packets on shutdown so stale entries
clear promptly. When a config save starts, stops, or restarts a device, a
hardware-change retry starts one, or a device restarted by the automatic retry
counts as recovered (it has kept serving for 60 seconds, see Multi-device
behaviour), the whole advertisement is rebuilt, because
the responder cannot retire a single service; a retry or hardware change that
would advertise exactly what is already advertised skips the rebuild. A
device that dies mid-run stays advertised until the next rebuild (see
Multi-device behaviour). If the responder cannot start (its socket cannot be
opened, or registering a name fails), it is retried with a growing delay
(5 s, 30 s, 2 min, then every 5 minutes) until it runs. Automatic
discovery on the BirdNET-Go side is not available yet, so for now you add each
mic in BirdNET-Go by its `host:port` plus path; the advertisement is already in
place for when that support lands. Set `discovery.enabled: false` to turn the
advertisement off.

## Usage

The appliance is a single binary. Apart from `serve` and `version`, commands
are grouped by what they act on (`remote-mic <noun> <verb>`):

```bash
remote-mic                  # capture and serve (the default; same as `serve`)
remote-mic devices list     # enumerate capture devices (id, address, label)
remote-mic token generate   # create the access token, save it, print it
remote-mic token get        # print the current access token
remote-mic service install  # install and enable the systemd service (run at boot)
remote-mic version
```

`remote-mic help` lists the commands; add `-h` to `serve` or to a `token` or
`devices` command for its flags. Commands that read the config take
`--config`, which defaults to the `REMOTEMIC_CONFIG` environment variable,
then to the config of the installed service, then to `config.yaml` in the
working directory. On an installed appliance every command therefore acts on
the service's config from any directory without `--config`; when that means a
`config.yaml` in the working directory is ignored, the command says so on
stderr (not with `--quiet`). An empty `--config` is an error.

The installed service's config is read from `remote-mic.service` and its
drop-ins only where that is certain: the unit must be exactly what `service
install` wrote, and a drop-in that changes the environment, the account, the
program or how paths resolve must be a plain override in
`/etc/systemd/system/remote-mic.service.d/` (or another `remote-mic.service.d`
directory) holding only `[Service]`, `Environment=` lines of plain words (no
quotes, `$`, `%` or backslashes) and `User=name` lines. Anything else, such as a unit edited with `systemctl edit
--full`, an `EnvironmentFile=`, or a config under `/tmp`, `/home` or `/run`,
makes a command stop and ask for `--config` rather than guess. The files are
what count, so an override takes effect for the commands at once, while the
running appliance picks it up only when it restarts.

Run by hand as an account other than the config's owner, `serve` refuses, as
the token commands do, and names the command to run instead; a start by
systemd is not checked. A unit you wrote yourself that sets neither
`--config` nor `REMOTEMIC_CONFIG` still reads `config.yaml` in its
`WorkingDirectory=`.

### Run at boot (systemd service)

To run the appliance at boot, install it as a systemd service:

```bash
sudo remote-mic service install
```

This creates a dedicated `remote-mic` system user (added to the `audio` group
for device access), copies the binary to `/usr/local/bin/remote-mic` (run from a
`.deb` install, it uses `/usr/bin/remote-mic` in place instead, with no copy and
no updater, see above), writes and
enables `/etc/systemd/system/remote-mic.service`, and starts it. The service
reads its config from `/etc/remote-mic/config.yaml` and keeps its management
certificate under `/var/lib/remote-mic`, both owned by the service user. There
is no config file on a fresh install, so open the web UI and enable a device;
the zero-config first start writes the file for you.

It also installs the root updater behind [one-button updates](#updates):
`remote-mic-update.path` watches `/var/lib/remote-mic/update/` and starts
`remote-mic-update.service` when the appliance stages a release there.
Re-running `service install` on an existing install adds them, and the running
appliance offers the one-button update within about half a minute, without a
restart. A re-run that changes `--state-dir` is the exception: the running
appliance keeps staging into its old state directory, so the button stays off,
with a hint to restart the service, until it restarts. Since the appliance updates the
installed copy, an unpacked tarball or package binary is often older than it:
`service install` refuses to replace a newer installed binary with an older
one and names the installed version. Run `service install` from the installed
binary instead (by default `sudo /usr/local/bin/remote-mic service install`),
or pass `--allow-downgrade` to go back on purpose.

Run it as a normal user: `install` re-runs itself under `sudo` and prompts for
your password for the privileged steps. Flags override the defaults (`--user`,
`--config`, `--state-dir`, `--bin-path`, `--allow-downgrade`, and `--no-start` to enable without
starting). Re-running `install` without them keeps the values of the unit it
installed before, and says which it kept; if that unit was edited by hand, it
asks for all four flags. `uninstall --purge` prints what it removes first, and
removes a user, config, state directory or binary other than the defaults
only when the flag names it, since `install` may have reused an existing
account or directory. Manage it afterwards:

```bash
remote-mic service status                    # enabled at boot? running now?
sudo remote-mic service uninstall            # stop, disable, remove the units (keeps config)
sudo remote-mic service uninstall --purge    # also remove config, state, binary, and user
```

The installer targets Debian-family systems (Debian, Ubuntu, Raspberry Pi OS)
and works on any systemd host.

`serve` switches its threads to the `SCHED_BATCH` scheduling policy at startup,
which needs no privileges (a refusal is logged and serving goes on): a thread
that wakes no longer preempts the running one, which saves CPU on single core
boards such as the Pi Zero W. A service started under another policy (realtime
or idle, for example with `CPUSchedulingPolicy=` in a drop-in or with `chrt`)
keeps it.

The unit also sets `CPUWeight=1000` (the systemd default is 100), so when the
CPU is busy the appliance gets its share before the other system services,
which keeps the encoder running on a single core board. An idle CPU is shared
as before. The weight ranks system services against each other only: programs
started from a login session, over ssh or on a desktop, compete with all system
services together as one group. While it is set, neither `Nice=` nor the idle
policy ranks one system service against another; use `CPUWeight=` for that too.

An install made by an earlier release gets it by updating, re-running `service
install` and restarting the service, or with a drop-in of its own, such as
`/etc/systemd/system/remote-mic.service.d/cpu.conf`:

```ini
[Service]
CPUWeight=1000
```

Then run `sudo systemctl daemon-reload` and `sudo systemctl restart remote-mic`.

When it runs from a unit an earlier release wrote that lacks a setting like
this one, the appliance says so at startup, in the notification bell and the
journal, with the command that fixes it; it cannot tell for a unit edited by
hand or one whose `ExecStart=` a drop-in replaces.

### Zero-config first start

With no config file, the appliance boots with defaults and no devices, so the
web UI comes up empty. Open it and the **Available Devices** list shows the
host's capture hardware; enable a device there and the appliance writes the
config file for you. Nothing to hand-edit.

### Config file

One binary per host serves any number of capture devices: each entry in the
`devices:` list gets its own RTSP path on the shared `listen` port and its own
mDNS instance. To configure it by hand instead of using the web UI:

```yaml
listen: ":8554"
discovery:
  enabled: true
auth:
  token: ""              # set a token to require credentials (see Authentication)
updates:
  check: true            # daily check for a newer release (see Updates)
notifications:
  history: false         # true keeps the event history across restarts (see Event history)
devices:
  - name: garden-mic       # unique instance name; also the mDNS label
    device: "usb:1235:8218:s=S1A2B3C4:if=0,0"   # from `remote-mic devices list`
    path: /garden          # unique RTSP path; defaults to /stream
    mode: opus             # "opus" (48 kHz, mono or stereo) or "pcm" (L16, any rate, ultrasonic)
    rate: 48000
    channels: [1]
    format: s16
    opus:
      bitrate: 64000
  - name: ultrasonic-mic   # add as many devices as the hardware supports
    device: "usb:16d0:06f3:p=0000:01:00.0-1.1:if=0,0"
    path: /bat
    mode: pcm
    rate: 256000
    channels: [1]
    format: s16
```

A device's `device` value names the physical hardware, not its ALSA card
number. The kernel numbers cards in probe order, so `hw:3,0` can be a different
microphone after a reboot or a replug. Copy the id from `remote-mic devices list`
(or let the web UI write it):

- `usb:<vendor>:<product>:s=<serial>:if=<interface>,<device>` names a USB unit
  by its serial and follows it to any port.
- `usb:<vendor>:<product>:p=<port>:if=<interface>,<device>` names the physical
  port a USB device is plugged into. It is used for a device with no serial, and
  for identical units that report the same serial.
- `hw:CARD=<card id>,DEV=<device>` names a built-in or virtual card by its
  kernel card id.
- `file:<absolute path>` plays a FLAC, Opus or WAV file, or a directory of
  them, in a loop at real-time pace, for testing. It can be set in the config
  file only; the web UI and the management API cannot add one.

A file source must match the device `rate` (Opus files are 48 kHz). Its channel
count comes from the first playable file; files that do not match, or have no
audio, are skipped and logged once. A missing path or a pass with no playable
file shows the device as down, and it retries on its own. So does an open that
gets no answer from the filesystem within 5 s (a hung network mount); each such
open holds up the other devices for at most those 5 s, and stopping a device
whose mount hangs holds them up for at most 1 s. Under the installed
service the path must be readable by the service user and not under `/home`,
`/root`, `/run/user`, `/tmp` or `/var/tmp`, which the unit hides from it
(`--check` flags such a path, and the device's error names the directory);
prefer local storage over a network mount.

A card-index id such as `hw:1,0` still works (offered when the host has no
stable form: no sysfs in a minimal container, or a USB device with neither a
serial nor a derivable port), but the web UI and `--check` flag it. A device
whose id matches nothing is reported as not connected, and one whose id matches
two units (identical devices sharing a serial) as ambiguous; the appliance never
opens a different device in its place. Give each of the two units its own port
id, not just one; `remote-mic devices list`, the web UI, and the ambiguity error
(shown by the web UI and `--check`) all name the port id to use.

A name, id or path set through the web UI or the management API is limited to
128 characters for a device name and a stream path, and 2048 for a device id. A
config file that exceeds them still loads, so an upgrade never stops an
appliance from starting, and a value already in the file does not block other
changes; only a new over-long value is refused. An mDNS service name is one
DNS label (63 bytes), and the appliance keeps 6 of those free for the
` (N)` suffix the responder adds when another host already uses the name, so
it advertises at most 57 bytes: a longer device name is cut, keeping the
stream path it gets for a device with several streams (a path that alone is
longer is cut too). Names that would then be the same (compared without
ASCII case, as DNS compares them) are kept apart: the later one in config order
advertises with a ` #2` suffix (` #3` and so on for more), its name cut
further to make room.

Serve flags override the loaded config for that run (precedence: flag over
config over default), which is handy for relocating ports on a host where the
defaults are taken:

```bash
remote-mic --config config.yaml --listen :8554 --mgmt-listen :8443
remote-mic --config config.yaml --check   # validate config, show what each device id resolves to, then exit
```

Then pull each stream at `rtsp://<host>:8554<path>`, for example
`rtsp://<host>:8554/garden`. A single-device config is just a one-entry list.
Several clients can play one stream at once, up to 8 per stream, for example two
BirdNET-Go instances. The stream is encoded once and shared: an extra client
adds no encoding work, only its own packetizing, sending, a bounded queue and
bandwidth. A client that falls behind loses its own frames, not the others'.

### Event history

The **Events** page lists what happened since the appliance started. That list
is in memory only, so a restart empties it. To see what happened before a
restart as well, turn on `notifications.history` in the config, on the System
tab, or with `PATCH /api/v1/config`. It is off by default. With it on:

- Events of earlier runs appear on the Events page apart from the current ones,
  read-only, and in `previousNotifications` of `GET /api/v1/notifications`. They
  never raise an alert again.
- Turning it on saves what happens from then on, not what the page already
  lists.
- Up to 500 of the newest events, over all runs, are kept, subject to a limit of
  256 KiB as well, so long names can leave room for fewer. The oldest are
  dropped to stay within both limits, never because of their age.
- They are in a file beside the config, named after it: `config.yaml` has
  `config.yaml.events.jsonl` (mode 0600, readable only by the service user), in
  `/etc/remote-mic` for the installed service. Each config has its own history,
  also when several share a directory. A symlink to a config leads to the
  history of the config it points to.
- A backup or copy of the config directory includes the saved events. Moving or
  renaming the config leaves its old history file behind; move it along, or
  delete it.
- An appliance stuck in a quick restart loop adds at most 100 events. They
  usually push out no more than that many of the oldest, but can push out more
  when the 256 KiB limit is reached first. Of runs that end within five minutes,
  at most five in a row are saved, with up to 20 events each, and one that
  repeats another of them is not saved at all. Longer runs are subject only to
  the two limits above, so many of them can still displace older events.
- Saved are the time, severity, category, title, and the device name or stream
  path. The message is not saved, and neither are client addresses, tokens or
  audio. Without an access token, anyone on the network can read the saved
  events, as they can the current ones (see Authentication).
- To spare an SD card, events are written at most every 5 minutes, and once more
  on an orderly shutdown or restart. A power cut or a crash can lose up to the
  last 5 minutes.
- Times are the appliance's clock when the event happened. On a host without a
  real-time clock they can be wrong for events before its time was synced.

Setting `notifications.history` to `false`, or turning off the switch on the
System tab, makes the appliance delete the saved events. That happens just after
the setting is saved. If it fails, a warning notification says so and the
appliance tries again every 5 minutes and after a restart. Until the file is
gone, the API and the System tab refuse to turn history on again, so that old
events cannot come back. A config file edited by hand is not checked like that:
before setting `true` again there, make sure the file is gone. Backups and
copies are never deleted.

A missing setting (the line removed, or lost with the config file) only stops
saving and leaves the file: set `false`, or stop the appliance and delete the
file. If the setting comes back to `true` in the same run, the events in between
are saved too. If the file cannot be read or written, a warning notification says so and
the appliance retries every 5 minutes; streaming is not affected. Damaged lines
are skipped and gone after the next save.

While the management API is disabled, including by an edit the running appliance
picks up, it neither saves, shows nor starts deleting events. Without its run
lock it leaves the file alone too, and a warning says so when history is on or
there is a file to delete. `service uninstall` leaves the file in place, and
`uninstall --purge` removes it.

## Updates

With the management API enabled, the appliance checks once a day for a newer
release (a few minutes after it starts, then about every 24 hours) and raises
an "Update available" notification naming the release notes URL. The latest
known version, the last check and any error are in `GET /api/v1/system` under
`update`, and `POST /api/v1/system/update/check` checks right away. Turn checks off with
`updates: {check: false}` in the config or `PATCH /api/v1/config`; with them
off the appliance makes no outbound update request at all. A check that fails
(no network, GitHub down) logs one line per kind of failure and retries later;
it never raises a notification and never affects audio. A latest release
without its signed manifest (the release workflow marks a release latest only
after the manifest is attached and verified, so this means one marked latest
by hand or before that rule) is not a failure: the System page says there is no update information
yet, keeps any update already found, and the periodic check asks again after
an hour.

In the web UI, the System Information card on the System page has a Network
group that lists each wired and Wi-Fi link that is up with its IP addresses
and, for Wi-Fi, the network name, signal strength and band (read on request,
never in the background). The card also shows the running and newest versions,
the last check and when the next one is due, with a switch for the daily check
and a Check Now button. Where the installation can update itself it offers an
Update button. The page stays usable while the release downloads,
shows the install while the appliance restarts, and reloads once the new
version answers; any other open page is told to reload. Otherwise the card
shows how to update by hand.

Every release publishes a manifest signed with the project's release key, and
the appliance acts only on a manifest that verifies against the key compiled
into it, and only on a version strictly newer than the one it runs.

An appliance installed with `sudo remote-mic service install` can update
itself: `POST /api/v1/system/update` downloads the release for its platform,
checks it against the signed manifest, and hands it to the root updater. The
updater verifies it again with its own copy of the key, keeps the current
binary as `/usr/local/bin/remote-mic.prev`, installs the new one and restarts
the service, which drops connected streams for a few seconds. If the new
version does not come up within two minutes and stay up for ten seconds, or
the updater is stopped before it has, the updater puts the previous binary
back and restarts it, and the appliance reports the rollback in the
notification bell. An update cut off by a power loss is rolled back the same
way when the updater next starts, even after a reboot, unless you run
`service install` first: it replaces the binary and discards the interrupted
update (it warns), so the rollback does not put an older binary over the new
install. The appliance itself
never gets write access to its own binary. A symlink at the binary's path is
replaced by the binary itself (install warns; the file it pointed to is left
unchanged). `service install` refuses a bin path whose directory, or any
directory above it, can be written by anyone but root. If the installed
binary still is not root-only after install hands the config and state
directories to the service user, install warns and installs the service
without the updater, and the updater checks again before it acts. After
fixing the permissions, re-run the install with the full path of the release
binary you installed from, for example
`sudo /path/to/release/remote-mic service install` (without `--no-start`, or
the updater waits for the next boot); that also revives an updater that
stopped after repeated failures. Some older Debian installs keep
`/usr/local/bin` group-writable (`root:staff`, mode 2775); run
`sudo chmod 755 /usr/local /usr/local/bin` there, or pass `--bin-path` to
install elsewhere.

`service install` hands the config and state directories to the service user
and refuses a file in them that has a second hard link, which would hand
whatever else that link reaches to the service user too; remove the extra link
and re-run it. It also refuses a config or state directory (or the `update`
directory in the state directory) that is, through a symlink or a bind mount,
a directory on the way to the bin directory: the bin directory, a directory
above it, or one a symlink on its path leads through. `service uninstall
--purge` refuses the same before it removes anything, and also refuses while
something is mounted inside the config or state directory, since removing the
directory would delete what is on that mount; unmount it first. `service
install` removes an update request left in the `update` directory (with a
warning) so the updater does not start on a request nothing tracks.

`service install` and the updater take one lock (`<bin-path>.lock`) while they
replace the binary, so running install during an update waits for it to finish
(up to five minutes) instead of overwriting it. An updater from a release
before that lock does not take it.

A self-update replaces only the binary; the systemd units stay as `service
install` wrote them. Re-running `sudo /usr/local/bin/remote-mic service install`
writes them again, which is how an existing install picks up unit changes from a
newer release; the running appliance keeps its old settings until it restarts (after a
changed state directory, with the update button off meanwhile).

An install set up with `sudo remote-mic service install` updates with the
button, whatever it was installed from (tarball or Homebrew). A binary
run by hand, or a package manager's own copy, is never replaced: it shows the
update and the command to install it instead (`update.upgradeHint`). A `.deb`
install runs the packaged binary in place and updates with apt, so it has no
button. After `service install` from Homebrew, the service runs its own copy
(by default in `/usr/local/bin`, see `--bin-path`), which updates itself; the
package's copy does not. Passing `--bin-path` from the `.deb` binary makes a
copy the same way, with a warning, and gives up apt updates for that copy. An install that warned it was installed without
automatic updates has no button until that is fixed and `service install` is
run again. When a re-run of `service install` leaves the updater out, the
running appliance stops offering the button within about half a minute, and an
Update pressed before then is refused at once. A re-run that moves the state
directory does the same until the appliance restarts, with a hint to restart
it. The button is also off, and the hint says what to fix, while anyone
but root could change the service's binary or a directory above it; the hint
then names no command that runs that binary as root, only the permissions to fix and to
re-run the install from the release binary. If the appliance restarts before
the updater has taken an update it asked for, it withdraws the request at
startup and reports the update as failed, unless the version it asked for, or a newer one, is already running; start it again.
The button is refused while the install journal (`<bin-path>.pending`) is
beside the service binary: the updater keeps it from the swap until the new
version is confirmed healthy, and recovers from it (restarting the appliance)
after a cut off install.

## Authentication

By default the appliance is open: anyone on the network can pull the streams
and use the management API and web UI. Set a shared access token to require
credentials everywhere at once.

The quickest way is `token generate`: it creates a strong token, writes it
into the config, and prints it.

```bash
remote-mic token generate           # create, save, and print a token
remote-mic token generate --force   # rotate: replace the existing token
remote-mic token get                # print the current token (for the web UI login)
remote-mic token set < token.txt    # use a token of your own (prompts when run in a terminal)
remote-mic token clear              # remove the token and return to open access
```

`token get` prints only the token, so `TOKEN=$(remote-mic token get)` works in
scripts. `token set` never takes the token as an argument, which would leave it
in shell history and the process list: it reads stdin, or prompts twice without
echo in a terminal. `token clear` asks for confirmation in a terminal and needs
`--yes` otherwise.

`generate`, `set`, and `clear` work whether or not the appliance is running.
While it runs, they send the change through its management API, so it applies
immediately, exactly like the web UI's Access Control card. A running appliance
holds a lock file beside its config (`config.yaml.lock`) that records where the
API listens. When the appliance is stopped, the commands edit the config file
and the change applies at the next start. An appliance running without its
management API has no config writer, so the commands edit the file too and the
running process keeps its current token until it restarts. An API that failed
to start (for example on a certificate it could not read), or whose listener
stopped while running, is retried in the background, 30 seconds after the
failure and then less often, up to every 10 minutes (an API that stops again
within 10 minutes of coming back resumes that backoff rather than starting
it over); each attempt applies an edited config file, even one that still
cannot bring the API up, and binds the `management.listen` address and reads
the certificate from the `cert_dir` that file sets, so fixing a port in use
or a certificate path in the file needs no restart. A file that sets
`management.enabled: false` ends the retry. Serve flags (`--mgmt-listen`,
`--cert-dir`, `--management`) still override the file. A command run while
the appliance is still starting up, before it has published where its API
listens, while one of those background attempts runs, or in the seconds
after its API stops while that API drains (up to about 10 seconds with a
browser open), asks you to retry in a few seconds; so does a command run
while another token command is changing the same config with no appliance
running. While an appliance runs without its management API, two commands
editing the file at once take turns on a second lock file
(`config.yaml.lock.edit`), so neither change is lost.

The config is written 0600, so run the commands as the account the appliance
runs as, the one that owns the config file (`remote-mic` for the installed
service), for example `sudo -u remote-mic remote-mic token generate`.
`generate`, `set`, and `clear` refuse to run as any other account, root
included, because a lock file or config written by another account is one the
appliance's own account can no longer open; the error names the owning account
and the command to run instead. A command that cannot read the installed
service's config names the service's account and the command the same way.
When the config does not exist yet, the check uses the owner of the directory
that will hold it, except in a shared directory (sticky or world-writable,
such as `/tmp`), where that owner says nothing about the appliance's account
and the command is not refused. A group-writable directory owned by another account (say
root-owned, mode 0770, group `remote-mic`) is not treated as shared; create the
config there as the appliance's account first, or keep the installer's layout,
where the directory belongs to the appliance's account.

You can also set it by hand:

```yaml
auth:
  token: "<replace-with-your-own>"   # 12-128 characters of letters, digits, . _ ~ -
```

The angle-bracket placeholder deliberately fails validation (angle brackets are
outside the allowed set), so a half-edited config refuses to start rather than
serving on a non-secret. The web UI does it for you too: go to System, open the
Access Control card, and press Generate then Save. The change applies
immediately, no restart: the running RTSP server and API start asking for the
token on the next request, and the mDNS TXT record switches to `auth=token`.
Clearing the token returns the appliance to open access. The UI warns with a
banner while access is open.

One token gates both surfaces:

- Management API and web UI: send it as a bearer credential. `/api/v1/healthz`
  stays open for liveness checks and the web UI's own static files stay open so
  the login screen can load; every other `/api/v1` route answers 401 without it.

  ```bash
  curl --cacert mgmt-cert.pem -H "Authorization: Bearer <your-token>" https://<host>:8443/api/v1/status
  ```

  The appliance generates its own certificate (`mgmt-cert.pem`, beside the
  config file by default), so copy that file to the client and verify against
  it. Reach the appliance by IP, by its bare hostname or by its `<hostname>.local`
  name: the certificate covers all three. `curl -k` works with any host form,
  but it skips verification entirely, which lets anything on the network
  impersonate the appliance and collect the token: keep it for local testing
  only.

  Always use `https://`. A request sent to `http://` carries its bearer token in
  clear before the appliance can redirect it, and `curl -L` drops the
  `Authorization` header when it follows that redirect to another scheme.

- RTSP stream: standard Digest authentication with the token as the password
  and any username (`mic` by convention), so the usual URL form works in
  BirdNET-Go, ffmpeg, VLC and GStreamer:

  ```bash
  ffprobe -rtsp_transport tcp rtsp://mic:<your-token>@<host>:8554/garden
  ```

  On the Dashboard, a device card's Copy URL button includes the credentials
  when a token is set and this browser is signed in.

Notes: enabling a token, or rotating one, stops existing streams. A connection
that is actively receiving audio is dropped as soon as the change lands, within
a frame or so; the server tears it down rather than re-authenticating it in
place, so the client has to reconnect with the current token. BirdNET-Go retries
on its own, while ffmpeg and VLC exit and need restarting with the new
credentials in their URL. A connection that is not currently streaming, one
still negotiating or set up but idle, is instead re-challenged on its next
request, which for a mostly-idle client is when its keepalive next falls due: up
to about 30 seconds with the default 60 second session timeout, measured with
ffmpeg. A client that does not present the current token is disconnected and
stops counting as a client of the stream. Restart the appliance if you need
every idle session cut at once. One exception: a management event stream
(GET /events) opened before the change keeps running, because the bearer token
is checked once when the stream starts, not per event.
As for what crosses the wire: the bearer token rides inside TLS (the API is
HTTPS with a self-signed certificate), and Digest never sends the token at all,
only an MD5 response over it. That MD5 exchange travels over plain TCP, so it is
brute-forceable offline, and the audio itself is unencrypted. This is the threat
model of a home-network appliance: the token keeps casual listeners and stray
clients out, it is not a substitute for network isolation on a hostile network.

## Debugging

Play or inspect the stream with standard tools (TCP-interleaved transport):

```bash
ffprobe -rtsp_transport tcp rtsp://<host>:8554/stream
ffplay  -rtsp_transport tcp rtsp://<host>:8554/stream
ffmpeg  -rtsp_transport tcp -i rtsp://<host>:8554/stream -t 5 out.wav
```

For a local end-to-end check without hardware, use the ALSA loopback
(`snd-aloop`): play a tone into `hw:Loopback,0` and point a device's
`device` at the capture side `hw:CARD=Loopback,DEV=1`.

### Multi-device behaviour

- A device that fails to open, is not connected, or whose id is ambiguous is
  logged and skipped. While the management API is serving (it is enabled by
  default) the process stays up so its status API keeps reporting every
  skipped device and its open error, even when no device opens at all. With
  management disabled, or while its API is down (it has not come up yet, or
  it stopped and is being retried), there is nothing
  to keep alive, so a total open failure exits nonzero and lets a supervisor
  restart the process.
- A device that dies mid-run (a USB unplug) is retired: its path returns 404
  while the other devices keep serving. The appliance rescans the host's
  capture hardware every 15 seconds, and when the set of devices changes it
  restarts every device that is down and configured by a stable id, so a
  replugged device serves again on the same path even if it came back under a
  different card number. A device pinned to a card index (`hw:1,0`) is not
  restarted this way, because that index can now name a different microphone; it
  waits for a config save, which also restarts a down device of either kind.
  While the management API is serving the process stays up after the
  last device dies, so the failure stays inspectable over the API; otherwise
  it exits once every device has stopped. An API that stops at runtime is
  retried in process, and while it is retried it keeps the process up as a
  serving API does, which keeps the event history. The appliance retakes the
  decision whenever a device's capture ends and whenever the API stops being
  retried (the config file disabled it); it exits once no device serves and
  the API is neither serving nor being retried.
  A device that dies mid-run stays in the mDNS advertisement until it is next
  rebuilt (a config save, a hardware-change retry that starts a device, an
  automatic retry once it counts as recovered, or process exit), because
  the dnssd responder cannot retire a single service, so a discoverer that picks
  it up meanwhile gets 404.
- A device that is still plugged in but down (it could not be opened, for
  example because another process holds it, or its capture died with a driver
  or encoder error) is retried on its own with a growing delay: 5 s, 10 s,
  30 s, 1 min, 2 min, then every 5 minutes, while the process is up (with
  management disabled the process exits once nothing serves, as above). Its
  error notification stays raised across attempts and clears once a retried
  restart has kept serving for 60 seconds, so a device that keeps failing is
  reported once, not on every attempt. A stream encodes only while a client
  plays it, so after an encoder error on a stream the notification clears only
  once a client has played that stream on the restarted device and encoding
  worked, and the device has then kept serving for 60 seconds; until then it
  stays raised while the device serves. Its RTSP path serves again as soon as
  the restart opens it. A config save restarts it at once, starts the delays
  over, and clears the notification as soon as it opens (except after an
  encoder error, below). Plugging or unplugging another device, or
  replugging the failed device itself, restarts it at once too. After an
  encoder error, though, a hotplug or a config save that
  leaves the device's settings unchanged cannot have fixed the encoder, so
  that restart still has to prove the stream's encoder before the
  notification clears; only a save that changes the device's capture or
  stream settings clears it as soon as the device opens. A card-index device
  is not retried this way either.
- Each hardware device captures with a 60 ms period and asks for a buffer of at least
  1 s; a driver may grant a nearby period, a driver that allows less
  buffer grants fewer periods, and the Dashboard shows what it granted. If
  that fails to open for a reason other than the device being busy, gone or
  permanently unopenable, that open uses a 20 ms period with a 500 ms
  buffer, and if the driver refuses that buffer too, the capture library's
  80 ms default. The device is not escalated from either; its next open asks
  for the 60 ms period again.
- A device that keeps falling short of its sample rate (the capture
  library's shortfall check) is reopened with a 2 s buffer at the same 60 ms
  period after two shortfalls. The shortfall check spans 20 buffers of audio
  (at least 2 s), so it takes longer to detect with the larger buffer. A
  warning notification names the buffer in use. The
  notification clears as soon as an open lands at the default buffer, or once a
  run of the device ends after an hour of serving (the next open then uses the
  default again). If the larger buffer fails to open for a
  reason other than the device being busy, gone or permanently unopenable (those
  skip the device as before), the device falls back to the default buffer
  (and below it as above), and the larger buffer is tried again on the next
  open unless the driver refused it. A card-index device is not escalated, and nothing is kept across a process restart.
  The Dashboard card of a serving device shows the period length and period
  count the driver granted, raised or not, and its tooltip gives the buffer
  length. A capture that cannot report its geometry shows nothing.
- Each stream queues about 8 s of audio in front of its encoder (at most
  8 MiB, so less for many channels at a very high rate, unless the capture
  buffer is larger). When other programs keep the encoder short of CPU for a
  few seconds, the audio arrives late, in a burst, instead of being lost. An
  Opus stream that falls more than 3 s behind is encoded with less effort until
  it has caught up, so its quality can drop for a moment under heavy load. Load
  that lasts longer, or that holds up the capture itself for longer than its
  buffer, can still drop audio.
- Practical limits are hardware, not software: ALSA `hw:` devices are
  single-client (the config rejects a device id used twice, and a second entry
  that resolves to hardware another entry already captures from is skipped), USB isochronous
  bandwidth is shared per controller (watch each device's capture-overrun
  counter on the Dashboard when several high-rate or ultrasonic mics share one
  hub), and independent devices drift relative to
  each other over time (each stream is honest to its own capture clock).

## Development

```bash
task check   # build (amd64 + arm64 + arm, CGO off), vet (4 arches), lint, gofmt, race tests
```

The web UI is compiled TypeScript embedded via `go:embed`; `web/dist` is
generated, not committed. `task` rebuilds it before every build, so `task check`
and `task build` work from a clean checkout. A bare `go build ./...` or
`go test ./...` outside `task` needs those assets present: run `task web:build`
first, or pass `-tags skipfrontend` to compile the Go code against a stub UI
(what the CI Go jobs do).

Tagged releases (`v*`) are built by GoReleaser (`.goreleaser.yaml`): Linux
amd64, arm64 and 32-bit arm tarballs and `.deb` packages, plus the Homebrew
formula pushed to [tphakala/homebrew-tap](https://github.com/tphakala/homebrew-tap).
A release stops before publishing if govulncheck finds a fixable vulnerability
in the code it ships, and a weekly scan of the latest release says when a new
one is due.

Each release also carries a signed release manifest, `manifest.json` with its
Ed25519 signature in `manifest.json.sig`. It lists the version, the release
date, the release notes link, and each target's tarball URL, size and SHA-256
plus the size and SHA-256 of the `remote-mic` binary inside it;
the newest release's copy is always at
`https://github.com/tphakala/birdnet-go-remote-mic/releases/latest/download/manifest.json`.
The release workflow writes and signs it (`tools/releasemanifest`), and
`go run ./tools/releasemanifest verify -dist <dir>` checks a downloaded pair
against the public keys in `internal/releasemanifest/keys.go`.

## Design principles

- Pure Go, zero CGO, single static binary. Linux on 64-bit arm64 (Pi Zero 2 W
  and up) and 32-bit arm (older Pis, built with GOARM=6 for ARMv6 reach); amd64 for
  development.
- Reuse the existing [go-audio-stream](https://github.com/tphakala/go-audio-stream)
  transport, codec, and RTP machinery rather than reinventing it. The stream
  primitives are the inverse of what that library already does on ingest.
- Simple install, mirroring how BirdNET-Go deploys on the same hardware.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE). The licenses
of the third-party components built into the binary are in
[THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md) and on the web UI's About
tab.

## Support

Found a bug? Please [open an issue](https://github.com/tphakala/birdnet-go-remote-mic/issues).
Questions, ideas, and field reports go to
[Discussions](https://github.com/tphakala/birdnet-go-remote-mic/discussions).

If remote-mic or [BirdNET-Go](https://github.com/tphakala/birdnet-go) is
valuable to you, please consider
[sponsoring the project](https://github.com/sponsors/tphakala).
