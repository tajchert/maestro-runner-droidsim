# droidsim

droidsim (apksim, from the Android CLI) runs an Android app natively on the Mac, without an emulator. maestro-runner
drives it through a `droidsim` driver. Existing Maestro YAML flows run on it unchanged, unless they use something
listed under [What stays on an emulator](#what-stays-on-an-emulator).

Why use it:

- The [benchmark](../README.md#benchmark)'s 10 flows run **4.4x faster than Maestro CLI on an emulator** (26.1 s vs
  114.1 s), and 2.6x faster than on an emulator with the same runner (66.6 s). Taps, screenshots and view dumps go
  through a local control socket.
- Starts in 0.6 s, against 4 s (snapshot) to 16.4 s (cold boot) for an emulator.
- 0.48 GB of host memory idle (all three droidsim processes; the engine alone is 0.32 GB), against 6.6 GB for the
  emulator's `qemu` process (API 36) after the same runs.
- Flows stay Maestro flows. The default [settle mode](#settle-mode) uses droidsim's frame counters to end absence
  checks early, which makes the benchmark another 1.36x faster (35.3 s with `--settle-mode maestro`, still 3.2x faster
  than Maestro CLI). Use `--settle-mode maestro` when you need Maestro's exact timing.

## Requirements

- macOS arm64 or Linux x86_64.
- The Android CLI with the `apksim` pack. Install or update it with `android update`, then run `android apksim` once.
  `maestro-runner` looks for the pack under `~/.android/cli/packs/*/apksim`.
- `adb` on `PATH` (the Android platform tools).

## Quick start

Start an instance and run flows on it:

```bash
export ADB_MDNS=0 ADB_MDNS_OPENSCREEN=0   # keeps the adb server from restarting
ANDROID_CLI_APKSIM=1 android --no-metrics apksim -- adbd --port 5584 --headless --instance droidsim-5584 &
adb connect 127.0.0.1:5584
maestro-runner --device 127.0.0.1:5584 test flows/
kill %1                                   # stop the instance
```

Or let maestro-runner start and stop the instance for the run:

```bash
maestro-runner --start-droidsim test flows/
```

`--start-droidsim` runs the flows on droidsim only. It reuses connected instances that no other runner holds, starts
more on free even ports from 5584 to 5598 until it has one per `--parallel` slot, and stops what it started when the
run ends. Set `MAESTRO_DROIDSIM_PORTS=5588-5598` to narrow the range.

With `--android-target auto` (the default) the flag implies the `droidsim` target: connected phones and emulators are
not used unless you list them in `--device`. Combining it with `--android-target emulator` is an error.

The droidsim serial is `127.0.0.1:<port>`. Never assume a serial prefix: maestro-runner detects droidsim with
`adb -s <serial> shell getprop ro.droidsim`, which prints `1` on droidsim.

## Driver selection

On a droidsim device the `droidsim` driver is picked automatically. You do not need `--driver`.

```bash
maestro-runner --driver droidsim --device 127.0.0.1:5584 test flows/   # same result, explicit
```

- `--driver droidsim` on a device that is not droidsim fails with a message that says droidsim is required.
- `--driver devicelab` or `--driver uiautomator2` on droidsim fails fast. Those drivers need an on-device server that
  droidsim does not host. Run the flow on an emulator instead.

## Choosing emulator or droidsim

### Per run: `--android-target`

| Value | Meaning |
|-------|---------|
| `auto` (default) | Any Android device: droidsim, emulator or phone. With `--start-droidsim`, droidsim plus what `--device` lists. |
| `droidsim` | Only droidsim devices. |
| `emulator` | Any non-droidsim device: an emulator or a real phone. |

`emulator` includes physical phones over USB: with a phone and an emulator both connected, auto-detection may pick
the phone, so pass `--device emulator-NNNN` to pin the emulator.

Env: `MAESTRO_ANDROID_TARGET`. The flag filters auto-detection and `--device` lists. If no matching device is
connected, the run fails with a hint (for example, "connect one, or pass --start-droidsim").

```bash
maestro-runner --android-target emulator test flows/
maestro-runner --android-target droidsim --start-droidsim test flows/
```

### Per flow: tags

| Tag | Effect |
|-----|--------|
| `emulator-only` | Never scheduled on droidsim. |
| `droidsim-only` | Only scheduled on droidsim. |
| extra tags from `--emulator-tags a,b` (env `MAESTRO_EMULATOR_TAGS`) | Count as `emulator-only`. |

```yaml
appId: com.example.app
tags:
  - emulator-only
---
- launchApp
```

A flow tagged both `emulator-only` and `droidsim-only` can never run and is reported as skipped.

### Mixed device pools and skipped reporting

Pass several devices, or use `--parallel` over a mixed set, and each flow runs only on devices that may run it:

```bash
maestro-runner --device 127.0.0.1:5584,emulator-5554 test flows/
```

When no device in the run can run a flow, that flow is reported **skipped**, never silently dropped and never failed.
The reason is written to the console, the flow index and the JUnit report, for example:

```
not run: needs emulator (tag emulator-only)
```

## What stays on an emulator

As of this version, these do not work on droidsim. Tag such flows `emulator-only`, or run them with
`--android-target emulator`.

Maestro commands and selectors that droidsim does not support (the step fails with a message naming the command):

- `openNotifications`, and anything else that needs the status bar or system UI.
- `setAirplaneMode` / `toggleAirplaneMode`, and other network toggles.
- `startRecording` and `stopRecording` inside a flow. Whole-flow recording with `--video`/`--record` works: see
  [Screen recording](#screen-recording).
- `addMedia`.
- `openLink` and `openBrowser` for `http(s)` URLs, and other URLs no app in the run handles: they would open on the
  host Mac. App deep links (`myapp://...`) that the app under test handles work.
- XPath, CSS and `className` selectors.
- Regex constructs that only Java supports (possessive quantifiers, lookbehind and the like). Plain regexes work.
- `pressKey` with a long press (`input keyevent --longpress`).
- Compound shell commands: droidsim adbd runs one command per `adb shell` call, with no `;`, `&`, `&&` or `sh -c`.

Things that behave differently on droidsim:

- No permission dialogs: every permission is granted, and `deny` or `unset` is ignored with a warning. Flows that tap
  through a permission dialog, or need a denied permission, belong on an emulator.
- One app per instance: no other apps, Settings or browser. Deep links that need another app stay on an emulator.
- No soft keyboard (input comes from the host): `hideKeyboard` is a no-op.
- `killApp` is the same as `stopApp` (force-stop through the control socket).
- The clipboard (`copyTextFrom`, `pasteText`, `setClipboard`) lives in the runner, not on the device, so the app cannot
  read it with the system clipboard API.
- The control-socket instance is read from the device's `ro.droidsim.instance` property, falling back to
  `MAESTRO_DROIDSIM_INSTANCE`, then `droidsim-<port>`.
- `scrollUntilVisible` is slower than the other commands: about 1 s per scroll that does not reveal the element.
- Checked, focused and selected state work: `assertVisible` with `checked: true` or `focused: true` matches as on an
  emulator.

Other limits:

- Google Play Services, including Google Maps and fused location. Plain `LocationManager` location works
  (set with `android apksim -- ctl <instance> location set LAT LON`, or `setLocation` in a flow).
- Background and lifecycle tests, such as backgrounding the app and resuming it.
- R8/minified builds. Run them on an emulator or device.
- Performance numbers. droidsim timings are not comparable to an emulator or a phone.

Anything not listed that fails on droidsim is a bug to report. Anything listed here that starts working in a later
version is a documentation change, not a code change.

## Screen recording

`--video always|on-failure` and `--record` work on droidsim and put `recording.mp4` in the flow's report assets, as on
an emulator. droidsim has no `screenrecord`, so the runner records host-side: it takes a screenshot through the control
socket whenever the app's frame counters moved, at most once per 100 ms, and ffmpeg turns the frames into an MP4 that
keeps their real timing. A still screen costs two counter reads per tick and no screenshot.

- Needs `ffmpeg` on `PATH`. Without it the flow runs unrecorded and the run logs a warning.
- The clip is at half the display size and plays in real time, at the rate the app drew, up to 10 frames per second.
- `MAESTRO_DROIDSIM_RECORD_INTERVAL_MS` changes the shortest gap between frames (default 100).
- Each screenshot draws the app's windows into an offscreen canvas, so recording adds some load on the host while a
  flow runs.

## Launch timing

On droidsim `launchApp` takes about 0.75 s for the sample app, more than half of it the app process starting. It does
two things differently from other Android targets:

- No fixed 1 s pause after the launch. It waits until the app's first screen is settled instead: the view tree and the
  frame counters unchanged for 250 ms, for at most 1 s. An app that animates on its first screen waits the full second.
- No `pm grant` or `pm revoke` calls. droidsim grants every permission and ignores revoke. `permissions` entries set to
  `allow` are already true; `deny` and `unset` (also through `setPermissions`) do nothing, and the run logs
  `droidsim grants all permissions; deny/unset ignored` once. Run flows that depend on a denied permission on an
  emulator.

**Limitation:** quiet is not the same as ready. A splash screen that stays still for longer than the quiet window counts
as settled, and `launchApp` returns while the app is still loading. Later steps wait for their elements as usual, so
this matters mostly to steps that do not wait, such as `takeScreenshot` or an `optional` tap. Add an
`extendedWaitUntil` on the first real screen, or widen the window with `MAESTRO_DROIDSIM_LAUNCH_QUIET_MS`
(milliseconds, default 250). A window over 500 ms raises the 1 s limit to twice the window; `0` skips the wait.

Median of 5 launches per run, five runs each, median of the run medians, on an M-series Mac (milliseconds, measured
2026-12-15). `am start -W` is the app process starting; it swings between 380 and 600 ms with machine load, in both
columns.

| Phase | `clearState: true`, before | after | without clear, before | after |
|-------|---------------------------:|------:|----------------------:|------:|
| stop the app | 28 | 28 | 42 | 27 |
| `pm clear` | 11 | 12 | - | - |
| `pm grant` (27 calls) | 221 | 0 | 237 | 0 |
| `pm path` and other lookups | 8 | 11 | - | - |
| `am start -W` | 395 | 391 | 520 | 401 |
| wait for the first drawn window | 5 | 5 | 5 | 5 |
| fixed pause | 1000 | 0 | 1000 | 0 |
| wait for a settled first screen | 0 | 293 | 0 | 293 |
| **total** | **1698** | **766** | **1786** | **725** |

## Parallel runs

Each droidsim instance needs its own port and its own instance name. maestro-runner uses `droidsim-<port>`.

- `--start-droidsim --parallel N` runs one flow queue across N instances: free connected ones, plus new ones on free
  ports.
- `MAESTRO_DROIDSIM_PORTS=5588-5598` limits which ports are used, which is useful when several agents or sessions share
  the machine.
- Set the instance name with `MAESTRO_DROIDSIM_INSTANCE` when it is not `droidsim-<port>`. There is no
  `--droidsim-instance` flag.
- Each instance is a separate app process. Two runs must not share a port.

Memory: an idle instance running the sample app uses about 0.48 GB of host memory (engine 0.32 GB plus the adbd and
CLI wrapper processes); your app will differ. Budget accordingly
on a 32 GB Mac next to Gradle builds.

## Experimental: app-state snapshots

Two fork-only flow commands, `saveAppState: <name>` and `restoreAppState: <name>`, snapshot an app's data folders
on droidsim and put them back, so a flow can start already logged in instead of logging in through the UI. They are
droidsim-only, outside Maestro's schema and removable. See [experimental-app-state.md](experimental-app-state.md).

On the sample app (2026-12-15, median of 5 runs) `restoreAppState` plus `launchApp` reaches the logged-in screen in
0.75 s, against 2.43 s to log in through the UI from a cleared app: 3.2x faster. The restore itself takes about 55 ms.

## End-to-end suite

The sample app in `testapps/android/` and the flows in `e2e/flows/` exercise both targets:

```bash
scripts/e2e.sh --target droidsim            # starts droidsim on --port (default 5592)
scripts/e2e.sh --target emulator --device emulator-5554
```

- `--target droidsim` starts a droidsim instance, runs the flows with `--android-target droidsim` and stops it.
- `--target emulator` runs the flows with `--android-target emulator` against `--device`, or a running emulator.
- `E2E_NO_TARGET_FLAG=1` omits `--android-target`, which tests the default `auto` selection.
- `E2E_DRIVER=uiautomator2` passes `--driver` (for the emulator target).
- Reports and the `takeScreenshot` output go to `e2e/out/` (gitignored).

### Results

The suite now has 16 flows. droidsim runs 15 and skips flow 12 (emulator-only); an emulator runs 13 and skips flows 11,
15 and 16 (droidsim-only).

The table below is dated: it covers flows 01-12 only, before flows 13-16 were added. For later droidsim timings see
[Settle mode results](#settle-mode-results) and [Launch timing](#launch-timing).

The 12 flows, measured on an M-series Mac (wall time of `scripts/e2e.sh`, including the Go build and APK install;
droidsim also includes starting and stopping the instance). Flow 11 is droidsim-only and flow 12 emulator-only, so each
target runs 11 and skips one. The droidsim row was measured on 2026-12-15, with the current launch waits; the other rows
date from 2026-12-14, before them (1 s pause and `pm grant` calls on every launch).

| Target | Driver | Passed | Skipped | Wall time |
|--------|--------|--------|---------|-----------|
| droidsim (port 5588) | droidsim | 11 | 1 (12) | 39 s |
| emulator (API 36, `pixel` AVD) | devicelab (default) | 11 | 1 (11) | 70 s |
| emulator (API 36, `pixel` AVD) | uiautomator2 | 11 | 1 (11) | 90 s |
| droidsim + emulator, `--parallel 2` | droidsim / devicelab | 12 | 0 | 37 s |

In the mixed run flow 11 ran on droidsim, flow 12 on the emulator, and the rest were shared between them.
`scrollUntilVisible` (flow 04, about 17 s) dominates the droidsim time.

## Settle mode

`--settle-mode auto|maestro|fast` (env `MAESTRO_SETTLE_MODE`, default `auto`) decides how a check whose answer is
"not there" ends.

- `maestro` keeps Maestro's timing: such a check waits out its whole timeout.
- `fast` (droidsim only) ends it once the UI has settled. Settled means four things:
  - the view tree and every window's focus and finished draws are unchanged;
  - no frame was drawn (droidsim's `vsync` and `gpu` counters) for 250 ms;
  - the top window has finished a draw;
  - at least 300 ms have passed since the check started.

  The original timeout stays the upper bound. A spinner or any other animation, or an activity on its way in, keeps
  the check waiting. If the counters or the view dump cannot be read, the check never settles and waits out its
  timeout.
- `auto` (the default) is `fast` on droidsim and `maestro` on every other target: emulators, phones, iOS and web keep
  Maestro's timing.

Fast settling covers only the checks maestro-runner makes itself, whose "not there" answer is not a failure:

- the `visible:` / `notVisible:` condition of `when:` in `runFlow` and of `while:` in `repeat`;
- the find inside each iteration of `scrollUntilVisible` (the fling itself takes most of that time, so the gain there
  is small).

Every step written in the flow keeps Maestro's timing, including `optional: true` steps: an optional `tapOn` may be
waiting for a popup that comes after a quiet pause. A required `assertVisible`, `assertNotVisible` or `tapOn` keeps it
too. Ending those early would only make a failing flow fail sooner, or fail an `assertNotVisible` whose element leaves a
still screen later (a timer with no on-screen sign).

The hazard of `fast` is an app that waits with nothing moving on screen: no spinner, no animation, no new frames. Such
an app looks settled, so a condition can resolve on the screen as it stands before the wait ends:

- a `when: visible:` on what the wait produces can answer "not there" before it arrives;
- a `when: notVisible:` (or `while: visible:`) on static "Loading…" text can answer "still there" before it goes.

Show a progress indicator while waiting, use `extendedWaitUntil` (its own wait, unaffected by settle mode), or run with
`--settle-mode maestro`.

### Settle mode results

The e2e suite as it was then (flows 01-14; 13 run, flow 12 skipped) on one droidsim instance, run interleaved: every
flow passed in every run.

- Before the launch-wait change: 10 runs in `fast` (130 of 130 flows passed) and 3 in `maestro`.
- After it, and with settling limited to conditions and scroll finds: 4 runs in `fast` and 1 in `maestro`.

Wall time is the `maestro-runner test` run, median per flow, from the second set of runs (the first set's suite times
are in brackets).

| Flow | `maestro` | `fast` |
|------|-----------|--------|
| 04_scroll_list (`scrollUntilVisible`) | 16.7 s | 13.8 s |
| 10_repeat_retry (`repeat while`) | 9.8 s | 3.6 s |
| 13_delayed_ui (element appears after 1.5 s) | 4.0 s | 4.0 s |
| 14_delayed_gone (element leaves after 1.5 s) | 9.6 s | 3.6 s |
| Other flows | same | same |
| **Suite** | **49.3 s** (61.2 s) | **34.3 s** (46.2 s) |

In the [README benchmark](../README.md#benchmark) (flows 01-10, 3 interleaved runs each, 2026-12-15) all 30 runs passed
in both modes. `fast` took 26.1 s and `maestro` 35.3 s (1.36x); the difference is all in flows 04 (13.7 s vs 16.7 s) and
10 (3.6 s vs 9.8 s).

## Unit tests

No unit test needs a live device. The end-to-end coverage is [`scripts/e2e.sh`](#end-to-end-suite).

```bash
go test ./pkg/droidsim/... ./pkg/driver/droidsim/... ./pkg/executor/...
```

## Troubleshooting

- **Installing an APK while the app runs is slow (about 30 s).** `adb install` force-stops the app first, and that is
  slow on droidsim. maestro-runner stops the app through the control socket before an install. Do the same by hand with
  `android apksim -- ctl <instance> am force-stop <pkg>` before installing manually.
- **`adb shell input tap` returns 0 but does nothing.** droidsim's adbd ignores `input` and `screencap`. Use the control
  socket (`android apksim -- ctl <instance> help` lists `input` and `screenshot`), which maestro-runner does for you.
- **`adb shell am force-stop` takes 30 s and does nothing.** Use the socket's `am force-stop` or `quit` instead.
- **Shell operators fail with "droidsim adbd runs single commands only".** `;`, `&`, `&&` and `sh -c` are not supported.
  Run one command per `adb shell` call.
- **The adb server keeps restarting.** Set `ADB_MDNS=0 ADB_MDNS_OPENSCREEN=0` in the shell that runs `adb` and
  `maestro-runner`. Never run `adb kill-server` on a shared machine.
- **`--start-droidsim` says the apksim pack was not found.** Install the Android CLI, run `android update`, then
  `android apksim` once.
- **The control socket is missing after `launchApp`.** The socket exists only while an app runs. Wait for the app to
  start, or check `droidsim status`.
- **A flow is skipped with "needs emulator".** That is intended. See [What stays on an emulator](#what-stays-on-an-emulator).
