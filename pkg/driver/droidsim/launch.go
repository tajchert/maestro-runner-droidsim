package droidsim

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	"github.com/devicelab-dev/maestro-runner/pkg/droidsim"
)

// LaunchApp starts appID's launcher activity with `am start -W -n` and waits
// until its window is drawn, answering on the control socket and settled.
func (c *Client) LaunchApp(appID string, arguments map[string]interface{}) error {
	c.setAppID(appID)
	c.clearBridge()
	comp, err := c.Launcher(appID)
	if err != nil {
		return err
	}
	if err := c.startActivity(comp, arguments); err != nil {
		// The cached launcher may be stale (the app was updated outside the
		// runner): resolve it again and retry once if it changed.
		c.ForgetLauncher(appID)
		fresh, rerr := c.Launcher(appID)
		if rerr != nil || fresh == comp {
			return err
		}
		if err := c.startActivity(fresh, arguments); err != nil {
			return err
		}
	}
	c.Invalidate()
	d, err := c.waitForApp(appID, c.LaunchTimeout)
	if err != nil {
		return err
	}
	if isFlutterDump(d) {
		c.DiscoverBridge(appID, 2*time.Second)
	} else {
		c.mu.Lock()
		mode := c.bridgeMode
		c.mu.Unlock()
		if mode == -2 || mode > 0 {
			c.DiscoverBridge(appID, 0)
		}
	}
	c.awaitFirstFrame()
	return nil
}

func (c *Client) startActivity(comp string, arguments map[string]interface{}) error {
	cmd := "am start -W -n " + comp + intentExtras(arguments)
	out, err := c.shell.Shell(cmd)
	if err != nil {
		return fmt.Errorf("droidsim: %s: %w", cmd, err)
	}
	if strings.Contains(out, "Error") || strings.Contains(out, "Exception") {
		return fmt.Errorf("droidsim: %s: %s", cmd, strings.TrimSpace(out))
	}
	return nil
}

// WaitForApp waits until appID has a drawn window on the control socket.
func (c *Client) WaitForApp(appID string, timeout time.Duration) error {
	_, err := c.waitForApp(appID, timeout)
	return err
}

func (c *Client) waitForApp(appID string, timeout time.Duration) (*droidsim.ViewDump, error) {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		if c.sock.SocketExists() {
			cx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			d, err := c.dumpViews(cx)
			cancel()
			switch {
			case err != nil:
				last = err
			case d.WindowsDrawn() && hasAppWindow(d, appID):
				return d, nil
			default:
				last = fmt.Errorf("no drawn window of %s yet", appID)
			}
		} else {
			last = droidsim.ErrNotRunning
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: %s within %s: %v", errNoApp, appID, timeout, last)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func isFlutterDump(d *droidsim.ViewDump) bool {
	if d == nil {
		return false
	}
	var walk func(*droidsim.Node) bool
	walk = func(n *droidsim.Node) bool {
		if n == nil {
			return false
		}
		if strings.Contains(n.Class, "FlutterView") ||
			strings.Contains(n.Class, "FlutterSurfaceView") ||
			strings.Contains(n.Class, "FlutterTextureView") {
			return true
		}
		for _, ch := range n.Children {
			if walk(ch) {
				return true
			}
		}
		return false
	}
	for _, w := range d.Windows {
		if walk(w.Root) {
			return true
		}
	}
	return false
}

// hasAppWindow reports whether a window of appID is up: its title, or its
// name when it has no title ("pkg/Activity/ViewRootImpl@…"), starts with
// the package.
func hasAppWindow(d *droidsim.ViewDump, appID string) bool {
	for _, w := range d.Windows {
		t := w.Title
		if t == "" {
			t = w.Name
		}
		if t == appID || strings.HasPrefix(t, appID+"/") {
			return true
		}
	}
	return false
}

// intentExtras renders launch arguments as am extras, as the uiautomator2
// driver's shell launch does, in a stable order.
func intentExtras(arguments map[string]interface{}) string {
	keys := make([]string, 0, len(arguments))
	for k := range arguments {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		k := core.ShellQuote(key)
		switch v := arguments[key].(type) {
		case string:
			fmt.Fprintf(&b, " --es %s %s", k, core.ShellQuote(v))
		case int:
			fmt.Fprintf(&b, " --ei %s %d", k, v)
		case int64:
			fmt.Fprintf(&b, " --ei %s %d", k, v)
		case float64:
			if v == float64(int(v)) {
				fmt.Fprintf(&b, " --ei %s %d", k, int(v))
			} else {
				fmt.Fprintf(&b, " --ef %s %f", k, v)
			}
		case bool:
			fmt.Fprintf(&b, " --ez %s %t", k, v)
		default:
			fmt.Fprintf(&b, " --es %s %s", k, core.ShellQuote(fmt.Sprintf("%v", v)))
		}
	}
	return b.String()
}

// Launcher returns appID's launcher component ("pkg/cls"), cached per app.
// droidsim's package manager does not resolve launcher intents, so it is read
// from the installed APK's manifest on the host.
func (c *Client) Launcher(appID string) (string, error) {
	c.mu.Lock()
	comp, ok := c.launchers[appID]
	c.mu.Unlock()
	if ok {
		return comp, nil
	}
	out, err := c.shell.Shell("pm path " + appID)
	if err != nil {
		return "", fmt.Errorf("droidsim: pm path %s: %w", appID, err)
	}
	var lastErr error = fmt.Errorf("%s is not installed", appID)
	for _, line := range strings.Split(out, "\n") {
		p := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "package:"))
		if !strings.HasSuffix(p, ".apk") {
			continue
		}
		comp, err := droidsim.LauncherActivity(droidsim.HostPath(c.sock.Instance(), p))
		if err != nil {
			lastErr = err
			continue
		}
		c.mu.Lock()
		c.launchers[appID] = comp
		c.mu.Unlock()
		return comp, nil
	}
	return "", fmt.Errorf("droidsim: no launcher activity for %s: %w", appID, lastErr)
}

// ForgetLauncher drops a cached launcher, after the app is reinstalled.
func (c *Client) ForgetLauncher(appID string) {
	c.mu.Lock()
	delete(c.launchers, appID)
	c.mu.Unlock()
}
