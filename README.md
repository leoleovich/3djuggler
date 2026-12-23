# 3djuggler

A daemon that turns a 3D printer into a shared, network-managed resource.

`3djuggler` runs on a small device next to a printer. It polls a web endpoint
for queued print jobs, waits for someone to physically confirm at the machine,
then streams the G-code to the printer over serial, reporting progress as it
goes.

It was written for a hackathon in 2018 to replace a paper queue taped to the
wall next to two office printers. It is still in production today, driving
printers across dozens of offices.

## Why a daemon and not a web UI on the printer

The design constraint was that a printer sits on an office network, and the
people using it do not. Rather than exposing anything per printer, the daemon
only ever dials out:

```
  person → web UI → job queue ← 3djuggler → printer
                                (polls)     (serial/USB)
```

Nothing reaches into the office. There is no inbound port, no firewall
exception and no per-printer DNS record to maintain, and the poll doubles as
the liveness heartbeat. That narrow contract, poll HTTP out and write serial
in, is why the same binary has outlived three generations of the hardware it
runs on.

## What you need to run it

* A 3D printer that accepts G-code over a serial connection. Tested against
  Prusa MK3/MK3S (including MMU2) and MK4.
* A machine to run the daemon on, connected to the printer by USB. Anything
  that runs Go will do; in production this is a small ARM panel.
* A backend implementing the job API below.

## Job API

The daemon is the client, so you supply the server. Every call is a POST and
must include `app` and `token` credentials.

### `POST /job/`

| `action` | Purpose |
| --- | --- |
| `get` | Return the next queued job, or the job named by `id` |
| `update` | Record a new `status` for job `id` |
| `delete` | Remove job `id` from the queue |

A `get` responds with:

```json
{
  "Success": true,
  "Content": {
    "id": 42,
    "file_name": "bracket.gcode",
    "file_content": "G28\nG1 X10\n...",
    "owner": "someone",
    "status": "New",
    "color": "Galaxy Black"
  }
}
```

Return `"Content": null` or an `id` of `0` when the queue is empty.

### `POST /printer/`

| `action` | Purpose |
| --- | --- |
| `heartbeat` | Mark the printer online; sent on every poll |
| `reschedule` | Reset the confirmation timer for the current job |

## Local control API

The daemon also serves a small HTTP API on `localhost:8888`, which is what a
touchscreen next to the printer talks to. `/start`, `/pause` and `/cancel`
wait for the daemon to apply the state transition before responding.

| Endpoint | Purpose |
| --- | --- |
| `GET /info` | Current job as JSON: owner, file name, status, progress and any printer information reported over serial |
| `GET /start` | Confirm and start the job, or resume a paused one |
| `GET /pause` | Pause the running job |
| `GET /cancel` | Cancel the running job |
| `GET /reschedule` | Give the owner more time to confirm |
| `GET /version` | Build commit of the daemon, as plain text |

`/info` caches printer information until the daemon restarts. An MK3 boot
banner supplies `printer_firmware` (for example `3.14.1-8237_74a577bc0`).
A full identification reply also supplies `printer_model` and takes precedence
over a banner for the same release. Missing fields are omitted. The version
requested by the slicer (`M115 U...`) is not an installed firmware version.

### Startup firmware check

At startup, before fetching any job, 3djuggler sends `M115` once over the
same USB serial port it uses for printing. It waits up to 10 seconds for the
reply, or 40 seconds after an MK3 boot banner to allow for an LCD prompt.
A model requires a full reply and a final `ok`. If the printer never replies,
the boot banner alone can still supply the firmware version. The port closes
even on failure. A print opens it again normally, with no query added to the G-code.

Opening the port resets an MK3. Restarting 3djuggler can therefore interrupt
an SD-card print.

## Manual MK3 firmware upgrade

This is an operator action, not part of a print or a regular deployment. The
first supported upgrade is **stock MK3 or MK3S/MK3S+**, no MMU, from 3.13.2
or 3.13.3 to [3.14.1](https://github.com/prusa3d/Prusa-Firmware/releases/tag/v3.14.1).
Use the matching unmodified `MULTILANG.hex` file. A boot banner alone, Revo,
MK4/Buddy, other versions, downgrades and unrecognized images are refused.

1. Take the printer out of service. Have someone at the printer verify the
   model, stock E3D V6 hotend, no MMU, no SD print, a cool idle machine and
   stable power. **Opening the serial port resets the MK3 before any software
   check can detect an independent SD job.** Keep a recovery laptop nearby.
2. Use a build of 3djuggler with this feature. `GET /firmware` is read-only.
   It reports the printer, source and target versions, the allowed SHA-256
   digests and, only after an idle poll, a one-time `nonce`. No upload or
   flashing endpoint is exposed on the touchscreen API.
3. Build `avrdude-slic3r` from the [pinned PrusaSlicer source](https://github.com/prusa3d/PrusaSlicer/tree/e45e1e9d08781ef3aac1bfaed6af4be1e14b23fb)
   with `tools/build-programmer.sh /path/to/PrusaSlicer aarch64` (Linux, Zig
   0.16.0 and xxd; use `x86_64` for a Linux test host). Generic avrdude is
   not interchangeable. Do not put either binary or the HEX in this repository.
4. On panels with authenticated BrightSign DWS, the SD root must be the
   trusted directory containing the daemon config. Use the helper below from
   a trusted management network. It needs bash, curl, jq and sha256sum. The
   panel password is read from stdin. `PANEL_CURL_CONFIG` can name a curl
   configuration for proxy settings; never put panel credentials in it.

```sh
tools/prusa-upload.sh panel.example.org PrinterName MK3S_MK3S+_FW_3.14.1_MULTILANG.hex ./avrdude-slic3r-aarch64
```

By default this **only stages** `prusa.hex` and `avrdude-slic3r` and verifies
both by downloading them again. To stage and request the upgrade in one
command, append `--apply-idle-stock` after the physical checks. This writes
`prusa.apply` last, containing the idle nonce, image SHA-256, expiration
(90 seconds), and expected printer name. DWS write access is administrative
access. Use a dedicated config directory, not a shared writable directory.
Never put `prusa.apply`
in a software bundle. A job, a failed poll or a restart invalidates the nonce.

The polling loop consumes a request once, only after an empty queue response.
It snapshots and checks both files, rechecks the connected printer using
`M115`, `M27`, `PRUSA Rev` and `M862.2 Q`, then runs Prusa's programmer twice
on the configured serial port: controller first, external languages second.
It checks the USB enumeration, full readback counts and the installed build
and model before taking another job. Do not reboot or unplug during this time.

Check `/firmware` for `result: verified` and `/info` for the new firmware.
An accepted upload is **not** success. On a preflight rejection inspect the
log and staged files. An interrupted write or failed verification leaves
`prusa.hold` and blocks jobs even after restart. Recover locally using
[PrusaSlicer](https://help.prusa3d.com/article/how-to-update-firmware-mk3s-mk3s-mk3_2227),
check the LCD, model and calibration, then remove the hold file and restart
3djuggler. Never clear it just to retry. Do not return the printer to service
until the operator has checked it.

## Job lifecycle

```
Waiting for job → Waiting for a button → Sending to printer → Printing → Finished
                          ↓                                       ↓
                   Button timeout                               Paused
```

A job does not start until a person presses the button at the machine, which
they have ten minutes to do. Miss it and the job moves to the back of the
queue rather than being discarded, so nobody loses their place by being late,
and nobody can hold a printer they are not standing next to.

## Build

```sh
go build ./...
```

`/version` reports the commit the binary was built from. The Go toolchain
records it automatically, so there is nothing to pass at build time. Building
from a tree with uncommitted changes appends `-dirty`.

Cross-compiling for the device is a normal Go cross-compile:

```sh
GOOS=linux GOARCH=arm64 go build .
```

## Run

```sh
3djuggler -config 3djuggler.json
```

| Flag | Default | Purpose |
| --- | --- | --- |
| `-config` | `3djuggler.json` | Config file path |
| `-log` | `/var/log/3djuggler.log` | Log file path |
| `-verbose` | `false` | Debug-level logging |
| `-insecure` | `false` | Skip TLS verification. Development only |

See `3djuggler.json` for a complete example config.

Note that the config key is spelled `InternEnpoint`. The typo is from the
original 2018 commit and is kept deliberately, because every deployed config
in the fleet still uses it.

## Development

`fakejuggler/` is an interactive stub that serves the local control API
without any hardware, for developing a client against.

`gcodefeeder/` is the serial-facing half and is usable on its own, for any
device that takes G-code over a serial line.

```sh
go test -race ./...
```

## License

Apache 2.0, see [LICENSE](LICENSE).

I am providing code in the repository to you under an open source license.
Because this is my personal repository, the license you receive to my code is
from me and not my employer (Meta).
