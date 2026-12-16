package droidsim

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	uia2driver "github.com/devicelab-dev/maestro-runner/pkg/driver/uiautomator2"
	"github.com/devicelab-dev/maestro-runner/pkg/logger"
)

// Bounds for the wait after a launch. The app's window is drawn by then; the
// wait ends once nothing has changed for the quiet window, and gives up after
// launchSettleMax (the pause launchApp takes on other Android targets), which
// an app that animates on its first screen always reaches.
const (
	defaultLaunchQuiet = 250 * time.Millisecond
	launchSettleMax    = time.Second
	launchPoll         = 20 * time.Millisecond
)

// LaunchQuietEnv overrides the quiet window, in milliseconds. A window over
// half of launchSettleMax raises the limit to twice the window; 0 skips the
// wait.
const LaunchQuietEnv = "MAESTRO_DROIDSIM_LAUNCH_QUIET_MS"

var _ uia2driver.LaunchReadyClient = (*Client)(nil)

// launchQuietWindow is the quiet window and the limit of the wait.
func launchQuietWindow() (quiet, limit time.Duration) {
	quiet = defaultLaunchQuiet
	if v := strings.TrimSpace(os.Getenv(LaunchQuietEnv)); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms >= 0 {
			quiet = time.Duration(ms) * time.Millisecond
		} else {
			logger.Warn("droidsim: %s=%q is not a number of milliseconds; using %s", LaunchQuietEnv, v, quiet)
		}
	}
	return quiet, max(launchSettleMax, 2*quiet)
}

// WaitsForLaunchReady tells the uiautomator2 driver that LaunchApp returns
// only once the app is ready, so it adds no pause of its own.
func (c *Client) WaitsForLaunchReady() {}

// awaitFirstFrame waits until the launched app's first screen is settled. It
// reports nothing: the launch itself has already succeeded.
func (c *Client) awaitFirstFrame() {
	quiet, limit := launchQuietWindow()
	if quiet == 0 {
		return
	}
	poll := launchPoll
	hasBridge := false
	if b := c.activeBridge(); b != nil && b.Available() {
		hasBridge = true
		c.setIdleStreak(0)
		if poll < bridgeIdlePoll {
			poll = bridgeIdlePoll
		}
	}
	cx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	settled, lastErr := awaitUnchanged(cx, quiet, poll, func() (string, error) { return c.frameState(cx) })
	if !settled {
		if hasBridge {
			logger.Warn("droidsim: first screen /idle did not settle within %s (last: %v) — treating as settled", limit, lastErr)
		} else {
			logger.Debug("droidsim: first screen did not settle within %s (quiet window %s, last error: %v)", limit, quiet, lastErr)
		}
	}
}

// frameState is everything that changes while the app is still drawing: the
// renderer's swap and latch counters, the delivered vsyncs and the view tree
// (which carries each window's finished draws).
func (c *Client) frameState(cx context.Context) (string, error) {
	var state []byte
	for _, cmd := range []string{"gpu", "vsync", "dump-views"} {
		out, err := c.sock.Cmd(cx, cmd)
		if err != nil {
			return "", err
		}
		state = append(append(state, out...), 0)
	}
	if b := c.activeBridge(); b != nil && b.Available() {
		st, err := b.IdleContext(cx)
		if err != nil {
			c.setIdleStreak(0)
			if cx.Err() == nil {
				c.handleBridgeError(b, err)
			}
			return "", err
		}
		if !st.Idle {
			c.setIdleStreak(0)
			return "", errFlutterBusy
		}
		if c.incIdleStreak() < 2 {
			return "", errFlutterIdleConfirm
		}
	}
	return string(state), nil
}

// awaitUnchanged polls read until it has returned the same value for quiet, or
// cx ends. A failed read starts the quiet period over. It reports whether the
// value settled, and the last read error seen. The quiet rule is
// core.SettleTracker's, shared with --settle-mode fast (settle.go).
func awaitUnchanged(cx context.Context, quiet, poll time.Duration, read func() (string, error)) (settled bool, lastErr error) {
	tr := core.NewSettleTracker(core.SettleConfig{Window: quiet, Floor: 0}, time.Now())
	for {
		state, err := read()
		if err != nil {
			tr.Reset()
			lastErr = err
		} else if tr.Observe(core.SettleSample{Frames: state}, time.Now()) {
			return true, lastErr
		}
		select {
		case <-cx.Done():
			return false, lastErr
		case <-time.After(poll):
		}
	}
}
