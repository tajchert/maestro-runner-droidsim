package droidsim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	"github.com/devicelab-dev/maestro-runner/pkg/droidsim"
	"github.com/devicelab-dev/maestro-runner/pkg/flow"
	"github.com/devicelab-dev/maestro-runner/pkg/uiautomator2"
)

func loadFlutterFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "droidsim", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type mockBridgeServer struct {
	srv           *httptest.Server
	mu            sync.Mutex
	pingUp        atomic.Bool
	pingLegacy    atomic.Bool
	pkg           string
	pid           int
	loginOverride string
	idleSeq       []bool
	idleIdx       int
	onIdlePoll    func(idx int)
	conflictInput atomic.Bool
	conflictErase atomic.Bool
	requests      []string
	lastInput     string
	lastEraseCnt  int
	unfocusCalls  atomic.Int32
}

func (m *mockBridgeServer) port() int {
	u, err := url.Parse(m.srv.URL)
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(u.Port())
	return p
}

func newMockBridgeServer(t *testing.T) *mockBridgeServer {
	t.Helper()
	loginSem := loadFlutterFixture(t, "flutter_login_semantics.json")
	m := &mockBridgeServer{
		pkg: "vn.softdreams.easypos.staging",
		pid: 12345,
	}
	m.pingUp.Store(true)
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.requests = append(m.requests, r.Method+" "+r.URL.Path)
		m.mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ping":
			if !m.pingUp.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if m.pingLegacy.Load() {
				_, _ = w.Write([]byte("ok"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"ok":  true,
				"pkg": m.pkg,
				"pid": m.pid,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/semantics":
			w.Header().Set("Content-Type", "application/json")
			m.mu.Lock()
			ov := m.loginOverride
			m.mu.Unlock()
			if ov != "" {
				_, _ = w.Write([]byte(ov))
			} else {
				_, _ = w.Write(loginSem)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/input":
			if m.conflictInput.Load() {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte("no focused text field"))
				return
			}
			var req struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			m.lastInput = req.Text
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"text": req.Text})
		case r.Method == http.MethodPost && r.URL.Path == "/erase":
			if m.conflictErase.Load() {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte("no focused text field"))
				return
			}
			var req struct {
				Count int `json:"count"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			m.mu.Lock()
			m.lastEraseCnt = req.Count
			m.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":""}`))
		case r.Method == http.MethodPost && r.URL.Path == "/unfocus":
			m.unfocusCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/idle":
			m.mu.Lock()
			idle := true
			callIdx := m.idleIdx
			if len(m.idleSeq) > 0 {
				idx := callIdx
				if idx >= len(m.idleSeq) {
					idx = len(m.idleSeq) - 1
				}
				idle = m.idleSeq[idx]
				m.idleIdx++
			}
			cb := m.onIdlePoll
			m.mu.Unlock()
			if cb != nil {
				cb(callIdx)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"idle": idle, "hasScheduledFrame": !idle, "transientCallbacks": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func TestFlutterBridgeGraftedDumpAndRouting(t *testing.T) {
	c, f, raw := newTestClient(t)
	f.mu.Lock()
	f.dump = loadFlutterFixture(t, "dump_flutter.json")
	f.mu.Unlock()

	mb := newMockBridgeServer(t)
	c.SetFlutterBridge(droidsim.NewFlutterBridgeAt(mb.srv.URL))
	if !c.FlutterBridge().Available() {
		t.Fatal("expected bridge available after SetFlutterBridge")
	}

	// Grafted hierarchy should allow finding Flutter elements.
	if _, err := c.FindElement(uiautomator2.StrategyID, "account_login_btn_login_loginbtn"); err != nil {
		t.Fatalf("FindElement resourceId in grafted Flutter tree: %v", err)
	}
	if _, err := c.FindElement(uiautomator2.StrategyText, "Đăng ký"); err != nil {
		t.Fatalf("FindElement trimmed Flutter label: %v", err)
	}

	// inputText routes via POST /input when available.
	if err := c.SendKeyActions("Hiệp test"); err != nil {
		t.Fatalf("SendKeyActions: %v", err)
	}
	mb.mu.Lock()
	gotInput := mb.lastInput
	mb.mu.Unlock()
	if gotInput != "Hiệp test" {
		t.Errorf("bridge lastInput = %q, want %q", gotInput, "Hiệp test")
	}

	// On HTTP 409, inputText falls back to control.sock `input host-text`.
	mb.conflictInput.Store(true)
	if err := c.SendKeyActions("fallback-native"); err != nil {
		t.Fatalf("SendKeyActions 409 fallback: %v", err)
	}
	foundSockText := false
	for _, line := range f.sent() {
		if strings.HasPrefix(line, "input text ") {
			foundSockText = true
		}
	}
	if !foundSockText {
		t.Errorf("expected control.sock `input text` fallback on 409, got lines: %v", f.sent())
	}
	mb.conflictInput.Store(false)

	// eraseText via UIA2 driver routes POST /erase with Maestro count (50 default, or N).
	drv := uia2New(c, raw)
	res := drv.Execute(&flow.EraseTextStep{})
	if !res.Success {
		t.Fatalf("EraseTextStep default failed: %+v", res)
	}
	mb.mu.Lock()
	gotCnt := mb.lastEraseCnt
	mb.mu.Unlock()
	if gotCnt != 50 {
		t.Errorf("bridge erase count = %d, want 50", gotCnt)
	}
	res = drv.Execute(&flow.EraseTextStep{Characters: 4})
	if !res.Success {
		t.Fatalf("EraseTextStep(4) failed: %+v", res)
	}
	mb.mu.Lock()
	gotCnt = mb.lastEraseCnt
	mb.mu.Unlock()
	if gotCnt != 4 {
		t.Errorf("bridge erase count = %d, want 4", gotCnt)
	}

	// inputRandom routes through ActiveElement -> SendKeys -> POST /input when a node is focused.
	var loginSem droidsim.SemanticsDump
	if err := json.Unmarshal(loadFlutterFixture(t, "flutter_login_semantics.json"), &loginSem); err != nil {
		t.Fatal(err)
	}
	var markFocus func(nodes []droidsim.SemanticsNode) bool
	markFocus = func(nodes []droidsim.SemanticsNode) bool {
		for i := range nodes {
			if nodes[i].NodeID == 11 {
				nodes[i].Focused = true
				return true
			}
			if markFocus(nodes[i].Children) {
				return true
			}
		}
		return false
	}
	if !markFocus(loginSem.Roots) {
		t.Fatal("node 11 not found in fixture")
	}
	focusedBytes, _ := json.Marshal(&loginSem)
	mb.mu.Lock()
	mb.loginOverride = string(focusedBytes)
	mb.mu.Unlock()
	c.Invalidate()
	res = drv.Execute(&flow.InputRandomStep{DataType: "NUMBER", Length: 6})
	if !res.Success {
		t.Fatalf("InputRandomStep failed: %+v", res)
	}
	mb.mu.Lock()
	randInput := mb.lastInput
	mb.mu.Unlock()
	if len(randInput) != 6 {
		t.Errorf("inputRandom length = %d (%q), want 6", len(randInput), randInput)
	}

	// hideKeyboard routes POST /unfocus despite dumpsys InputMethod=false on droidsim.
	res = drv.Execute(&flow.HideKeyboardStep{})
	if !res.Success {
		t.Fatalf("HideKeyboardStep failed: %+v", res)
	}
	if mb.unfocusCalls.Load() != 1 {
		t.Errorf("unfocusCalls = %d, want 1", mb.unfocusCalls.Load())
	}

	// stopApp / clearState re-pings bridge (gone -> false), LaunchApp re-pings (back -> true).
	sh := NewShell(raw, c)
	mb.pingUp.Store(false)
	if _, err := sh.Shell("am force-stop vn.softdreams.easypos.staging"); err != nil {
		t.Fatalf("force-stop: %v", err)
	}
	if c.FlutterBridge().Available() {
		t.Error("expected bridge unavailable after stopApp")
	}

	// Restart fake control socket & launcher for LaunchApp test.
	f2, _, raw2 := newTestClient(t)
	_ = f2
	_ = raw2
}

func TestFlutterBridgeLifecycleLaunchPing(t *testing.T) {
	c, f, raw := newTestClient(t)
	f.mu.Lock()
	f.dump = loadFlutterFixture(t, "dump_flutter.json")
	f.mu.Unlock()
	const pkg = "vn.softdreams.easypos.staging"
	c.mu.Lock()
	c.launchers[pkg] = pkg + "/vn.softdreams.easypos.MainActivity"
	c.mu.Unlock()
	f.mu.Lock()
	f.reply = func(line string) string {
		switch line {
		case "vsync":
			return "delivered=1"
		case "gpu":
			return "swaps=1"
		}
		return ""
	}
	f.mu.Unlock()

	mb := newMockBridgeServer(t)
	mb.pingUp.Store(false) // Initially not running.
	c.SetFlutterBridge(droidsim.NewFlutterBridgeAt(mb.srv.URL))
	if c.FlutterBridge().Available() {
		t.Fatal("expected initially unavailable before app starts")
	}

	// Simulate app starting with Flutter bridge up.
	mb.pingUp.Store(true)
	if err := c.LaunchApp(pkg, nil); err != nil {
		t.Fatalf("LaunchApp: %v", err)
	}
	if !c.FlutterBridge().Available() {
		t.Fatal("expected bridge available after LaunchApp")
	}

	// Simulate pm clear / clearState: stop + re-ping -> unavailable.
	mb.pingUp.Store(false)
	sh := NewShell(raw, c)
	if _, err := sh.Shell("pm clear " + pkg); err != nil {
		t.Fatalf("pm clear: %v", err)
	}
	if c.FlutterBridge().Available() {
		t.Fatal("expected bridge unavailable after pm clear")
	}
}

func TestFlutterSettleIdleSequenceAndTimeout(t *testing.T) {
	c, f, raw := newTestClient(t)
	f.mu.Lock()
	f.dump = loadFlutterFixture(t, "dump_flutter.json")
	f.mu.Unlock()
	frameReplies(f, false)
	c.SetSettleMode(core.SettleFast)

	mb := newMockBridgeServer(t)
	// Two false polls, then true, true, ...
	mb.idleSeq = []bool{false, false, true}
	c.SetFlutterBridge(droidsim.NewFlutterBridgeAt(mb.srv.URL))

	drv := uia2New(c, raw)
	// Fast condition check waits past the two idle=false polls, then settles quickly after two consecutive idle=true.
	cond := flow.BaseStep{TimeoutMs: 2500, Optional: true, SettleCondition: true}
	start := time.Now()
	res := drv.Execute(&flow.AssertVisibleStep{BaseStep: cond, Selector: flow.Selector{Text: "MissingElement"}})
	took := time.Since(start)
	if res.Success {
		t.Fatalf("missing element should not succeed")
	}
	if took < 100*time.Millisecond || took > 1500*time.Millisecond {
		t.Errorf("took %s, expected settle after idle=false->false->true->true well before 2500ms", took)
	}

	// Infinite spinner (idle always false): WaitForAnimationToEnd must hit ceiling and pass without fail.
	mb.mu.Lock()
	mb.idleSeq = []bool{false}
	mb.idleIdx = 0
	mb.mu.Unlock()
	res = drv.Execute(&flow.WaitForAnimationToEndStep{BaseStep: flow.BaseStep{TimeoutMs: 180}})
	if !res.Success {
		t.Fatalf("WaitForAnimationToEnd should continue (not fail) when idle stays false: %+v", res)
	}
	if !strings.Contains(res.Message, "continuing") {
		t.Errorf("unexpected WaitForAnimationToEnd message: %q", res.Message)
	}
}

func TestFlutterBridgeAutoDiscoverAndRediscover(t *testing.T) {
	c, f, raw := newTestClient(t)
	f.mu.Lock()
	f.dump = loadFlutterFixture(t, "dump_flutter.json")
	f.mu.Unlock()
	const pkg = "vn.softdreams.easypos.staging"

	mb1 := newMockBridgeServer(t)
	mb1.pkg = pkg
	mb1.pid = 41001

	mbOther := newMockBridgeServer(t)
	mbOther.pkg = "vn.softdreams.other"
	mbOther.pid = 41999

	// Logcat contains an old line, then our app's line, then another app's line.
	// Auto-discover must pick the latest entry matching our pkg and verify /ping.
	raw.mu.Lock()
	raw.out["logcat -d -s flutter"] = strings.Join([]string{
		fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=1234 pkg=%s pid=1", pkg),
		fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mb1.port(), pkg, mb1.pid),
		fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mbOther.port(), mbOther.pkg, mbOther.pid),
	}, "\n")
	raw.mu.Unlock()

	c.SetFlutterBridgeConfig(-1, pkg)
	if c.FlutterBridge() == nil || !c.FlutterBridge().Available() || c.FlutterBridge().Port() != mb1.port() {
		t.Fatalf("discovered bridge = %+v, want port %d", c.FlutterBridge(), mb1.port())
	}

	// Legacy plain-text /ping or pid mismatch must be rejected.
	mb1.pingLegacy.Store(true)
	if c.DiscoverBridge(pkg, 0) {
		t.Fatal("expected legacy /ping to be rejected")
	}
	mb1.pingLegacy.Store(false)
	raw.mu.Lock()
	raw.out["logcat -d -s flutter"] = fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=99999", mb1.port(), pkg)
	raw.mu.Unlock()
	if c.DiscoverBridge(pkg, 0) {
		t.Fatal("expected pid mismatch to be rejected")
	}

	// Restore valid mb1, then close mb1 to simulate crash + transport error -> auto-rediscover mb2.
	raw.mu.Lock()
	raw.out["logcat -d -s flutter"] = fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mb1.port(), pkg, mb1.pid)
	raw.mu.Unlock()
	if !c.DiscoverBridge(pkg, 0) {
		t.Fatal("expected rediscovery of mb1")
	}

	mb2 := newMockBridgeServer(t)
	mb2.pkg = pkg
	mb2.pid = 42002

	// Kill mb1 so next bridge call hits transport error, invalidates bridge, and updates logcat to mb2.
	mb1.srv.Close()
	if err := c.SendKeyActions("dropped"); err == nil {
		// Falls back to control.sock on transport error, so SendKeyActions returns nil from fakeSim.
	}
	if b := c.FlutterBridge(); b != nil && b.Available() {
		t.Fatal("expected bridge marked unavailable and cleared after transport error")
	}

	raw.mu.Lock()
	raw.out["logcat -d -s flutter"] = fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mb2.port(), pkg, mb2.pid)
	raw.mu.Unlock()
	if err := c.SendKeyActions("recovered"); err != nil {
		t.Fatalf("SendKeyActions after transport error: %v", err)
	}
	if b := c.FlutterBridge(); b == nil || !b.Available() || b.Port() != mb2.port() {
		t.Fatalf("expected auto-rediscovery to mb2 (port=%d), got %+v", mb2.port(), b)
	}
	mb2.mu.Lock()
	gotRecovered := mb2.lastInput
	mb2.mu.Unlock()
	if gotRecovered != "recovered" {
		t.Errorf("mb2 received input %q, want %q", gotRecovered, "recovered")
	}
}

func TestStopAppWaitsOldProcessAndKillsZombie(t *testing.T) {
	c, f, raw := newTestClient(t)
	const pkg = "vn.softdreams.easypos.staging"

	mb := newMockBridgeServer(t)
	mb.pkg = pkg
	mb.pid = 54321
	raw.mu.Lock()
	raw.out["logcat -d -s flutter"] = fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mb.port(), pkg, mb.pid)
	raw.mu.Unlock()
	c.SetFlutterBridgeConfig(-1, pkg)

	f.mu.Lock()
	f.dump = []byte(`{"display":{"width":1080,"height":2400},"windows":[{"name":"` + pkg + `/MainActivity","title":"` + pkg + `/MainActivity"}]}`)
	f.mu.Unlock()

	var alive atomic.Bool
	alive.Store(true)
	var killed atomic.Int32
	c.mu.Lock()
	c.processGoneTimeout = 60 * time.Millisecond
	c.processGonePoll = 15 * time.Millisecond
	c.hostProcessAlive = func(pid int) bool { return pid == 54321 && alive.Load() }
	c.hostPortListening = func(int) bool { return false }
	c.hostProcessCommand = func(pid int) (string, error) {
		return "/opt/apksim/bin/apksim_engine --config " + c.instanceLauncherConf() + " -- --run=" + pkg, nil
	}
	c.hostProcessKill = func(pid int) error {
		killed.Store(int32(pid))
		alive.Store(false)
		return nil
	}
	c.mu.Unlock()

	sh := NewShell(raw, c)
	if _, err := sh.Shell("am force-stop " + pkg); err != nil {
		t.Fatalf("force-stop: %v", err)
	}
	if killed.Load() != 54321 {
		t.Errorf("hostProcessKill got pid %d, want 54321 (kill -9 on hung process)", killed.Load())
	}
}

func TestStopAppSkipsKill9WhenProcessCommandMismatches(t *testing.T) {
	const pkg = "vn.softdreams.easypos.staging"

	for _, tc := range []struct {
		name string
		cmd  string
		err  error
	}{
		{
			name: "unrelated host process reusing pid",
			cmd:  "/usr/bin/sleep 60",
		},
		{
			name: "apksim_engine belonging to another instance",
			cmd:  "/opt/apksim/bin/apksim_engine --config /Users/test/.apksim/run/droidsim-5586/launcher.conf -- --run=" + pkg,
		},
		{
			name: "ps lookup error",
			cmd:  "",
			err:  fmt.Errorf("exit status 1"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f, raw := newTestClient(t)
			mb := newMockBridgeServer(t)
			mb.pkg = pkg
			mb.pid = 54322
			raw.mu.Lock()
			raw.out["logcat -d -s flutter"] = fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mb.port(), pkg, mb.pid)
			raw.mu.Unlock()
			c.SetFlutterBridgeConfig(-1, pkg)

			f.mu.Lock()
			f.dump = []byte(`{"display":{"width":1080,"height":2400},"windows":[{"name":"` + pkg + `/MainActivity","title":"` + pkg + `/MainActivity"}]}`)
			f.mu.Unlock()

			var killed atomic.Bool
			c.mu.Lock()
			c.processGoneTimeout = 40 * time.Millisecond
			c.processGonePoll = 10 * time.Millisecond
			c.hostProcessAlive = func(pid int) bool { return pid == 54322 }
			c.hostPortListening = func(int) bool { return false }
			c.hostProcessCommand = func(pid int) (string, error) { return tc.cmd, tc.err }
			c.hostProcessKill = func(pid int) error {
				killed.Store(true)
				return nil
			}
			c.mu.Unlock()

			sh := NewShell(raw, c)
			if _, err := sh.Shell("am force-stop " + pkg); err != nil {
				t.Fatalf("force-stop: %v", err)
			}
			if killed.Load() {
				t.Fatalf("expected kill -9 to be skipped when command is %q (err=%v)", tc.cmd, tc.err)
			}
		})
	}
}

func TestWaitGestureIdleBeforeTapRefindsAndRespectsCeiling(t *testing.T) {
	c, f, raw := newTestClient(t)
	f.mu.Lock()
	f.dump = loadFlutterFixture(t, "dump_flutter.json")
	f.mu.Unlock()
	const pkg = "vn.softdreams.easypos.staging"

	movedJSON := `{"roots":[{"nodeId":1,"identifier":"","label":"","value":"","hint":"","bounds":[0,0,1080,2400],"clickable":false,"longClickable":false,"scrollable":false,"textField":false,"password":false,"focused":false,"enabled":true,"checkable":false,"checked":false,"selected":false,"children":[{"nodeId":18,"identifier":"account_login_btn_login_loginbtn","label":"Đăng nhập","value":"","hint":"","bounds":[100,1900,900,2000],"clickable":true,"longClickable":false,"scrollable":false,"textField":false,"password":false,"focused":false,"enabled":true,"checkable":false,"checked":false,"selected":false,"children":[]}]}]}`
	initialJSON := `{"roots":[{"nodeId":1,"identifier":"","label":"","value":"","hint":"","bounds":[0,0,1080,2400],"clickable":false,"longClickable":false,"scrollable":false,"textField":false,"password":false,"focused":false,"enabled":true,"checkable":false,"checked":false,"selected":false,"children":[{"nodeId":18,"identifier":"account_login_btn_login_loginbtn","label":"Đăng nhập","value":"","hint":"","bounds":[100,200,900,300],"clickable":true,"longClickable":false,"scrollable":false,"textField":false,"password":false,"focused":false,"enabled":true,"checkable":false,"checked":false,"selected":false,"children":[]}]}]}`

	mb := newMockBridgeServer(t)
	mb.pkg = pkg
	mb.pid = 7777
	mb.loginOverride = initialJSON
	// Pre-tap idle sequence: false, false, true, true -> after second false, move button to bottom.
	mb.idleSeq = []bool{false, false, true, true}
	mb.onIdlePoll = func(idx int) {
		if idx >= 1 {
			mb.mu.Lock()
			mb.loginOverride = movedJSON
			mb.mu.Unlock()
		}
	}
	c.SetFlutterBridge(droidsim.NewFlutterBridgeAt(mb.srv.URL))

	drv := uia2New(c, raw)
	res := drv.Execute(&flow.TapOnStep{Selector: flow.Selector{ID: "account_login_btn_login_loginbtn"}})
	if !res.Success {
		t.Fatalf("tapOn failed: %+v", res)
	}
	// Tap center must come from movedJSON [100,1900,900,2000] -> (500, 1950), not initial (500, 250).
	lines := f.sent()
	wantTap := "input tap 500 1950"
	foundTap := false
	for _, l := range lines {
		if l == wantTap {
			foundTap = true
		}
	}
	if !foundTap {
		t.Errorf("commands = %v, want %q (post-idle re-found bounds)", lines, wantTap)
	}

	// Idle staying false past ceiling must warn, hit ceiling, and STILL tap.
	c.mu.Lock()
	c.gestureIdleTimeout = 100 * time.Millisecond
	c.gestureIdlePoll = 20 * time.Millisecond
	c.mu.Unlock()
	mb.mu.Lock()
	mb.idleSeq = []bool{false}
	mb.idleIdx = 0
	mb.onIdlePoll = nil
	mb.mu.Unlock()
	res = drv.Execute(&flow.TapOnStep{Selector: flow.Selector{ID: "account_login_btn_login_loginbtn"}})
	if !res.Success {
		t.Fatalf("tapOn at idle ceiling failed: %+v", res)
	}
}

func TestFlutterBridgeSharedLogcatDisambiguatesByInstancePID(t *testing.T) {
	c, _, raw := newTestClient(t)
	const pkg = "vn.softdreams.easypos.staging"

	mbMine := newMockBridgeServer(t)
	mbMine.pkg = pkg
	mbMine.pid = 70001

	mbSibling := newMockBridgeServer(t)
	mbSibling.pkg = pkg
	mbSibling.pid = 70002

	// Shared logcat has our instance's line first and sibling's line last.
	raw.mu.Lock()
	raw.out["logcat -d -s flutter"] = strings.Join([]string{
		fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mbMine.port(), pkg, mbMine.pid),
		fmt.Sprintf("I/flutter: AUTOTEST_BRIDGE listening port=%d pkg=%s pid=%d", mbSibling.port(), pkg, mbSibling.pid),
	}, "\n")
	raw.mu.Unlock()

	c.mu.Lock()
	c.instancePIDs = func() map[int]bool { return map[int]bool{70001: true} }
	c.mu.Unlock()

	c.SetFlutterBridgeConfig(-1, pkg)
	if b := c.FlutterBridge(); b == nil || !b.Available() || b.Port() != mbMine.port() {
		t.Fatalf("discovered bridge = %+v, want own instance port %d (not sibling %d)", b, mbMine.port(), mbSibling.port())
	}
}
