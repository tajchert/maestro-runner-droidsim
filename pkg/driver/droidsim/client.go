// Package droidsim drives an app on droidsim (apksim) through its control
// socket. It implements the uiautomator2 driver's client interface over the
// socket's view dump and input commands, so the uiautomator2 Driver (its
// selectors, waits and flow commands) runs unchanged on droidsim, with no
// on-device server.
package droidsim

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	uia2driver "github.com/devicelab-dev/maestro-runner/pkg/driver/uiautomator2"
	"github.com/devicelab-dev/maestro-runner/pkg/droidsim"
	"github.com/devicelab-dev/maestro-runner/pkg/logger"
	"github.com/devicelab-dev/maestro-runner/pkg/uiautomator2"
)

// Defaults for the dump cache and app launch.
const (
	// DefaultCacheTTL is how long one dump answers different queries. The
	// driver tries several selectors per poll; they share one dump.
	DefaultCacheTTL = 100 * time.Millisecond
	// DefaultMinInterval spaces fresh dumps out: the driver's find loops
	// poll without sleeping, which the uiautomator2 server's HTTP round trip
	// used to throttle.
	DefaultMinInterval = 50 * time.Millisecond
	// DefaultLaunchTimeout bounds launchApp's wait for the app's window.
	DefaultLaunchTimeout = 20 * time.Second

	defaultBridgeDiscoverTimeout = 2 * time.Second
	defaultBridgeDiscoverPoll    = 50 * time.Millisecond
	defaultProcessGoneTimeout    = 10 * time.Second
	defaultProcessGonePoll       = 100 * time.Millisecond
)

// Client implements uia2driver.UIA2Client over a droidsim control socket.
type Client struct {
	sock   *droidsim.Client
	shell  droidsim.Shell // the device's raw adb shell (not the Shell shim)
	bridge *droidsim.FlutterBridge

	bridgeMode      int    // -1 auto-discover (default), 0 disabled, >0 fixed port, -2 explicit test client
	appID           string // package ID used to filter AUTOTEST_BRIDGE logcat entries
	lastBridgePort  int
	lastBridgePID   int
	lastBridgePkg   string
	needsRediscover bool
	rediscoverMu    sync.Mutex

	// Host process / poll overrides for unit tests; zero values use defaults.
	hostProcessAlive      func(pid int) bool
	hostProcessKill       func(pid int) error
	hostProcessCommand    func(pid int) (string, error)
	hostPortListening     func(port int) bool
	instancePIDs          func() map[int]bool
	processGoneTimeout    time.Duration
	processGonePoll       time.Duration
	gestureIdlePoll       time.Duration
	gestureIdleTimeout    time.Duration
	discoverRetryInterval time.Duration

	CacheTTL      time.Duration
	MinInterval   time.Duration
	LaunchTimeout time.Duration

	fetchMu    sync.Mutex // one dump in flight; never held with mu while waiting
	mu         sync.Mutex
	snap       *snapshot
	gen        int // bumped by Invalidate; a dump read across a bump is not cached
	lastFetch  time.Time
	dispW      int // display size of the last dump, for clipping
	dispH      int
	selectors  map[string]*uiSelector
	elements   map[string]uiautomator2.ElementRect
	nextID     int
	clipboard  string
	launchers  map[string]string
	settleOn   bool // fast settle mode (settle.go)
	settleCfg  core.SettleConfig
	idleStreak int // consecutive bridge /idle == true polls (settle.go)
}

// snapshot is one view dump, converted and parsed.
type snapshot struct {
	at      time.Time
	dump    *droidsim.ViewDump
	xml     string
	all     []*uia2driver.ParsedElement
	visible []*uia2driver.ParsedElement // on screen with an area
	asked   map[string]bool
}

var (
	_ uia2driver.UIA2Client          = (*Client)(nil)
	_ uia2driver.TextEraser          = (*Client)(nil)
	_ uia2driver.DirectKeyboardHider = (*Client)(nil)
	_ uia2driver.AnimationWaiter     = (*Client)(nil)
	_ uia2driver.GestureIdleWaiter   = (*Client)(nil)
)

// NewClient returns a client for the instance behind sock. shell runs adb
// shell commands on the device (am start, pm path).
func NewClient(sock *droidsim.Client, shell droidsim.Shell) *Client {
	return &Client{
		sock:                  sock,
		shell:                 shell,
		bridgeMode:            -1,
		hostProcessAlive:      defaultHostProcessAlive,
		hostProcessKill:       defaultHostProcessKill,
		hostProcessCommand:    defaultHostProcessCommand,
		hostPortListening:     defaultHostPortListening,
		processGoneTimeout:    defaultProcessGoneTimeout,
		processGonePoll:       defaultProcessGonePoll,
		gestureIdlePoll:       gestureIdlePoll,
		gestureIdleTimeout:    gestureIdleTimeout,
		discoverRetryInterval: defaultBridgeDiscoverPoll,
		CacheTTL:              DefaultCacheTTL,
		MinInterval:           DefaultMinInterval,
		LaunchTimeout:         DefaultLaunchTimeout,
		selectors:             map[string]*uiSelector{},
		elements:              map[string]uiautomator2.ElementRect{},
		launchers:             map[string]string{},
	}
}

func defaultHostProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func defaultHostProcessKill(pid int) error {
	if pid <= 0 {
		return nil
	}
	return syscall.Kill(pid, syscall.SIGKILL)
}

func defaultHostProcessCommand(pid int) (string, error) {
	if pid <= 0 {
		return "", nil
	}
	out, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	return strings.TrimSpace(string(out)), err
}

func isOwnApksimProcess(cmd, expectedConf string) bool {
	if expectedConf == "" || cmd == "" {
		return false
	}
	return strings.Contains(cmd, "apksim_engine") && strings.Contains(cmd, expectedConf)
}

func defaultHostPortListening(port int) bool {
	if port <= 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 50*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Socket returns the control-socket client.
func (c *Client) Socket() *droidsim.Client { return c.sock }

func (c *Client) setAppID(appID string) {
	if appID == "" {
		return
	}
	c.mu.Lock()
	c.appID = appID
	c.mu.Unlock()
}

// SetFlutterBridgeConfig configures the Flutter bridge discovery mode:
// port == 0 disables the bridge; port > 0 binds a fixed loopback port;
// port < 0 (default -1) enables logcat auto-discovery for appID and performs
// an initial discovery probe.
func (c *Client) SetFlutterBridgeConfig(port int, appID string) {
	c.mu.Lock()
	c.bridgeMode = port
	if appID != "" {
		c.appID = appID
	}
	c.idleStreak = 0
	c.needsRediscover = false
	c.snap = nil
	c.gen++
	if port == 0 {
		c.bridge = nil
		c.mu.Unlock()
		return
	}
	if port > 0 {
		c.bridge = droidsim.NewFlutterBridge(port)
		c.mu.Unlock()
		c.pingBridge()
		return
	}
	c.bridge = nil
	c.mu.Unlock()

	var retry time.Duration
	if c.sock != nil && c.sock.SocketExists() {
		retry = defaultBridgeDiscoverTimeout
	}
	c.DiscoverBridge(appID, retry)
}

// SetFlutterBridgePort configures the Flutter bridge port (< 0 auto-discover,
// 0 disabled, > 0 fixed port).
func (c *Client) SetFlutterBridgePort(port int) {
	c.mu.Lock()
	appID := c.appID
	c.mu.Unlock()
	c.SetFlutterBridgeConfig(port, appID)
}

// SetFlutterBridge sets an explicit FlutterBridge (for tests) and probes /ping.
func (c *Client) SetFlutterBridge(b *droidsim.FlutterBridge) {
	c.mu.Lock()
	c.bridge = b
	c.needsRediscover = false
	if b == nil {
		c.bridgeMode = 0
	} else if b.Port() > 0 {
		c.bridgeMode = b.Port()
	} else {
		c.bridgeMode = -2
	}
	c.idleStreak = 0
	c.snap = nil
	c.gen++
	c.mu.Unlock()
	c.pingBridge()
}

// FlutterBridge returns the active bridge client, or nil if disabled/unconnected.
func (c *Client) FlutterBridge() *droidsim.FlutterBridge {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bridge
}

func (c *Client) bridgeClient() *droidsim.FlutterBridge {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bridge
}

func (c *Client) clearBridge() {
	c.mu.Lock()
	if c.bridge != nil {
		c.bridge.SetAvailable(false)
	}
	if c.bridgeMode != -2 {
		c.bridge = nil
	}
	c.idleStreak = 0
	c.needsRediscover = false
	c.mu.Unlock()
}

func (c *Client) pingBridge() {
	b := c.bridgeClient()
	if b == nil {
		return
	}
	ok, reason := b.PingExpect("", 0)
	c.mu.Lock()
	c.idleStreak = 0
	c.needsRediscover = false
	if ok {
		pkg, pid := b.Identity()
		c.lastBridgePort = b.Port()
		c.lastBridgePID = pid
		c.lastBridgePkg = pkg
	}
	c.mu.Unlock()
	if !ok {
		logger.Debug("droidsim: flutter bridge ping (port=%d) -> available=false (%s)", b.Port(), reason)
	} else {
		logger.Debug("droidsim: flutter bridge ping (port=%d) -> available=true", b.Port())
	}
}

// DiscoverBridge scans `logcat -d -s flutter` for the latest AUTOTEST_BRIDGE
// line matching appID and verifies GET /ping against both pkg and pid, retrying
// up to retryTimeout. In fixed-port mode (> 0), pings that fixed port instead.
func (c *Client) DiscoverBridge(appID string, retryTimeout time.Duration) bool {
	c.rediscoverMu.Lock()
	defer c.rediscoverMu.Unlock()

	c.mu.Lock()
	mode := c.bridgeMode
	if appID != "" {
		c.appID = appID
	} else {
		appID = c.appID
	}
	poll := c.discoverRetryInterval
	c.mu.Unlock()
	if poll <= 0 {
		poll = defaultBridgeDiscoverPoll
	}

	switch {
	case mode == 0:
		return false
	case mode == -2:
		c.pingBridge()
		b := c.bridgeClient()
		return b != nil && b.Available()
	case mode > 0:
		deadline := time.Now().Add(retryTimeout)
		for {
			b := droidsim.NewFlutterBridge(mode)
			if ok, _ := b.PingExpect(appID, 0); ok {
				pkg, pid := b.Identity()
				c.mu.Lock()
				c.bridge = b
				c.lastBridgePort = mode
				c.lastBridgePID = pid
				c.lastBridgePkg = pkg
				c.idleStreak = 0
				c.needsRediscover = false
				c.snap = nil
				c.gen++
				c.mu.Unlock()
				return true
			}
			if retryTimeout <= 0 || time.Now().After(deadline) {
				c.clearBridge()
				return false
			}
			time.Sleep(poll)
		}
	}

	// Auto-discover mode (mode == -1): require logcat entry + matching /ping.
	if appID == "" && c.sock != nil && c.sock.SocketExists() {
		cx, cancel := ctx()
		pkgs, err := c.sock.RunningPackages(cx)
		cancel()
		if err == nil && len(pkgs) > 0 {
			appID = pkgs[0]
		}
	}
	if appID == "" || c.shell == nil {
		c.clearBridge()
		logger.Debug("droidsim: flutter bridge auto-discover skipped (appID=%q)", appID)
		return false
	}

	deadline := time.Now().Add(retryTimeout)
	var lastReason string
	c.mu.Lock()
	pidFn := c.instancePIDs
	c.mu.Unlock()
	for {
		var allowedPIDs map[int]bool
		if pidFn != nil {
			allowedPIDs = pidFn()
		} else {
			allowedPIDs = c.defaultInstanceHostPIDs()
		}
		out, err := c.shell.Shell("logcat -d -s flutter")
		if err != nil {
			lastReason = fmt.Sprintf("logcat error: %v", err)
		} else if port, pkg, pid, found := droidsim.FindLatestBridgeEntryForPIDs(out, appID, allowedPIDs); !found {
			lastReason = fmt.Sprintf("no AUTOTEST_BRIDGE listening entry for pkg=%s (pids=%v)", appID, allowedPIDs)
		} else {
			cand := droidsim.NewFlutterBridge(port)
			if ok, reason := cand.PingExpect(appID, pid); ok {
				c.mu.Lock()
				c.bridge = cand
				c.lastBridgePort = port
				c.lastBridgePID = pid
				c.lastBridgePkg = pkg
				c.idleStreak = 0
				c.needsRediscover = false
				c.snap = nil
				c.gen++
				c.mu.Unlock()
				logger.Debug("droidsim: flutter bridge discovered port=%d pkg=%s pid=%d", port, pkg, pid)
				return true
			} else {
				lastReason = fmt.Sprintf("port=%d pkg=%s pid=%d rejected (%s)", port, pkg, pid, reason)
			}
		}
		if retryTimeout <= 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(poll)
	}

	c.clearBridge()
	logger.Debug("droidsim: flutter bridge unavailable for %s (%s)", appID, lastReason)
	return false
}

// activeBridge returns the usable bridge, automatically re-discovering if a
// previous transport error invalidated it.
func (c *Client) activeBridge() *droidsim.FlutterBridge {
	c.mu.Lock()
	mode := c.bridgeMode
	b := c.bridge
	rediscover := c.needsRediscover
	appID := c.appID
	c.mu.Unlock()

	if mode == 0 {
		return nil
	}
	if b != nil && b.Available() && !rediscover {
		return b
	}
	if !rediscover {
		return nil
	}
	if mode == -2 {
		c.pingBridge()
	} else {
		c.DiscoverBridge(appID, 500*time.Millisecond)
	}
	b = c.bridgeClient()
	if b != nil && b.Available() {
		return b
	}
	return nil
}

func (c *Client) handleBridgeError(b *droidsim.FlutterBridge, err error) {
	if b == nil || !droidsim.IsBridgeTransportError(err) {
		return
	}
	b.SetAvailable(false)
	c.mu.Lock()
	if c.bridge == b {
		if c.bridgeMode == -1 {
			c.bridge = nil // discard old port; force fresh discovery on next use
		}
		c.needsRediscover = true
		c.idleStreak = 0
	}
	c.mu.Unlock()
	logger.Debug("droidsim: flutter bridge transport error (%v); marked unavailable for rediscovery", err)
}

func (c *Client) bridgeTargetForStop(pkg string) (pid, port int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastBridgePkg != "" && pkg != "" && c.lastBridgePkg != pkg {
		return 0, 0
	}
	return c.lastBridgePID, c.lastBridgePort
}

func (c *Client) waitOldProcessGone(pid, port int) {
	if pid <= 0 && port <= 0 {
		return
	}
	c.mu.Lock()
	timeout := c.processGoneTimeout
	poll := c.processGonePoll
	aliveFn := c.hostProcessAlive
	killFn := c.hostProcessKill
	cmdFn := c.hostProcessCommand
	listenFn := c.hostPortListening
	c.mu.Unlock()

	if timeout <= 0 {
		timeout = defaultProcessGoneTimeout
	}
	if poll <= 0 {
		poll = defaultProcessGonePoll
	}
	isAlive := func() bool {
		return (pid > 0 && aliveFn != nil && aliveFn(pid)) ||
			(port > 0 && listenFn != nil && listenFn(port))
	}

	start := time.Now()
	if !isAlive() {
		logger.Debug("droidsim: old process cleanup pid=%d port=%d exited in 0ms", pid, port)
		c.clearTrackedPID()
		return
	}
	deadline := start.Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(poll)
		if !isAlive() {
			logger.Debug("droidsim: old process cleanup pid=%d port=%d exited in %s",
				pid, port, time.Since(start).Round(time.Millisecond))
			c.clearTrackedPID()
			return
		}
	}

	logger.Warn("droidsim: old process pid=%d port=%d still alive after %s; forcing kill -9",
		pid, port, time.Since(start).Round(time.Millisecond))
	if pid > 0 && killFn != nil {
		var cmd string
		var cmdErr error
		if cmdFn != nil {
			cmd, cmdErr = cmdFn(pid)
		}
		expectedConf := c.instanceLauncherConf()
		if cmdErr != nil || !isOwnApksimProcess(cmd, expectedConf) {
			logger.Warn("droidsim: skipping kill -9 pid=%d: process command %q (err=%v) does not match apksim_engine + %q",
				pid, strings.TrimSpace(cmd), cmdErr, expectedConf)
		} else if err := killFn(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
			logger.Warn("droidsim: kill -9 pid=%d failed: %v", pid, err)
		} else {
			reapDeadline := time.Now().Add(time.Second)
			for time.Now().Before(reapDeadline) && isAlive() {
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	c.clearTrackedPID()
}

func (c *Client) clearTrackedPID() {
	c.mu.Lock()
	c.lastBridgePID = 0
	c.lastBridgePort = 0
	c.lastBridgePkg = ""
	c.mu.Unlock()
}

func (c *Client) instanceLauncherConf() string {
	if c.sock == nil || c.sock.SocketPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(c.sock.SocketPath), "launcher.conf")
}

// defaultInstanceHostPIDs finds host apksim_engine PID(s) bound to this
// client's instance directory (<runDir>/<instance>/launcher.conf) so parallel
// droidsim instances sharing one logcat buffer pick only their own bridge.
func (c *Client) defaultInstanceHostPIDs() map[int]bool {
	confPath := c.instanceLauncherConf()
	if confPath == "" {
		return nil
	}
	out, err := exec.Command("ps", "-axo", "pid,command").Output()
	if err != nil {
		return nil
	}
	var pids map[int]bool
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, confPath) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil && pid > 0 {
			if pids == nil {
				pids = map[int]bool{}
			}
			pids[pid] = true
		}
	}
	return pids
}

// dumpViews reads the native window/view dump from the control socket and, when
// the Flutter bridge is available, grafts the Flutter semantics tree into the
// FlutterView host node.
func (c *Client) dumpViews(cx context.Context) (*droidsim.ViewDump, error) {
	d, err := c.sock.DumpViews(cx)
	if err != nil {
		return nil, err
	}
	if b := c.activeBridge(); b != nil && b.Available() {
		sem, berr := b.Semantics()
		if berr != nil {
			c.handleBridgeError(b, berr)
			logger.Debug("droidsim: flutter bridge /semantics failed: %v", berr)
		} else {
			droidsim.GraftFlutter(d, sem)
		}
	}
	return d, nil
}

func ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), droidsim.DefaultCmdTimeout)
}

// cmd runs one socket command and drops the cached dump, since commands
// change what is on screen.
func (c *Client) cmd(line string) error {
	cx, cancel := ctx()
	defer cancel()
	_, err := c.sock.Cmd(cx, line)
	c.Invalidate()
	return err
}

// Invalidate drops the cached dump so the next query reads the screen again.
func (c *Client) Invalidate() {
	c.mu.Lock()
	c.snap = nil
	c.gen++
	c.mu.Unlock()
}

// snapshotFor returns a dump to answer query key with. A dump answers each
// different query once while it is fresh; asking the same query again means
// the caller is polling, so a new dump is read, no sooner than MinInterval
// after the last.
func (c *Client) snapshotFor(key string) (*snapshot, error) {
	c.fetchMu.Lock()
	defer c.fetchMu.Unlock()

	c.mu.Lock()
	if s := c.snap; s != nil && time.Since(s.at) < c.CacheTTL && !s.asked[key] {
		s.asked[key] = true
		c.mu.Unlock()
		return s, nil
	}
	wait := c.MinInterval - time.Since(c.lastFetch)
	c.mu.Unlock()
	if wait > 0 {
		time.Sleep(wait)
	}

	c.mu.Lock()
	c.lastFetch = time.Now()
	gen := c.gen
	c.mu.Unlock()
	s, err := c.fetch()

	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.snap = nil
		return nil, err
	}
	s.asked[key] = true
	c.dispW, c.dispH = s.dump.Display.Width, s.dump.Display.Height
	if gen == c.gen {
		c.snap = s
	}
	return s, nil
}

func (c *Client) fetch() (*snapshot, error) {
	cx, cancel := ctx()
	defer cancel()
	d, err := c.dumpViews(cx)
	if err != nil {
		return nil, err
	}
	x, err := droidsim.ToUIAutomatorXML(d)
	if err != nil {
		return nil, err
	}
	all, err := uia2driver.ParsePageSource(string(x))
	if err != nil {
		return nil, fmt.Errorf("droidsim: parse page source: %w", err)
	}
	s := &snapshot{at: time.Now(), dump: d, xml: string(x), all: all, asked: map[string]bool{}}
	w, h := d.Display.Width, d.Display.Height
	for _, e := range all {
		b := e.Bounds
		if b.Width <= 0 || b.Height <= 0 {
			continue
		}
		if w > 0 && h > 0 && (b.X >= w || b.Y >= h || b.X+b.Width <= 0 || b.Y+b.Height <= 0) {
			continue
		}
		s.visible = append(s.visible, e)
	}
	return s, nil
}

// ---------------------------------------------------------------------------
// Element finding

// FindElement finds the first visible element a query matches, as the
// uiautomator2 server does. Supported: -android uiautomator (UiSelector
// chains), id, accessibility id and text.
func (c *Client) FindElement(strategy, selector string) (*uiautomator2.Element, error) {
	sel, err := c.selectorFor(strategy, selector)
	if err != nil {
		return nil, err
	}
	s, err := c.snapshotFor(strategy + "\x00" + selector)
	if err != nil {
		return nil, err
	}
	e := sel.find(s.visible)
	if e == nil {
		return nil, fmt.Errorf("element not found: %s=%s", strategy, selector)
	}
	return c.newElement(e), nil
}

func (c *Client) selectorFor(strategy, selector string) (*uiSelector, error) {
	key := strategy + "\x00" + selector
	c.mu.Lock()
	sel, ok := c.selectors[key]
	c.mu.Unlock()
	if ok {
		return sel, nil
	}
	q := `new UiSelector()`
	quoted := `"` + core.EscapeUiSelectorString(selector) + `"`
	switch strategy {
	case uiautomator2.StrategyUIAutomator:
		q = selector
	case uiautomator2.StrategyID:
		q += `.resourceId(` + quoted + `)`
	case uiautomator2.StrategyAccessibilityID:
		q += `.description(` + quoted + `)`
	case uiautomator2.StrategyText:
		q += `.text(` + quoted + `)`
	default:
		return nil, errUnsupported(fmt.Sprintf("find by %q", strategy))
	}
	sel, err := parseUiSelector(q)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if len(c.selectors) > 512 {
		c.selectors = map[string]*uiSelector{}
	}
	c.selectors[key] = sel
	c.mu.Unlock()
	return sel, nil
}

// ActiveElement returns the focused element: the deepest focused node of the
// topmost window that has one.
func (c *Client) ActiveElement() (*uiautomator2.Element, error) {
	c.Invalidate()
	s, err := c.snapshotFor("active")
	if err != nil {
		return nil, err
	}
	var best *uia2driver.ParsedElement
	for _, e := range s.all {
		if !e.Focused {
			continue
		}
		if best == nil {
			best = e
			continue
		}
		if isAncestor(best, e) {
			best = e
		}
	}
	if best == nil {
		return nil, fmt.Errorf("no active element")
	}
	return c.newElement(best), nil
}

func isAncestor(a, e *uia2driver.ParsedElement) bool {
	for p := e.Parent; p != nil; p = p.Parent {
		if p == a {
			return true
		}
	}
	return false
}

func rectOf(b core.Bounds) uiautomator2.ElementRect {
	return uiautomator2.ElementRect{X: b.X, Y: b.Y, Width: b.Width, Height: b.Height}
}

// clip limits r to a w x h display (no-op when the size is unknown).
func clip(r uiautomator2.ElementRect, w, h int) uiautomator2.ElementRect {
	if w <= 0 || h <= 0 {
		return r
	}
	l, t := max(r.X, 0), max(r.Y, 0)
	rr, b := min(r.X+r.Width, w), min(r.Y+r.Height, h)
	if rr <= l || b <= t {
		return r
	}
	return uiautomator2.ElementRect{X: l, Y: t, Width: rr - l, Height: b - t}
}

func center(r uiautomator2.ElementRect) (int, int) {
	return r.X + r.Width/2, r.Y + r.Height/2
}

// newElement wraps a parsed element as a cached element whose actions go
// through the socket.
func (c *Client) newElement(e *uia2driver.ParsedElement) *uiautomator2.Element {
	class := e.ClassName
	c.mu.Lock()
	// The element reports its real bounds, so visibility checks see a
	// partly off-screen element as such; taps and focus go to the centre of
	// its on-screen part.
	full := rectOf(e.Bounds)
	r := clip(full, c.dispW, c.dispH)
	c.nextID++
	id := "droidsim-" + strconv.Itoa(c.nextID)
	if len(c.elements) > 4096 {
		c.elements = map[string]uiautomator2.ElementRect{}
	}
	c.elements[id] = r
	c.mu.Unlock()

	el := uiautomator2.NewCachedElement(id, e.Text, full)
	if e.Text == "" && e.HintText != "" {
		el.SetShowingHint(false)
	}
	el.SetClickFunc(func() error {
		x, y := center(r)
		return c.Click(x, y)
	})
	el.SetSendKeysFunc(func(text string) error {
		if err := c.focus(r); err != nil {
			return err
		}
		return c.typeText(text)
	})
	el.SetClearFunc(func() error {
		if err := c.focus(r); err != nil {
			return err
		}
		return c.clearFocused()
	})
	el.SetTextFunc(func() (string, error) { return c.textAt(r, class) })
	return el
}

// focus taps the element unless it already has focus, and waits briefly for
// focus to arrive.
func (c *Client) focus(r uiautomator2.ElementRect) error {
	if c.focusedAt(r) {
		return nil
	}
	x, y := center(r)
	if err := c.Click(x, y); err != nil {
		return err
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if c.focusedAt(r) {
			return nil
		}
		time.Sleep(30 * time.Millisecond)
	}
	return nil // type anyway: the IME commits to whatever took focus
}

// focusedAt reports whether the focused node lies within r (a Compose text
// field's focused node can be the field or its inner editor).
func (c *Client) focusedAt(r uiautomator2.ElementRect) bool {
	cx, cancel := ctx()
	defer cancel()
	d, err := c.dumpViews(cx)
	if err != nil {
		return false
	}
	n := d.FocusedNode()
	if n == nil {
		return false
	}
	l, t, rr, b := n.Rect()
	x, y := (l+rr)/2, (t+b)/2
	return x >= r.X && x < r.X+r.Width && y >= r.Y && y < r.Y+r.Height
}

// clearFocused deletes the focused field's text through the Flutter bridge
// when available (falling back on 409) or through the host IME.
func (c *Client) clearFocused() error {
	if b := c.activeBridge(); b != nil && b.Available() {
		_, err := b.Erase(-1)
		if err == nil {
			logger.Debug("droidsim: clearFocused routed via flutter bridge /erase(-1)")
			c.Invalidate()
			return nil
		}
		c.handleBridgeError(b, err)
		if errors.Is(err, droidsim.ErrNoFocusedTextField) {
			logger.Debug("droidsim: flutter bridge /erase(-1) returned 409; falling back to control.sock")
		} else {
			logger.Debug("droidsim: flutter bridge /erase(-1) failed (%v); falling back to control.sock", err)
		}
	}
	if err := c.cmd("input key CTRL+A"); err != nil {
		return err
	}
	if err := c.cmd("input key DEL"); err != nil {
		return err
	}
	// Some editors ignore select-all; delete around the cursor as well. This
	// is best effort: an ERR (no editor) leaves the DEL above as the result.
	_ = c.cmd("input delete 100000 100000")
	return nil
}

// EraseText deletes count characters via the Flutter bridge when available.
// Returns handled=false when unavailable or HTTP 409 so the caller falls back.
func (c *Client) EraseText(count int) (bool, error) {
	b := c.activeBridge()
	if b == nil || !b.Available() {
		logger.Debug("droidsim: eraseText(%d) using standard path (flutter bridge unavailable)", count)
		return false, nil
	}
	_, err := b.Erase(count)
	if err == nil {
		logger.Debug("droidsim: eraseText(%d) routed via flutter bridge /erase", count)
		c.Invalidate()
		return true, nil
	}
	c.handleBridgeError(b, err)
	if errors.Is(err, droidsim.ErrNoFocusedTextField) {
		logger.Debug("droidsim: flutter bridge /erase(%d) returned 409; falling back to control.sock", count)
		return false, nil
	}
	logger.Debug("droidsim: flutter bridge /erase(%d) failed (%v); falling back to control.sock", count, err)
	return false, nil
}

// textAt re-reads the text of the element at r.
func (c *Client) textAt(r uiautomator2.ElementRect, class string) (string, error) {
	c.Invalidate()
	s, err := c.snapshotFor("text")
	if err != nil {
		return "", err
	}
	var fallback, moved *uia2driver.ParsedElement
	best := 0
	for _, e := range s.all {
		er := clip(rectOf(e.Bounds), s.dump.Display.Width, s.dump.Display.Height)
		if er == r {
			if e.ClassName == class {
				return e.Text, nil
			}
			if fallback == nil {
				fallback = e
			}
			continue
		}
		// A field that grew or shrank (wrapping text) keeps most of its area.
		if e.ClassName == class {
			if a := overlap(er, r); a > best {
				best, moved = a, e
			}
		}
	}
	if fallback != nil {
		return fallback.Text, nil
	}
	if moved != nil && best*2 >= min(area(r), area(rectOf(moved.Bounds))) {
		return moved.Text, nil
	}
	return "", fmt.Errorf("droidsim: element at %+v is gone", r)
}

func area(r uiautomator2.ElementRect) int { return r.Width * r.Height }

// overlap is the area two rects share.
func overlap(a, b uiautomator2.ElementRect) int {
	w := min(a.X+a.Width, b.X+b.Width) - max(a.X, b.X)
	h := min(a.Y+a.Height, b.Y+b.Height) - max(a.Y, b.Y)
	if w <= 0 || h <= 0 {
		return 0
	}
	return w * h
}

func (c *Client) rectFor(id string) (uiautomator2.ElementRect, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.elements[id]
	if !ok {
		return r, fmt.Errorf("droidsim: unknown element %q", id)
	}
	return r, nil
}

// SetImplicitWait is a no-op: finds answer from one dump.
func (c *Client) SetImplicitWait(time.Duration) error { return nil }

// ---------------------------------------------------------------------------
// Gestures

// Click taps at x, y.
func (c *Client) Click(x, y int) error {
	return c.cmd(fmt.Sprintf("input tap %d %d", x, y))
}

// DoubleClick taps twice at x, y.
func (c *Client) DoubleClick(x, y int) error {
	if err := c.Click(x, y); err != nil {
		return err
	}
	time.Sleep(40 * time.Millisecond)
	return c.Click(x, y)
}

// DoubleClickElement double-taps the element's centre.
func (c *Client) DoubleClickElement(id string) error {
	r, err := c.rectFor(id)
	if err != nil {
		return err
	}
	x, y := center(r)
	return c.DoubleClick(x, y)
}

// LongClick presses at x, y for durationMs (1 s when unset).
func (c *Client) LongClick(x, y, durationMs int) error {
	if durationMs <= 0 {
		durationMs = 1000
	}
	if err := c.cmd(fmt.Sprintf("input down %d %d", x, y)); err != nil {
		return err
	}
	time.Sleep(time.Duration(durationMs) * time.Millisecond)
	return c.cmd(fmt.Sprintf("input up %d %d", x, y))
}

// LongClickElement long-presses the element's centre.
func (c *Client) LongClickElement(id string, durationMs int) error {
	r, err := c.rectFor(id)
	if err != nil {
		return err
	}
	x, y := center(r)
	return c.LongClick(x, y, durationMs)
}

// fingerPath returns the start and end of a finger moving `dir` across
// percent of the area, centred in it.
func fingerPath(area uiautomator2.RectModel, dir string, percent float64) (x1, y1, x2, y2 int, err error) {
	if percent <= 0 || percent > 1 {
		percent = 0.5
	}
	cx, cy := area.Left+area.Width/2, area.Top+area.Height/2
	dx, dy := int(float64(area.Width)*percent/2), int(float64(area.Height)*percent/2)
	// Keep every point inside the area: a full-percent swipe would otherwise
	// end one pixel past it, on whatever lies beyond.
	cl := func(x, y int) (int, int) {
		return clampInt(x, area.Left, area.Left+area.Width-1), clampInt(y, area.Top, area.Top+area.Height-1)
	}
	var ax, ay, bx, by int
	switch strings.ToLower(dir) {
	case "up":
		ax, ay, bx, by = cx, cy+dy, cx, cy-dy
	case "down":
		ax, ay, bx, by = cx, cy-dy, cx, cy+dy
	case "left":
		ax, ay, bx, by = cx+dx, cy, cx-dx, cy
	case "right":
		ax, ay, bx, by = cx-dx, cy, cx+dx, cy
	default:
		return 0, 0, 0, 0, fmt.Errorf("droidsim: unknown direction %q", dir)
	}
	x1, y1 = cl(ax, ay)
	x2, y2 = cl(bx, by)
	return x1, y1, x2, y2, nil
}

// clampInt limits v to [lo, hi] (lo when the range is empty).
func clampInt(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	return min(max(v, lo), hi)
}

var opposite = map[string]string{"up": "down", "down": "up", "left": "right", "right": "left"}

// ScrollInArea scrolls the content in `direction` (Appium scroll semantics:
// "down" reveals what is below, so the finger moves up). speed is the
// gesture's duration in ms as the driver passes it.
func (c *Client) ScrollInArea(area uiautomator2.RectModel, direction string, percent float64, speed int) error {
	x1, y1, x2, y2, err := fingerPath(area, opposite[strings.ToLower(direction)], percent)
	if err != nil {
		return err
	}
	ms := speed
	if ms < 50 || ms > 5000 {
		ms = 300
	}
	return c.cmd(fmt.Sprintf("input swipe %d %d %d %d %d", x1, y1, x2, y2, ms))
}

// SwipeInArea moves the finger in `direction` across the area at speed
// pixels per second.
func (c *Client) SwipeInArea(area uiautomator2.RectModel, direction string, percent float64, speed int) error {
	x1, y1, x2, y2, err := fingerPath(area, direction, percent)
	if err != nil {
		return err
	}
	ms := 300
	if speed > 0 {
		dist := abs(x2-x1) + abs(y2-y1)
		ms = dist * 1000 / speed
		if ms < 100 {
			ms = 100
		}
		if ms > 3000 {
			ms = 3000
		}
	}
	return c.cmd(fmt.Sprintf("input swipe %d %d %d %d %d", x1, y1, x2, y2, ms))
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// DragAndDrop presses at from, holds, moves to `to` over moveMs and lifts.
func (c *Client) DragAndDrop(fromX, fromY, toX, toY, holdMs, moveMs int) error {
	if err := c.cmd(fmt.Sprintf("input down %d %d", fromX, fromY)); err != nil {
		return err
	}
	if holdMs > 0 {
		time.Sleep(time.Duration(holdMs) * time.Millisecond)
	}
	const steps = 10
	for i := 1; i <= steps; i++ {
		x := fromX + (toX-fromX)*i/steps
		y := fromY + (toY-fromY)*i/steps
		if err := c.cmd(fmt.Sprintf("input move %d %d", x, y)); err != nil {
			_ = c.cmd(fmt.Sprintf("input cancel %d %d", x, y))
			return err
		}
		if moveMs > 0 {
			time.Sleep(time.Duration(moveMs/steps) * time.Millisecond)
		}
	}
	return c.cmd(fmt.Sprintf("input up %d %d", toX, toY))
}

// ---------------------------------------------------------------------------
// Navigation and keys

// Back presses BACK.
func (c *Client) Back() error { return c.cmd("input key BACK") }

// HideKeyboard unfocuses the active Flutter field via the bridge when
// available; otherwise it is a no-op because droidsim shows no soft keyboard.
func (c *Client) HideKeyboard() error {
	b := c.activeBridge()
	if b == nil || !b.Available() {
		return nil
	}
	err := b.Unfocus()
	if err != nil {
		c.handleBridgeError(b, err)
	}
	c.Invalidate()
	logger.Debug("droidsim: HideKeyboard routed via flutter bridge /unfocus (err=%v)", err)
	return err
}

// DirectHideKeyboard implements uia2driver.DirectKeyboardHider so hideKeyboard
// invokes /unfocus on Flutter even when dumpsys window InputMethod reports false.
func (c *Client) DirectHideKeyboard() (bool, error) {
	b := c.activeBridge()
	if b == nil || !b.Available() {
		return false, nil
	}
	err := b.Unfocus()
	if err != nil {
		c.handleBridgeError(b, err)
	}
	c.Invalidate()
	logger.Debug("droidsim: hideKeyboard routed via flutter bridge /unfocus (err=%v)", err)
	return true, err
}

// PressKeyCode presses one Android key code.
func (c *Client) PressKeyCode(keyCode int) error {
	return c.cmd("input key " + strconv.Itoa(keyCode))
}

// typeText commits text via the Flutter bridge /input when available (falling
// back to the host IME over control.sock on 409 or unavailable).
func (c *Client) typeText(text string) error {
	if b := c.activeBridge(); b != nil && b.Available() {
		_, err := b.Input(text, false)
		if err == nil {
			logger.Debug("droidsim: inputText routed via flutter bridge /input (%d bytes)", len(text))
			c.Invalidate()
			return nil
		}
		c.handleBridgeError(b, err)
		if errors.Is(err, droidsim.ErrNoFocusedTextField) {
			logger.Debug("droidsim: flutter bridge /input returned 409 (no focused text field); falling back to control.sock")
		} else {
			logger.Debug("droidsim: flutter bridge /input failed (%v); falling back to control.sock", err)
		}
	} else {
		logger.Debug("droidsim: inputText routed via control.sock (flutter bridge unavailable)")
	}
	cx, cancel := ctx()
	defer cancel()
	err := c.sock.Text(cx, text)
	c.Invalidate()
	return err
}

// SendKeyActions types text into whatever has focus.
func (c *Client) SendKeyActions(text string) error { return c.typeText(text) }

// SendKeyActionsWithDelay types text one character at a time with a pause
// after each but the last.
func (c *Client) SendKeyActionsWithDelay(text string, perKeyDelayMs int) error {
	if perKeyDelayMs <= 0 {
		return c.typeText(text)
	}
	runes := []rune(text)
	for i, r := range runes {
		if err := c.typeText(string(r)); err != nil {
			return err
		}
		if i < len(runes)-1 {
			time.Sleep(time.Duration(perKeyDelayMs) * time.Millisecond)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Device state

// Screenshot returns a PNG of the display.
func (c *Client) Screenshot() ([]byte, error) {
	cx, cancel := ctx()
	defer cancel()
	return c.sock.Screenshot(cx)
}

// Source returns the UIAutomator-style page source of every window.
func (c *Client) Source() (string, error) {
	s, err := c.snapshotFor("source")
	if err != nil {
		return "", err
	}
	return s.xml, nil
}

// GetOrientation returns PORTRAIT or LANDSCAPE.
func (c *Client) GetOrientation() (string, error) {
	cx, cancel := ctx()
	defer cancel()
	d, err := c.sock.Display(cx)
	if err != nil {
		return "", err
	}
	if droidsim.RotationIndex(d.Rotation)%2 == 1 {
		return "LANDSCAPE", nil
	}
	return "PORTRAIT", nil
}

// SetOrientation rotates the display to PORTRAIT (0) or LANDSCAPE (90).
func (c *Client) SetOrientation(orientation string) error {
	deg := 0
	switch strings.ToUpper(orientation) {
	case "PORTRAIT":
	case "LANDSCAPE":
		deg = 90
	default:
		return fmt.Errorf("droidsim: unknown orientation %q", orientation)
	}
	cx, cancel := ctx()
	defer cancel()
	err := c.sock.Rotate(cx, deg)
	c.Invalidate()
	return err
}

// GetClipboard returns the text the flow last copied. droidsim has no
// clipboard service the host can read, so it lives in the runner.
func (c *Client) GetClipboard() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clipboard, nil
}

// SetClipboard stores text for pasteText.
func (c *Client) SetClipboard(text string) error {
	c.mu.Lock()
	c.clipboard = text
	c.mu.Unlock()
	return nil
}

// GetDeviceInfo reports the display size and density.
func (c *Client) GetDeviceInfo() (*uiautomator2.DeviceInfo, error) {
	cx, cancel := ctx()
	defer cancel()
	d, err := c.sock.Display(cx)
	if err != nil {
		return nil, err
	}
	info := &uiautomator2.DeviceInfo{
		Manufacturer:    "droidsim",
		Model:           "droidsim",
		Brand:           "droidsim",
		RealDisplaySize: fmt.Sprintf("%dx%d", d.Width, d.Height),
		DisplayDensity:  d.DensityDpi,
	}
	if c.shell != nil {
		if out, err := c.shell.Shell("getprop ro.build.version.sdk"); err == nil {
			info.APIVersion = strings.TrimSpace(out)
		}
	}
	return info, nil
}

// SetAppiumSettings is a no-op: there is no uiautomator2 server.
func (c *Client) SetAppiumSettings(map[string]interface{}) error { return nil }

// errUnsupported is the error for commands droidsim cannot run.
func errUnsupported(what string) error {
	return fmt.Errorf("%s is unsupported on droidsim (use an emulator: tag the flow emulator-only)", what)
}

// IsUnsupported reports whether err is a droidsim "unsupported" error.
func IsUnsupported(err error) bool {
	return err != nil && strings.Contains(err.Error(), "unsupported on droidsim")
}

var errNoApp = errors.New("droidsim: the app did not start")
