package droidsim

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	"github.com/devicelab-dev/maestro-runner/pkg/droidsim"
	"github.com/devicelab-dev/maestro-runner/pkg/logger"
)

const (
	bridgeIdlePoll     = 50 * time.Millisecond
	gestureIdlePoll    = 30 * time.Millisecond
	gestureIdleTimeout = 3 * time.Second
)

// The client is a core.SettleProbe: droidsim shows both halves of "the UI
// has settled" cheaply. The view dump says what is on screen; the vsync and
// gpu counters say whether the app is still drawing frames (a spinner or an
// animation keeps them moving while the view tree stays the same).
var _ core.SettleProbe = (*Client)(nil)

// SetSettleMode turns fast settling on or off for this client. auto and fast
// turn it on: droidsim supports it.
func (c *Client) SetSettleMode(m core.SettleMode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settleOn = m.Fast(true)
	if c.settleCfg == (core.SettleConfig{}) {
		c.settleCfg = core.DefaultSettleConfig()
	}
}

// SettleConfig implements core.SettleProbe.
func (c *Client) SettleConfig() (core.SettleConfig, bool) {
	c.mu.Lock()
	cfg := c.settleCfg
	hasBridge := c.bridge != nil && c.bridge.Available()
	on := c.settleOn
	c.mu.Unlock()
	if hasBridge && cfg.Interval < bridgeIdlePoll {
		cfg.Interval = bridgeIdlePoll
	}
	return cfg, on
}

// settleKey is the dump-cache query key of the settle sampler. Asking it
// again reads a fresh dump, no sooner than MinInterval after the last one, and
// a find polling in parallel shares that dump.
const settleKey = "\x00settle"

// errNoFinishedDraw keeps a sample from counting while the top window has not
// finished a draw yet (an activity on its way in).
var (
	errNoFinishedDraw     = errors.New("droidsim: top window has no finished draw")
	errFlutterBusy        = errors.New("droidsim: flutter bridge /idle reported false")
	errFlutterIdleConfirm = errors.New("droidsim: awaiting second consecutive flutter bridge /idle=true")
)

func (c *Client) setIdleStreak(v int) {
	c.mu.Lock()
	c.idleStreak = v
	c.mu.Unlock()
}

func (c *Client) incIdleStreak() int {
	c.mu.Lock()
	c.idleStreak++
	v := c.idleStreak
	c.mu.Unlock()
	return v
}

// SettleSample implements core.SettleProbe: a hash of the view tree (as the
// UIAutomator XML the selectors match, which leaves out droidsim's counters
// and other volatile fields) and of each window's identity, focus and
// finished draws, plus the app's frame counters. When the Flutter bridge is
// available, /idle must also return idle=true on two consecutive 50ms polls.
// While the top window has no finished draw or Flutter is busy, it reports an
// error, which never counts as settled.
func (c *Client) SettleSample(ctx context.Context) (core.SettleSample, error) {
	frames, err := c.frameCounters(ctx)
	if err != nil {
		return core.SettleSample{}, err
	}
	s, err := c.snapshotFor(settleKey)
	if err != nil {
		return core.SettleSample{}, err
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(s.xml))
	if s.dump != nil {
		if n := len(s.dump.Windows); n > 0 && s.dump.Windows[n-1].DrawsFinished == 0 {
			return core.SettleSample{}, errNoFinishedDraw
		}
		for _, w := range s.dump.Windows {
			_, _ = fmt.Fprintf(h, "\x00%s\x00%s\x00%d %t %t", w.Name, w.Title, w.DrawsFinished, w.Focused, w.HasWindowFocus)
		}
	}
	if b := c.activeBridge(); b != nil && b.Available() {
		st, berr := b.IdleContext(ctx)
		if berr != nil {
			c.setIdleStreak(0)
			if ctx.Err() == nil {
				c.handleBridgeError(b, berr)
			} else {
				logger.Warn("droidsim: flutter bridge /idle timed out while settling: %v", berr)
			}
			return core.SettleSample{}, berr
		}
		if !st.Idle {
			c.setIdleStreak(0)
			if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= bridgeIdlePoll {
				logger.Warn("droidsim: flutter bridge /idle stayed false at settle ceiling (hasScheduledFrame=%v transientCallbacks=%d) — treating as settled",
					st.HasScheduledFrame, st.TransientCallbacks)
			}
			return core.SettleSample{}, errFlutterBusy
		}
		if c.incIdleStreak() < 2 {
			return core.SettleSample{}, errFlutterIdleConfirm
		}
		frames += " idle=true"
	}
	return core.SettleSample{Tree: h.Sum64(), Frames: frames}, nil
}

// WaitForAnimationToEnd implements uia2driver.AnimationWaiter when the Flutter
// bridge is available: waits until droidsim settles AND /idle returns true on
// two consecutive 50ms polls, bounded by timeoutMs (default 15s). If the timeout
// expires while /idle is still false, logs a warning and returns settled.
func (c *Client) WaitForAnimationToEnd(timeoutMs int) (bool, string, error) {
	b := c.activeBridge()
	if b == nil || !b.Available() {
		return false, "", nil
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cfg, _ := c.SettleConfig()
	if cfg == (core.SettleConfig{}) {
		cfg = core.DefaultSettleConfig()
	}
	if cfg.Interval < bridgeIdlePoll {
		cfg.Interval = bridgeIdlePoll
	}

	c.setIdleStreak(0)
	start := time.Now()
	cx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	tr := core.NewSettleTracker(cfg, start)
	var lastErr error
	for {
		sample, err := c.SettleSample(cx)
		if err == nil {
			if tr.Observe(sample, time.Now()) {
				return true, fmt.Sprintf("Animation ended (%dms)", time.Since(start).Milliseconds()), nil
			}
		} else {
			tr.Reset()
			lastErr = err
		}
		select {
		case <-cx.Done():
			logger.Warn("droidsim: waitForAnimationToEnd did not reach idle within %s (last: %v) — continuing as settled", timeout, lastErr)
			return true, fmt.Sprintf("Animation did not settle within %s — continuing", timeout), nil
		case <-time.After(cfg.Interval):
		}
	}
}

// WaitGestureIdle waits until /idle returns true on two consecutive 30ms polls
// before executing a pointer gesture, capped at 3s. Returns true if an idle wait
// ran (so selector-based callers re-find the element with post-idle bounds), or
// false if the bridge is unavailable or errored.
func (c *Client) WaitGestureIdle(op string) bool {
	b := c.activeBridge()
	if b == nil || !b.Available() {
		return false
	}
	poll := c.gestureIdlePoll
	if poll <= 0 {
		poll = gestureIdlePoll
	}
	timeout := c.gestureIdleTimeout
	if timeout <= 0 {
		timeout = gestureIdleTimeout
	}
	start := time.Now()
	deadline := start.Add(timeout)
	streak := 0
	polls := 0
	var last droidsim.IdleStatus
	for {
		polls++
		st, err := b.Idle()
		if err != nil {
			c.handleBridgeError(b, err)
			logger.Debug("droidsim: pre-%s /idle failed after %s (%d polls): %v — proceeding",
				op, time.Since(start).Round(time.Millisecond), polls, err)
			return false
		}
		last = st
		if st.Idle {
			streak++
			if streak >= 2 {
				logger.Debug("droidsim: pre-%s idle ready in %s (%d polls)",
					op, time.Since(start).Round(time.Millisecond), polls)
				c.Invalidate()
				return true
			}
		} else {
			streak = 0
		}
		if time.Now().After(deadline) {
			logger.Warn("droidsim: pre-%s /idle stayed busy after %s ceiling (hasScheduledFrame=%v transientCallbacks=%d) — proceeding",
				op, time.Since(start).Round(time.Millisecond), last.HasScheduledFrame, last.TransientCallbacks)
			c.Invalidate()
			return true
		}
		time.Sleep(poll)
	}
}

// frameCounters reads the vsync callbacks delivered to the app (one per
// frame it asks for) and the renderer's buffer swaps (one per frame drawn).
func (c *Client) frameCounters(ctx context.Context) (string, error) {
	v, err := c.sock.Cmd(ctx, "vsync")
	if err != nil {
		return "", err
	}
	g, err := c.sock.Cmd(ctx, "gpu")
	if err != nil {
		return "", err
	}
	return parseFrameCounters(string(v), string(g))
}

// parseFrameCounters reduces the vsync and gpu replies to one comparable
// string. Each reply is key=value tokens (vsync: "delivered=3
// delivered_presenter=0 delivered_timer=3 ..."); a counter is the sum of the
// tokens with exactly its key, over every line. A reply without its counter
// is an error: settling on the view tree alone would miss a spinner.
func parseFrameCounters(vsync, gpu string) (string, error) {
	d, ok := sumCounter(vsync, "delivered")
	if !ok {
		return "", fmt.Errorf("droidsim: vsync reply has no delivered counter: %q", vsync)
	}
	sw, ok := sumCounter(gpu, "swaps")
	if !ok {
		return "", fmt.Errorf("droidsim: gpu reply has no swaps counter: %q", gpu)
	}
	return "vsync=" + strconv.FormatUint(d, 10) + " swaps=" + strconv.FormatUint(sw, 10), nil
}

// sumCounter adds up the key=N tokens of reply with exactly key.
func sumCounter(reply, key string) (sum uint64, found bool) {
	for _, tok := range strings.Fields(reply) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || k != key {
			continue
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		sum += n
		found = true
	}
	return sum, found
}
