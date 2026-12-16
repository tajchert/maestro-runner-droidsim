package cli

import (
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	"github.com/urfave/cli/v2"
)

func TestResolveDroidsimDriver(t *testing.T) {
	cases := []struct {
		requested, def string
		droidsim       bool
		want           string
		wantErr        bool
	}{
		{"", "devicelab", true, "droidsim", false},
		{"droidsim", "droidsim", true, "droidsim", false},
		{"devicelab", "devicelab", true, "", true},
		{"uiautomator2", "uiautomator2", true, "", true},
		{"", "devicelab", false, "devicelab", false},
		{"uiautomator2", "uiautomator2", false, "uiautomator2", false},
		{"droidsim", "droidsim", false, "", true},
	}
	for _, c := range cases {
		got, err := resolveDroidsimDriver(c.requested, c.def, c.droidsim)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("resolveDroidsimDriver(%q, %q, %v) = %q, %v", c.requested, c.def, c.droidsim, got, err)
		}
	}
}

func TestClaimDroidsimInstance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("droidsim does not run on Windows; the instance lock is a no-op there")
	}
	t.Setenv("APKSIM_RUN_DIR", t.TempDir())
	if err := claimInstance("127.0.0.1:5586", "inst"); err != nil {
		t.Fatal(err)
	}
	if err := claimInstance("127.0.0.1:5586", "inst"); err != nil {
		t.Errorf("re-claim by the same process: %v", err)
	}
	// The first release leaves the second claim's lock in place.
	releaseDroidsimInstance("inst")
	if _, err := lockInstanceFile(droidsimOwnerFile("inst")); !errors.Is(err, errInstanceLocked) {
		t.Errorf("lock after one of two releases: %v, want held", err)
	}
	if droidsimInstanceHeld("inst") {
		t.Error("own claim reported as held by another process")
	}
	releaseDroidsimInstance("inst")
	releaseDroidsimInstance("inst") // extra release is a no-op

	// Another holder of the flock (a separate open file description, as
	// another process would have) blocks the claim until it lets go.
	other, err := lockInstanceFile(droidsimOwnerFile("inst"))
	if err != nil {
		t.Fatal(err)
	}
	if err := claimInstance("127.0.0.1:5586", "inst"); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Errorf("claim of a held instance: %v", err)
	}
	if !droidsimInstanceHeld("inst") {
		t.Error("instance held by another holder reported free")
	}
	_ = other.Close() // as when the other runner exits or dies
	if droidsimInstanceHeld("inst") {
		t.Error("released instance reported held")
	}
	if droidsimInstanceHeld("never-claimed") {
		t.Error("never-claimed instance reported held")
	}
	if err := claimInstance("127.0.0.1:5586", "inst"); err != nil {
		t.Errorf("claim after the holder went away: %v", err)
	}
	releaseDroidsimInstance("inst")
}

func TestDeviceSettleMode(t *testing.T) {
	cases := map[string]core.SettleMode{
		"":        core.SettleAuto,
		"fast":    core.SettleFast,
		"Maestro": core.SettleMaestro,
		"bogus":   core.SettleAuto,
	}
	for in, want := range cases {
		if got := deviceSettleMode(in); got != want {
			t.Errorf("deviceSettleMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFlutterBridgePortFlag(t *testing.T) {
	check := func(args []string, want int) {
		t.Helper()
		var got int
		app := &cli.App{
			Flags: GlobalFlags,
			Commands: []*cli.Command{{
				Name:  "hierarchy",
				Flags: hierarchyCommand.Flags,
				Action: func(c *cli.Context) error {
					cfg, err := buildDeviceRunConfig(c)
					got = cfg.FlutterBridgePort
					return err
				},
			}},
		}
		if err := app.Run(args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if got != want {
			t.Errorf("%v -> FlutterBridgePort = %d, want %d", args, got, want)
		}
	}
	check([]string{"maestro-runner", "hierarchy"}, -1)
	check([]string{"maestro-runner", "--flutter-bridge-port", "47111", "hierarchy"}, 47111)
	check([]string{"maestro-runner", "--flutter-bridge-port", "0", "hierarchy"}, 0)
}
