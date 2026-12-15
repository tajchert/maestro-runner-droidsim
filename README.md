<div align="center">

<img src="docs/media/hero-record.png" width="100%" alt="4.4× faster: the same 10 Maestro flows take 26.1 s with maestro-runner on droidsim and 114.1 s with Maestro CLI on an emulator. 4 UI flows 7× faster (10.5 s vs 73.4 s, the side-by-side recording below), device start 0.6 s vs 16.4 s, about 14× less host memory">

# maestro-runner · droidsim edition

### Your Maestro flows on Android, without an emulator.

Same YAML. Same commands. The same 10 flows run **4.4× faster than Maestro CLI on an emulator** (26.1 s vs
114.1 s). The Android target starts in **0.6 s** and uses **0.48 GB** of host memory instead of 6.6 GB.

![Maestro YAML compatible](https://img.shields.io/badge/Maestro_YAML-drop--in_compatible*-3a9d5c?style=for-the-badge)
![droidsim start 0.6 s](https://img.shields.io/badge/droidsim_start-0.6_s-3a9d5c?style=for-the-badge)
![4.4× faster than Maestro on an emulator](https://img.shields.io/badge/4.4%C3%97_faster-than_Maestro_%2B_emulator-3a9d5c?style=for-the-badge)
<br>
![platforms](https://img.shields.io/badge/platforms-droidsim%20%7C%20Android%20%7C%20iOS%20%7C%20Web-17a2b8)
[![license](https://img.shields.io/badge/license-Apache_2.0-blue.svg)](LICENSE)
[![based on](https://img.shields.io/badge/fork_of-devicelab--dev%2Fmaestro--runner-lightgrey)](https://github.com/devicelab-dev/maestro-runner)

<b><a href="#quick-start">Quick start</a></b> ·
<b><a href="#benchmark">Benchmark</a></b> ·
<b><a href="#drop-in-for-maestro">Drop-in for Maestro</a></b> ·
<b><a href="#mix-droidsim-and-emulators">Mix droidsim and emulators</a></b> ·
<b><a href="#how-it-works">How it works</a></b> ·
<b><a href="docs/droidsim.md">droidsim docs</a></b>

</div>

---

**droidsim** (apksim, part of Google's `android` CLI) runs an APK natively on your Mac on host ART (API 37): no
virtual machine, no system image, no boot animation. It's the quickest way to get an Android device, but no Maestro driver
could use it, because droidsim can't host the on-device instrumentation that Maestro, UiAutomator2 and Appium depend on.

This fork of [maestro-runner](https://github.com/devicelab-dev/maestro-runner) adds a **native droidsim driver**. It
drives the UI through droidsim's own control socket, which we
[reverse-engineered and documented](https://gist.github.com/tajchert/c7e45d3c9037e4a82995e634a4856766). Your existing
Maestro flows run on it unchanged. Tag the few that need a real emulator (Google Play Services, system UI,
permission dialogs): they go to an emulator or phone in the run, or are reported as skipped.

```bash
maestro-runner --start-droidsim test flows/     # starts droidsim if none is free, runs the flows, shuts it down
```

**Same four flows (form input, dialog, back stack, repeat/retry), same app, cold start, real time.** Each clock starts when its command does:

<p align="center">
  <img src="docs/media/side-by-side-2026-12-15.gif" width="100%" alt="Side by side, flows 03, 05, 07 and 10: maestro-runner on droidsim finishes in 10.5 s, maestro-runner on an emulator in 30.2 s, Maestro CLI on an emulator in 73.4 s">
</p>
<p align="center"><sub>Recorded 2026-12-15 with flows 03_form_input, 05_dialog, 07_back_stack and 10_repeat_retry, default settings
(settle mode on): droidsim <b>10.5 s</b> · maestro-runner + emulator <b>30.2 s</b> · Maestro CLI + emulator <b>73.4 s</b>
(7× faster) · <a href="docs/media/side-by-side-2026-12-15.mp4">MP4</a>. These timings are whole-command wall clock from this recording,
including process start; the hero's 7× tile is this recording.</sub></p>

## Why this fork

|  | Maestro CLI + emulator | **maestro-runner + droidsim** |
|---|---|---|
| Same 10 flows ([benchmark](#benchmark)) | 114.1 s | **26.1 s (4.4× faster)** |
| Form input flow | 23.4 s | **1.4 s (16×)** |
| Device start | 4 s (snapshot) – 16.4 s (cold boot) | **0.6 s** |
| Host memory per device | 6.6 GB | **0.48 GB** |
| Runner memory | ~376 MB (JVM) | **~38 MB** (Go binary) |
| Flow syntax | Maestro YAML | **the same Maestro YAML**\* |
| Google Play Services, system UI | ✅ | on an emulator, routed per flow with tags |

- ⚡ **Fast feedback**: a fresh device in 0.6 s for every run, and the benchmark suite 4.4× faster than Maestro CLI
  on an emulator. No long-lived emulator to look after.
- 🔁 **Drop-in**\*: the same `.yaml` flows, `config.yaml`, `runFlow`, `runScript`, `env` and tags. No rewrite.
- 🚀 **Tuned for droidsim**: `launchApp` takes about 0.75 s, and [settle mode](docs/droidsim.md#settle-mode) ends
  absence checks once the screen is still instead of waiting out the timeout.
- 🧪 **App-state snapshots** (experimental): log in once with `saveAppState`, then `restoreAppState` in later flows.
  The logged-in screen comes up 3.2× faster than logging in through the UI (0.75 s vs 2.43 s on the sample app).
- 🎯 **Run only what fits**: everything on droidsim by default, selected flows on an emulator or phone, or both in
  one parallel run.
- 📱 **Everything maestro-runner already does**: iOS simulators and real iPhones, Android emulators and phones,
  desktop Chrome and cloud grids keep working exactly as upstream.

<sub>\* Your flows run unchanged. On droidsim we use what the platform offers (its frame counters tell us when the
screen is still), so the default `--settle-mode auto` ends `when`/`while` checks and each `scrollUntilVisible` scroll
as soon as the UI has settled, instead of waiting out Maestro's timeout. All 10 benchmark flows pass either way, and it
makes droidsim runs another **1.36× faster** (35.3 s → 26.1 s). For behaviour identical to Maestro, run with
`--settle-mode maestro`: still 3.2× faster than Maestro CLI. Emulators and phones always use Maestro's timing.
[Details and the one edge case](docs/droidsim.md#settle-mode).</sub>

## Benchmark

<p align="center">
  <img src="docs/media/bench-suite.svg" width="100%" alt="Same 10 flows: maestro-runner on droidsim 26.1 s, 35.3 s with --settle-mode maestro, maestro-runner on emulator 66.6 s, Maestro CLI on emulator 114.1 s">
</p>

| Same 10 flows, same app, warm device | Run 1 | Run 2 | Run 3 | **Median** | vs Maestro |
|---|---:|---:|---:|---:|---:|
| **maestro-runner + droidsim** (this fork, default) | 26.1 s | 26.2 s | 26.0 s | **26.1 s** | **4.4× faster** |
| maestro-runner + droidsim, `--settle-mode maestro` | 35.3 s | 35.2 s | 35.7 s | 35.3 s | 3.2× faster |
| maestro-runner + emulator (devicelab driver) | 66.3 s | 72.4 s | 66.6 s | 66.6 s | 1.7× faster |
| Maestro CLI 2.14.0 + emulator | 118.9 s | 114.1 s | 113.4 s | 114.1 s | baseline |

Every setup passed 10/10 flows in every run. With the same runner on both targets, droidsim is 2.6× faster than the
emulator (26.1 s vs 66.6 s). Settle mode accounts for 9.2 s of the droidsim time, all of it in the two flows that wait
for something to be absent (04 and 10).

And before the first flow even starts, the device has to exist:

<p align="center">
  <img src="docs/media/bench-device.svg" width="100%" alt="droidsim starts in 0.6 s vs 4 s (snapshot) or 16.4 s (cold) for an emulator; 0.48 GB vs 6.58 GB host memory; maestro-runner 38 MB vs Maestro CLI 376 MB">
</p>

<details>
<summary><b>Per-flow breakdown</b></summary>
<br>
<p align="center">
  <img src="docs/media/bench-per-flow.svg" width="100%" alt="Per-flow wall time for the four setups">
</p>

The biggest wins are on flows that type, tap and assert (form input: **1.4 s** vs 23.4 s on Maestro, 16× faster).
`repeat while` and `retry` (flow 10) gain most from settle mode: 3.6 s, against 9.8 s with `--settle-mode maestro`.
Scrolling a long list with `scrollUntilVisible` (flow 04) is dominated by the swipes on every setup: 13.7 s on droidsim,
15.1 s on Maestro.
</details>

<details>
<summary><b>How it was measured</b></summary>
<br>

- **Machine:** Apple M-series Mac, 32 GB RAM. Maestro CLI 2.14.0 on JDK 21. This fork as of 2026-12-15.
- **Devices:** emulator AVD `pixel` (API 36, headless) for Maestro and maestro-runner; droidsim (API 37) for the fork.
- **Flows:** `e2e/flows/01–10` against the sample app in `testapps/android`. That's 10 flows covering `clearState`,
  `takeScreenshot`, forms, scrolling, dialogs, a classic View screen, the back stack, subflows with `env`, JavaScript,
  `repeat` and `retry`. All four setups passed 10/10 on every run.
- **Method:** 3 interleaved rounds (Maestro, fork on emulator, fork on droidsim, fork on droidsim with
  `--settle-mode maestro`), app reinstalled before each run, wall clock around the whole command (including runner
  startup), device already booted. Each tool's driver install was warmed up and not timed.
- **Device start:** until adb answers. droidsim 0.6 s (3 starts); emulator 4 s from its snapshot, 16.4 s cold
  (`-no-snapshot`), one boot each.
- **Memory:** peak RSS of the runner (`/usr/bin/time -l`). Host memory is idle RSS after the runs: the emulator's
  `qemu` process against all three droidsim processes (engine, adbd, CLI wrapper; the engine alone is 0.32 GB).
- **App-state:** flows 15 and 16, 5 runs, median of the step times.
- **Caveats:** one machine, up to 9% spread between runs (1% on droidsim), and other work running on the host. droidsim
  and the emulator run different Android versions. Your app and flows will differ, so run `scripts/e2e.sh` to reproduce.
</details>

## Drop-in for Maestro

maestro-runner reads standard Maestro YAML. Point it at the folder you already run with `maestro test`
(on droidsim, add `--settle-mode maestro` if you want Maestro's exact wait timing; [why it's optional](#why-this-fork)):

```diff
- maestro test flows/
+ maestro-runner test flows/
```

```yaml
# flows/login.yaml: a plain Maestro flow, no changes for droidsim
appId: com.example.app
tags: [smoke]
---
- launchApp:
    clearState: true
- tapOn:
    id: "email"
- inputText: "ada@example.com"
- tapOn: "Sign in"
- assertVisible: "Welcome, Ada"
```

What runs on droidsim: `launchApp` (with `clearState`/`stopApp`), `tapOn`/`doubleTapOn`/`longPressOn`, all selectors
(`text`, `id`, Compose `testTag`, relative selectors, `index`, `enabled`/`checked`/`focused`), `inputText`,
`eraseText`, `pressKey`, `back`, `hideKeyboard`, `scroll`, `scrollUntilVisible`, `swipe`, `assertVisible`/`assertNotVisible`/`assertTrue`,
`copyTextFrom`/`pasteText`, `takeScreenshot`, `setLocation`, `setOrientation`, `stopApp`/`killApp`/`clearState`,
`runFlow`, `runScript`, `evalScript`, `repeat`, `retry`, conditions and `env`. Compose and classic View UIs are both
visible to selectors. Not on droidsim: XPath/CSS/`className` selectors, `openNotifications`, airplane mode,
in-flow `startRecording` and `addMedia` (`--video` works) ([full list](docs/droidsim.md#what-stays-on-an-emulator)).

## Mix droidsim and emulators

droidsim is fast but it's not a full Android device. Keep it as the default and send the rest elsewhere.

**Per flow**, with ordinary Maestro tags:

```yaml
appId: com.example.app
tags: [emulator-only]      # needs Google Maps: never scheduled on droidsim
---
- launchApp
- assertVisible: "Map"
```

| Tag | Effect |
|---|---|
| `emulator-only` | never runs on droidsim; runs on emulators and phones |
| `droidsim-only` | runs only on droidsim |
| _(none)_ | runs anywhere |

A flow that can't run on the device it got is **reported as skipped with the reason**, in the console, JUnit and HTML
reports. It never fails silently.

**Per run**, with `--android-target`:

```bash
maestro-runner --start-droidsim test flows/                                  # droidsim only
maestro-runner --android-target emulator --device emulator-5554 test flows/  # emulator or phone only
maestro-runner --device 127.0.0.1:5584,emulator-5554 test flows/
# ↑ one pool: tagged flows go to the right device, everything else to whichever device is free
```

| Option | Meaning |
|---|---|
| `--android-target auto\|droidsim\|emulator` | which Android devices this run may use (env `MAESTRO_ANDROID_TARGET`) |
| `--start-droidsim` | run on droidsim: reuse free instances, start more up to `--parallel N`, stop the started ones after. With `auto` it means the `droidsim` target: phones and emulators join only if listed in `--device`. Not with `emulator` |
| `--emulator-tags a,b` | extra tags that mean "emulator only" for your project, e.g. `maps,payments` |
| `--settle-mode auto\|maestro\|fast` | `fast` ends `when`/`while` conditions and each scroll's find once the UI has settled instead of at the timeout; `auto` (default) is fast on droidsim only (env `MAESTRO_SETTLE_MODE`, [details](docs/droidsim.md#settle-mode)) |
| `MAESTRO_DROIDSIM_PORTS=5588-5598` | ports `--start-droidsim` may use (default even ports 5584–5598) |
| `--app-state-dir DIR` | EXPERIMENTAL: where the droidsim-only `saveAppState`/`restoreAppState` commands keep snapshots ([docs](docs/experimental-app-state.md)) |

**What stays on an emulator** (tag those flows `emulator-only`): Google Play Services (Maps, fused location, most
Firebase), permission dialogs (droidsim grants everything), other apps and system UI (notifications, Settings,
browser, deep links into other apps), network toggles, background/lifecycle tests, R8/minified builds and performance
numbers. The [full list](docs/droidsim.md#what-stays-on-an-emulator) has the details.

## How it works

```
 maestro-runner ──── adb ─────────────► droidsim adbd     install, am start, pm clear, getprop
       │
       └─── unix socket ──────────────► ~/.apksim/run/<instance>/control.sock
             dump-views   → view tree (Views + Compose) → selectors          ~5 ms
             input tap / swipe / text / key                                  ~2 ms
             screenshot, rotate, location, am force-stop                     ~10–100 ms
```

Maestro, UiAutomator2 and Appium all put an instrumentation server *inside* the device. droidsim runs one app per
process, so that server would kill the app under test and couldn't see its windows anyway. droidsim's own `adb shell
input`, `screencap` and `uiautomator` don't work either.

What droidsim does have is an undocumented control socket for each running instance. The `droidsim` driver
(`pkg/driver/droidsim`) talks to it directly. It turns the JSON view hierarchy into UI Automator page source, so the
existing selector engine works unchanged, and sends touches, keys and IME text straight to the app. View dumps and
input take a few milliseconds, with no on-device server and no HTTP round trips.

📖 **Protocol reference:** [droidsim (apksim) control socket: UI automation without UI Automator](https://gist.github.com/tajchert/c7e45d3c9037e4a82995e634a4856766).
It covers the wire format, every command, the JSON schemas and the adb commands that are broken on droidsim. Use it to
build your own tooling.

> [!WARNING]
> The control socket is not a public API. It was worked out from the binaries and tested with Android CLI
> `1.1.17205650`. A future `android` CLI update may change it. Pin the CLI version in CI.

## Quick start

**Requirements:** macOS arm64 or Linux x86_64 · Go 1.26+ · `adb` · Google's
[`android` CLI](https://developer.android.com/tools) with the apksim pack (`android update`, then run `android apksim` once).

```bash
git clone <this repo> && cd maestro-runner-droidsim
go build -o maestro-runner .

export ADB_MDNS=0 ADB_MDNS_OPENSCREEN=0         # keeps the adb server from restarting

# Let maestro-runner manage droidsim for the run…
./maestro-runner --start-droidsim --app-file app-debug.apk test flows/

# …or start an instance yourself and reuse it across runs
ANDROID_CLI_APKSIM=1 android --no-metrics apksim -- adbd --port 5584 --headless --instance droidsim-5584 &
adb connect 127.0.0.1:5584
./maestro-runner --device 127.0.0.1:5584 --app-file app-debug.apk test flows/
```

On a droidsim device the `droidsim` driver is selected automatically: it's detected with `getprop ro.droidsim`. Try it
on the bundled sample app (`testapps/android`) and e2e flows:

```bash
scripts/e2e.sh --target droidsim       # runs 15 of the 16 flows; the emulator-only one is skipped
scripts/e2e.sh --target emulator       # runs 13; the three droidsim-only flows are skipped
```

See **[docs/droidsim.md](docs/droidsim.md)** for targeting, parallel runs, troubleshooting and limitations.

## Everything else from maestro-runner

This fork keeps changes additive and gated on droidsim detection, and it tracks upstream. Everything
[maestro-runner](https://github.com/devicelab-dev/maestro-runner) does works as before:

| Driver | Platform | Notes |
|---|---|---|
| **droidsim** | Android on droidsim | *this fork*; default on a droidsim device |
| DeviceLab | Android | default on emulators and phones; on-device WebSocket agent |
| UIAutomator2 | Android | `--driver uiautomator2` |
| DeviceLab | iOS | simulators and real iPhones (`--team-id`) |
| WDA | iOS | `--driver wda` |
| Browser (CDP) | Web | `--platform web`, Chrome/Chromium |
| Appium | Android & iOS | `--driver appium`, cloud grids (BrowserStack, Sauce Labs, LambdaTest, TestingBot) |

```bash
maestro-runner test flow.yaml                               # Android
maestro-runner --platform ios test flow.yaml                # iOS
maestro-runner --platform web test flow.yaml                # desktop Chrome
maestro-runner --parallel 3 test flows/                     # parallel, dynamic work distribution
maestro-runner doctor                                       # check the toolchain
```

The rest is unchanged from upstream: HTML, JUnit and Allure reports, `assertScreenshot` visual regression, JavaScript
scripting, per-command timeouts, `suite: true` flow files, and more. See the
[upstream documentation](https://open.devicelab.dev/maestro-runner/docs/getting-started) and
[flow commands](https://open.devicelab.dev/maestro-runner/docs/flow-commands).

## Telemetry

maestro-runner (upstream) sends one anonymous usage event at the end of each `test` run. It contains counts and
versions only: no machine or user id, flow names, selectors, app ids or error messages. Turn it off with
`MAESTRO_RUNNER_NO_TELEMETRY=1` or `DO_NOT_TRACK=1`, and turn off the update check with
`MAESTRO_RUNNER_NO_UPDATE_CHECK=1`. [Telemetry](https://open.devicelab.dev/maestro-runner/docs/telemetry) lists
every field.

## Contributing

Issues and PRs are welcome. Build with `go build -o maestro-runner .`, format with `gofmt -s -w`, and test with
`go test ./pkg/droidsim/... ./pkg/driver/droidsim/...` (the full suite is `go test ./pkg/...`). See
[AGENTS.md](AGENTS.md) for the layout and conventions, and [CONTRIBUTING.md](CONTRIBUTING.md) for upstream's guidelines.

## License

Apache License 2.0, see [LICENSE](LICENSE). Based on [devicelab-dev/maestro-runner](https://github.com/devicelab-dev/maestro-runner).
Not affiliated with mobile.dev (Maestro) or Google (droidsim/apksim).

### DeviceLab driver binaries

The prebuilt on-device agents behind `--driver devicelab` (the Android agent APKs and the iOS agent in
`drivers/ios/devicelab-ios-agent/`) are free to use with maestro-runner, including commercially, but they
are not open source. You may redistribute them unmodified as part of maestro-runner (forks, Docker images,
CI caches); you may not modify them, ship them separately, or reverse-engineer them, except as permitted by
applicable law. See [drivers/LICENSE-BINARIES.md](drivers/LICENSE-BINARIES.md) for the full terms.
Everything else in this repository, including the other drivers, keeps its open-source license.
