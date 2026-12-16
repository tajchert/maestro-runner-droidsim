package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	"github.com/devicelab-dev/maestro-runner/pkg/device"
	dsdriver "github.com/devicelab-dev/maestro-runner/pkg/driver/droidsim"
	"github.com/devicelab-dev/maestro-runner/pkg/droidsim"
	"github.com/devicelab-dev/maestro-runner/pkg/logger"
)

// droidsimDriverName is the --driver value of the droidsim driver.
const droidsimDriverName = "droidsim"

// droidsimDrivers holds the drivers createDroidsimDriver made, so reports
// name the driver that ran rather than the --driver default.
var droidsimDrivers sync.Map // core.Driver -> struct{}

// resolveDriverNameFor is resolveDriverName that reports "droidsim" for a
// driver created on droidsim.
func resolveDriverNameFor(cfg *RunConfig, platform string, driver core.Driver) string {
	if driver != nil {
		if _, ok := droidsimDrivers.Load(driver); ok {
			return droidsimDriverName
		}
	}
	return resolveDriverName(cfg, platform)
}

// resolveDroidsimDriver settles the driver for a device. On droidsim the
// droidsim driver is the default and the only Android driver that works: the
// on-device servers (uiautomator2, devicelab) cannot run there, so asking for
// one fails fast instead of timing out on a server start. requested is the
// --driver value ("" when unset), def the platform default.
func resolveDroidsimDriver(requested, def string, isDroidsim bool) (string, error) {
	switch {
	case isDroidsim && (requested == "" || requested == droidsimDriverName):
		return droidsimDriverName, nil
	case isDroidsim:
		return "", fmt.Errorf("--driver %s cannot run on droidsim: it needs an on-device server droidsim does not host\n"+
			"Hint: leave --driver unset (or pass --driver droidsim) on droidsim, or run the flow on an emulator", requested)
	case requested == droidsimDriverName:
		return "", fmt.Errorf("--driver droidsim needs a droidsim device (getprop %s is not 1)", droidsim.PropKey)
	case requested == "":
		return def, nil
	}
	return requested, nil
}

// droidsimSocket returns the control-socket client for dev's instance.
func droidsimSocket(dev *device.AndroidDevice) *droidsim.Client {
	return droidsim.NewClient(droidsim.InstanceFor(dev, dev.Serial()))
}

// droidsimOwnerFile is the lock file that marks a droidsim instance as
// driven by a maestro-runner process.
func droidsimOwnerFile(instance string) string {
	return filepath.Join(droidsim.RunDir(), instance+".maestro-runner.lock")
}

// errInstanceLocked means another process holds the instance lock.
var errInstanceLocked = errors.New("droidsim instance locked by another process")

// droidsimClaims holds the open, flocked lock file per claimed instance for
// the life of the run, with how many claims of this process share it.
var (
	droidsimClaimsMu sync.Mutex
	droidsimClaims   = map[string]*droidsimClaim{}
)

type droidsimClaim struct {
	f    *os.File
	refs int
}

// claimDroidsimInstance marks dev's instance as ours, failing when another
// live maestro-runner drives it: two runners on one instance would
// interleave taps and dumps. The claim is an flock, so a dead runner's claim
// vanishes with it.
// The returned func releases the claim.
func claimDroidsimInstance(dev *device.AndroidDevice) (func(), error) {
	instance := droidsim.InstanceFor(dev, dev.Serial())
	if err := claimInstance(dev.Serial(), instance); err != nil {
		return nil, err
	}
	return func() { releaseDroidsimInstance(instance) }, nil
}

// claimInstance takes the instance lock, or adds a reference to the claim
// this process already holds; each claim needs its own release, and the lock
// goes only with the last one.
func claimInstance(serial, instance string) error {
	droidsimClaimsMu.Lock()
	defer droidsimClaimsMu.Unlock()
	if c, ok := droidsimClaims[instance]; ok {
		c.refs++
		return nil
	}
	path := droidsimOwnerFile(instance)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("droidsim: %w", err)
	}
	f, err := lockInstanceFile(path)
	if errors.Is(err, errInstanceLocked) {
		return fmt.Errorf("device %s (droidsim instance %s) is already in use\n"+
			"Another maestro-runner instance is using it.\n"+
			"Lock: %s\n"+
			"Hint: Wait for it to finish or use a different droidsim port", serial, instance, path)
	}
	if err != nil {
		return err
	}
	droidsimClaims[instance] = &droidsimClaim{f: f, refs: 1}
	return nil
}

// releaseDroidsimInstance drops one of our claims on instance, if any, and
// the lock with the last one.
func releaseDroidsimInstance(instance string) {
	droidsimClaimsMu.Lock()
	defer droidsimClaimsMu.Unlock()
	c, ok := droidsimClaims[instance]
	if !ok {
		return
	}
	if c.refs--; c.refs > 0 {
		return
	}
	delete(droidsimClaims, instance)
	if c.f != nil {
		_ = c.f.Close()
	}
}

// droidsimInstanceHeld reports whether another process holds instance's
// lock. It probes without waiting and lets go at once. An instance this
// process claimed is not held by another.
func droidsimInstanceHeld(instance string) bool {
	droidsimClaimsMu.Lock()
	_, ours := droidsimClaims[instance]
	droidsimClaimsMu.Unlock()
	if ours {
		return false
	}
	path := droidsimOwnerFile(instance)
	if _, err := os.Stat(path); err != nil {
		return false // never claimed
	}
	f, err := lockInstanceFile(path)
	if err != nil {
		return errors.Is(err, errInstanceLocked)
	}
	if f != nil {
		_ = f.Close()
	}
	return false
}

// stopDroidsimApp stops the app running on dev, if any, before an install:
// droidsim replaces the APK under a running app badly. appID "" stops
// whatever runs.
func stopDroidsimApp(dev *device.AndroidDevice, appID string) {
	sock := droidsimSocket(dev)
	if !sock.SocketExists() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var err error
	if appID != "" {
		err = sock.ForceStop(ctx, appID)
	} else {
		_, err = sock.Cmd(ctx, "quit")
	}
	if err == nil {
		err = sock.WaitGone(ctx, 20*time.Millisecond)
	}
	if err != nil {
		logger.Warn("droidsim: stopping the app before install: %v", err)
	}
}

// createDroidsimDriver creates the droidsim driver: the uiautomator2 Driver
// over the instance's control socket. No server is installed or started and
// no port is forwarded.
func createDroidsimDriver(cfg *RunConfig, dev *device.AndroidDevice, info device.DeviceInfo) (core.Driver, func(), error) {
	sock := droidsimSocket(dev)
	logger.Info("droidsim: instance %s, control socket %s", sock.Instance(), sock.SocketPath)

	var screenW, screenH int
	if out, err := dev.Shell("wm size"); err == nil {
		screenW, screenH = core.ParseWmSize(out)
	}
	if screenW == 0 || screenH == 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if d, err := sock.Display(ctx); err == nil {
			screenW, screenH = d.Width, d.Height
		}
		cancel()
	}
	if screenW == 0 || screenH == 0 {
		return nil, nil, fmt.Errorf("droidsim: could not read the display size of %s", dev.Serial())
	}

	appVersion, appBuild := "", ""
	if cfg.AppID != "" {
		appVersion, appBuild = dev.GetAppVersionAndBuild(cfg.AppID)
	}

	platformInfo := &core.PlatformInfo{
		Platform:     "android",
		DeviceID:     info.Serial,
		DeviceName:   fmt.Sprintf("droidsim %s", sock.Instance()),
		OSVersion:    info.SDK,
		IsSimulator:  true,
		ScreenWidth:  screenW,
		ScreenHeight: screenH,
		AppID:        cfg.AppID,
		AppVersion:   appVersion,
		AppBuild:     appBuild,
	}
	uiaDriver, client := dsdriver.New(sock, dev, platformInfo)
	client.SetFlutterBridgeConfig(cfg.FlutterBridgePort, cfg.AppID)
	client.SetSettleMode(cfg.SettleMode)
	driver := dsdriver.WithAppState(uiaDriver, client) // EXPERIMENTAL app state
	printSetupSuccess(fmt.Sprintf("droidsim driver ready (%s, %dx%d)", sock.Instance(), screenW, screenH))

	droidsimDrivers.Store(core.Driver(driver), struct{}{})
	cleanup := func() {
		driver.StopMockLocation()
		releaseDroidsimInstance(sock.Instance())
		droidsimDrivers.Delete(core.Driver(driver))
	}
	return driver, cleanup, nil
}
