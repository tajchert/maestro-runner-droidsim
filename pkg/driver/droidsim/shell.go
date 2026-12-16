package droidsim

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/droidsim"
	"github.com/devicelab-dev/maestro-runner/pkg/logger"
)

// Shell is the uiautomator2 driver's ShellExecutor on droidsim. droidsim's
// adbd runs a subset of the shell (no `sh -c`, pipes or most `cmd`
// services), so each command the driver issues is either sent to the control
// socket, answered here, passed to adb unchanged, or refused with an
// "unsupported on droidsim" error.
type Shell struct {
	raw    droidsim.Shell
	client *Client

	revokeWarned sync.Once

	// StopTimeout bounds the wait for an app to exit after a stop.
	StopTimeout time.Duration
}

// NewShell returns the shim over raw, the device's adb shell.
func NewShell(raw droidsim.Shell, client *Client) *Shell {
	return &Shell{raw: raw, client: client, StopTimeout: 10 * time.Second}
}

// Screenshot captures the display through the socket (screencap does not
// work on droidsim).
func (s *Shell) Screenshot() ([]byte, error) { return s.client.Screenshot() }

var (
	reLocation = regexp.MustCompile(`--es latitude (\S+) --es longitude (\S+)`)
	reURL      = regexp.MustCompile(`-d\s+'?([^'\s]+)'?`)
)

// unsupportedPrefixes are commands with no droidsim equivalent.
var unsupportedPrefixes = []struct{ prefix, what string }{
	{"cmd statusbar", "openNotifications"},
	{"monkey", "monkey launch"},
	{"screenrecord", "startRecording"},
	{"pgrep screenrecord", "startRecording"},
	{"cmd connectivity", "setAirplaneMode"},
	{"settings put global airplane_mode_on", "setAirplaneMode"},
	{"am broadcast -a android.intent.action.AIRPLANE_MODE", "setAirplaneMode"},
	{"am broadcast -a android.intent.action.MEDIA_SCANNER_SCAN_FILE", "addMedia"},
	{"mkdir ", "addMedia"},
	{"cmd media_provider", "addMedia"},
	{"content ", "addMedia"},
}

// Shell runs one command the uiautomator2 driver issues.
func (s *Shell) Shell(cmd string) (string, error) {
	c := strings.TrimSpace(cmd)
	f := strings.Fields(c)
	if len(f) == 0 {
		return "", nil
	}
	arg := func(i int) string {
		if i < len(f) {
			return unquote(f[i])
		}
		return ""
	}

	for _, u := range unsupportedPrefixes {
		if strings.HasPrefix(c, u.prefix) {
			return "", errUnsupported(u.what + " (`" + c + "`)")
		}
	}

	switch {
	// App lifecycle.
	case strings.HasPrefix(c, "am force-stop "), strings.HasPrefix(c, "am kill "):
		return "", s.stopApp(arg(2))
	case strings.HasPrefix(c, "pm clear "):
		pkg := arg(2)
		if strings.HasPrefix(pkg, "com.android.providers.media") {
			return "", errUnsupported("removeMedia")
		}
		if err := s.stopApp(pkg); err != nil {
			return "", err
		}
		s.client.ForgetLauncher(pkg)
		out, err := s.raw.Shell(c)
		s.client.DiscoverBridge(pkg, 0)
		return out, err
	case strings.HasPrefix(c, "pidof "):
		// One app runs per instance; it is pkg when one of its windows is.
		if s.running(arg(1)) {
			return "1\n", nil
		}
		return "", nil
	case strings.HasPrefix(c, "dumpsys activity activities |"):
		// The clear waits (core/androidclear.go): count the app's screens and
		// task as one per `grep -c` while that app runs.
		n := 0
		if s.runningIn(c) {
			n = 1
		}
		count := strings.Count(c, "grep -c")
		return strings.TrimSpace(strings.Repeat(strconv.Itoa(n)+"\n", count)) + "\n", nil
	case strings.HasPrefix(c, "cmd activity clear-exit-info"), strings.HasPrefix(c, "dumpsys activity exit-info"):
		return "", nil
	case strings.HasPrefix(c, "am start-activity "):
		return s.raw.Shell("am start " + strings.TrimPrefix(c, "am start-activity "))
	case strings.HasPrefix(c, "am start") && strings.Contains(c, "android.intent.action.VIEW"):
		// adbd takes the single-quoted URL (core.ShellQuote) as one argument,
		// `&` and `?` included; the socket's `am start` would keep the quotes.
		m := reURL.FindStringSubmatch(c)
		if m != nil {
			u := strings.ToLower(m[1])
			if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
				return "", errUnsupported("openLink/openBrowser for web URLs (they open on the host)")
			}
		}
		return s.raw.Shell(c)

	// Input goes through the socket.
	case strings.HasPrefix(c, "input "):
		return s.input(c, f)

	// Keyboard: droidsim shows no soft keyboard.
	case strings.HasPrefix(c, "dumpsys window InputMethod"):
		return "mInputShown=false\n", nil

	// Display rotation.
	case c == "dumpsys display":
		cx, cancel := ctx()
		defer cancel()
		d, err := s.client.sock.Display(cx)
		if err != nil {
			return "", nil // unobservable: core.waitForRotation moves on
		}
		return fmt.Sprintf("mCurrentOrientation=%d\n", droidsim.RotationIndex(d.Rotation)), nil
	case strings.HasPrefix(c, "settings put system accelerometer_rotation"):
		return "", nil
	case strings.HasPrefix(c, "settings put system user_rotation "):
		r, err := strconv.Atoi(arg(4))
		if err != nil || r < 0 || r > 3 {
			return "", fmt.Errorf("droidsim: bad rotation in %q", c)
		}
		cx, cancel := ctx()
		defer cancel()
		err = s.client.sock.Rotate(cx, r*90)
		s.client.Invalidate()
		return "", err

	// Dark mode.
	case c == "cmd uimode night":
		cx, cancel := ctx()
		defer cancel()
		out, err := s.client.sock.Cmd(cx, "night")
		return string(out), err
	case strings.HasPrefix(c, "cmd uimode night "):
		on := arg(3) == "yes"
		cx, cancel := ctx()
		defer cancel()
		err := s.client.sock.Night(cx, on)
		s.client.Invalidate()
		return "", err

	// Location: the Appium settings app is not needed; the fake
	// LocationManager takes the fix directly.
	case strings.HasPrefix(c, "appops set io.appium.settings"),
		strings.HasPrefix(c, "am stopservice io.appium.settings"):
		return "", nil
	case (strings.HasPrefix(c, "am start-foreground-service") || strings.HasPrefix(c, "am startservice")) &&
		strings.Contains(c, "io.appium.settings"):
		m := reLocation.FindStringSubmatch(c)
		if m == nil {
			return "", fmt.Errorf("droidsim: no location in %q", c)
		}
		lat, err1 := strconv.ParseFloat(unquote(m[1]), 64)
		lon, err2 := strconv.ParseFloat(unquote(m[2]), 64)
		if err1 != nil || err2 != nil {
			return "", fmt.Errorf("droidsim: bad location in %q", c)
		}
		cx, cancel := ctx()
		defer cancel()
		return "Starting service: droidsim location\n", s.client.sock.SetLocation(cx, lat, lon)

	// Recording cleanup runs best-effort; nothing to clean.
	case strings.HasPrefix(c, "pkill -INT screenrecord"), strings.HasPrefix(c, "rm -f /sdcard/maestro"):
		return "", nil
	}

	if strings.ContainsAny(c, "|;&><`$") {
		return "", errUnsupported("the shell command `" + c + "`")
	}
	if isPermissionChange(f) {
		s.changePermission(f)
		return "", nil
	}
	return s.raw.Shell(c)
}

// stopApp stops pkg through the socket and waits for it to exit (including
// verifying any tracked host process/port is gone, force-killing after 10s).
func (s *Shell) stopApp(pkg string) error {
	oldPID, oldPort := s.client.bridgeTargetForStop(pkg)
	s.client.clearBridge()

	sock := s.client.sock
	cx, cancel := context.WithTimeout(context.Background(), s.StopTimeout)
	defer cancel()
	var err error
	if sock.IsRunning(cx, pkg) {
		stopStart := time.Now()
		if err = sock.ForceStop(cx, pkg); err != nil {
			return err
		}
		s.client.Invalidate()
		err = sock.WaitGone(cx, 20*time.Millisecond)
		logger.Debug("droidsim: ForceStop+WaitGone %s took %s (err=%v)",
			pkg, time.Since(stopStart).Round(time.Millisecond), err)
	}
	s.client.waitOldProcessGone(oldPID, oldPort)
	return err
}

// running reports whether pkg is the app running on the instance.
func (s *Shell) running(pkg string) bool {
	cx, cancel := ctx()
	defer cancel()
	return s.client.sock.IsRunning(cx, pkg)
}

// runningIn reports whether the running app's package appears in cmd, as is
// or regex-escaped (core.grepPackage). An app with no window counts.
func (s *Shell) runningIn(cmd string) bool {
	cx, cancel := ctx()
	defer cancel()
	sock := s.client.sock
	if !sock.SocketExists() {
		return false
	}
	pkgs, err := sock.RunningPackages(cx)
	if errors.Is(err, droidsim.ErrNotRunning) {
		return false
	}
	if err != nil || len(pkgs) == 0 {
		return true
	}
	for _, p := range pkgs {
		if strings.Contains(cmd, p) || strings.Contains(cmd, regexp.QuoteMeta(p)) {
			return true
		}
	}
	return false
}

// input maps `input tap|swipe|keyevent|text|draganddrop` to the socket.
func (s *Shell) input(raw string, f []string) (string, error) {
	if len(f) < 2 {
		return "", fmt.Errorf("droidsim: bad input command")
	}
	var line string
	switch f[1] {
	case "tap", "swipe":
		line = strings.Join(f, " ")
	case "keyevent":
		if len(f) < 3 {
			return "", fmt.Errorf("droidsim: input keyevent needs a key")
		}
		keys := f[2:]
		if keys[0] == "--longpress" {
			return "", errUnsupported("input keyevent --longpress")
		}
		for i, k := range keys {
			keys[i] = strings.TrimPrefix(unquote(k), "KEYCODE_")
		}
		line = "input key " + strings.Join(keys, " ")
	case "text":
		return "", s.client.typeText(inputText(raw))
	default:
		return "", errUnsupported("input " + f[1])
	}
	return "", s.client.cmd(line)
}

// inputText decodes the argument of `input text ARG` as adb's input tool
// gets it: one layer of shell quoting, `\X` escapes and %s for a space.
// Spacing inside quotes is kept.
func inputText(cmd string) string {
	arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cmd), "input text"))
	if q := unquote(arg); q != arg {
		arg = q
	} else {
		var b strings.Builder
		for i := 0; i < len(arg); i++ {
			if arg[i] == '\\' && i+1 < len(arg) {
				i++
			}
			b.WriteByte(arg[i])
		}
		arg = b.String()
	}
	return strings.ReplaceAll(arg, "%s", " ")
}

// unquote strips one layer of shell single or double quotes.
func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'' || s[0] == '"' && s[len(s)-1] == '"') {
		return strings.ReplaceAll(s[1:len(s)-1], `'\''`, `'`)
	}
	return s
}
