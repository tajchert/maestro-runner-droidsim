# Running Flutter Apps on droidsim

`droidsim` (`apksim`) runs Android apps directly on macOS Apple Silicon without a full QEMU emulator. Flutter apps need a small release-only HTTP bridge inside the app so `maestro-runner` can inspect the `SemanticsNode` tree, commit text, wait for scheduler idle, and clean up/rediscover processes cleanly.

---

## 1. Building the App with the Autotest Bridge

Why `--release --dart-define=AUTOTEST=true` is required on droidsim:

- **No `--debug` or `--profile`:** droidsim does not permit `RWX` JIT `mmap` (debug crashes) and Dart VM Service / `--profile` hits `SIGBUS`. Only `--release` (AOT ARM64 + SkiaGL, with Impeller disabled) runs reliably.
- **Keep production builds clean:** guard the Dart bridge behind `const bool kAutotest = bool.fromEnvironment('AUTOTEST');` (`defaultValue: false`) so tree-shaking drops all bridge code from production releases built without `--dart-define=AUTOTEST=true`.
- **Example build (staging arm64):**

```bash
fvm flutter build apk --release \
  --flavor staging \
  --target lib/main_staging.dart \
  --target-platform android-arm64 \
  --dart-define=FLAVOR=staging \
  --dart-define=BASE_URL=http://10.100.140.9:8082 \
  --dart-define=AUTOTEST=true
```

Optional build-time port override: `--dart-define=AUTOTEST_PORT=47000`. By default `AUTOTEST_PORT=0` binds `127.0.0.1:0` (OS-assigned ephemeral port) so multiple droidsim instances never collide.

### Runner CLI Flags

| Flag / Env | Default | Behavior |
|---|---|---|
| `--flutter-bridge-port` (`MAESTRO_FLUTTER_BRIDGE_PORT`) | `-1` | `-1`: auto-discover port via `logcat` + `/ping`; `> 0`: fixed loopback port; `0`: disable bridge |
| `--no-droidsim-crash-retry` (`MAESTRO_NO_DROIDSIM_CRASH_RETRY`) | `false` | Disable automatic 1x flow retry on droidsim process crash |

---

## 2. Bridge Endpoint Protocol (`127.0.0.1:<port>`)

On startup (after `WidgetsFlutterBinding.ensureInitialized()`, before `runApp()`), the bridge forces Flutter semantics on (`SemanticsBinding.instance.ensureSemantics()`), binds `127.0.0.1:<port>` on an auxiliary isolate using POSIX C sockets via `dart:ffi` (`send` with `MSG_NOSIGNAL`), and logs one line to `flutter` logcat:

```text
AUTOTEST_BRIDGE listening port=<port> pkg=<packageName> pid=<pid>
```

| Method & Path | Request Body | Response | Notes |
|---|---|---|---|
| `GET /ping` | — | `200` `{"ok":true,"pkg":"<appId>","pid":<pid>}` | Runner verifies `pkg == appId` and `pid == pid` from logcat; legacy plain-text `"ok"` is rejected |
| `GET /semantics` | — | `200` `{"roots":[SemanticsNode...]}` | Awaits `endOfFrame`, dumps tree in physical screen pixels; runner grafts into `FlutterView`/`FlutterSurfaceView`/`FlutterTextureView` |
| `GET /idle` | — | `200` `{"idle":bool,"hasScheduledFrame":bool,"transientCallbacks":int}` | Non-blocking check of `SchedulerBinding.instance.hasScheduledFrame` and `transientCallbackCount` |
| `POST /input` | `{"text":"...","replace":false}` | `200` `{"text":"<after formatters>"}` / `409` | Inserts/replaces via `EditableTextState.userUpdateTextEditingValue`; `409` when no field focused -> runner falls back to `control.sock` |
| `POST /erase` | `{"count":N}` (`-1` = all) | `200` `{"text":"<after erase>"}` / `409` | Deletes `N` characters before selection or all text |
| `POST /unfocus` | — | `200` `{"ok":true}` | Calls `FocusManager.instance.primaryFocus?.unfocus()` for `hideKeyboard` |

---

## 3. Runner Integration Behavior

1. **Auto-discovery (`--flutter-bridge-port -1`):**
   - Runs at driver startup (when a running socket exists), after `launchApp` (only retries up to 2s when the window dump contains a Flutter host view), and after `clearState`.
   - Parses `logcat -d -s flutter` for the latest `AUTOTEST_BRIDGE listening` entry matching `pkg == appId`, filtered by the host PID of the `apksim_engine` bound to `<instanceDir>/launcher.conf`, and verifies `GET /ping` matches `pkg` and `pid`.
   - On any transport error to the bridge, the runner marks it unavailable, discards the old port, and re-discovers on the next call.
2. **Zombie cleanup (`stopApp` / `clearState`):**
   - After `ForceStop` + `WaitGone`, polls host PID and bridge port every `100ms` up to `10s`.
   - If still alive past `10s`, verifies `ps -o command= -p <pid>` still shows `apksim_engine` with the exact `<instanceDir>/launcher.conf` of that instance before sending `SIGKILL` (`kill -9`); mismatches are skipped with a warning.
3. **Pre-gesture idle wait & re-find:**
   - Before `tapOn` (selector or point), `doubleTapOn`, `longPressOn`, `swipe`, and `scroll`, polls `/idle` every `30ms` (up to a `3s` ceiling) until `idle=true` twice consecutively.
   - Selector-based gestures re-find the element *after* idle settles so fresh post-animation bounds are used.
4. **Automatic 1x infra crash retry:**
   - When a flow fails on `droidsim` with `no app running (control socket missing)` or a `DROIDSIM-RUN crash signal` log written during the flow under `~/.apksim/logs/`, the runner automatically reruns that flow once and annotates `report.json` / `junit-report.xml` with `infra retry: droidsim crash` and the log path (disable with `--no-droidsim-crash-retry`).

---

## 4. Known Limits on droidsim

- **`dart:io` `ServerSocket`/`HttpClient` broken (`ioctl` `FIONREAD`):** droidsim's `_bio_ioctl` does not translate Linux `FIONREAD` (`0x541B`) to Darwin (`0x4004667F`), causing `dart:io` sockets (`HttpServer`, `Dio` default adapter, `dart:io` `HttpClient`) to abort/close on read.
  - **Workaround in app:** bridge uses `dart:ffi` POSIX sockets (`recv`/`send` with `MSG_NOSIGNAL`), while `Dio` and `package:http` route HTTP traffic to Android's Java OkHttp stack over a `MethodChannel` when `AUTOTEST=true`.
- **Cronet / Play Services unavailable:** `cronet_http` fails TLS on droidsim without Play Services; use Java OkHttp via `MethodChannel` instead.
- **Shared host `logcat` across parallel instances:** all `apksim` instances on macOS share a single `logd` ring buffer, so `adb -s <serial> shell logcat` shows log lines from sibling instances. The runner disambiguates instances by matching each `AUTOTEST_BRIDGE listening ... pid=<N>` against the `apksim_engine` process holding `<instanceDir>/launcher.conf`.
- **Occasional `apksim_engine` `SIGSEGV` crashes:** intermittent native `signal 11` crashes can occur (especially on long list scrolls or `clearState` restarts). The runner clears the dead process/port and automatically retries the flow once by default.
