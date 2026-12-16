package droidsim_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	uia2 "github.com/devicelab-dev/maestro-runner/pkg/driver/uiautomator2"
	"github.com/devicelab-dev/maestro-runner/pkg/droidsim"
	"github.com/devicelab-dev/maestro-runner/pkg/flow"
)

func loadSemantics(t *testing.T, name string) *droidsim.SemanticsDump {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var sem droidsim.SemanticsDump
	if err := json.Unmarshal(raw, &sem); err != nil {
		t.Fatal(err)
	}
	return &sem
}

func countSubtree(nodes []*droidsim.Node) int {
	total := 0
	for _, n := range nodes {
		total++
		total += countSubtree(n.Children)
	}
	return total
}

func findNodeByVirtualID(nodes []*droidsim.Node, id int64) *droidsim.Node {
	for _, n := range nodes {
		if n.Virtual && n.VirtualID == id {
			return n
		}
		if f := findNodeByVirtualID(n.Children, id); f != nil {
			return f
		}
	}
	return nil
}

func TestFlutterBridgeHTTP(t *testing.T) {
	loginBytes, err := os.ReadFile(filepath.Join("testdata", "flutter_login_semantics.json"))
	if err != nil {
		t.Fatal(err)
	}

	var idleCalls atomic.Int32
	var conflictInput atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ping":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"pkg":"vn.softdreams.easypos.staging","pid":12345}`))
		case r.Method == http.MethodGet && r.URL.Path == "/semantics":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(loginBytes)
		case r.Method == http.MethodPost && r.URL.Path == "/input":
			if conflictInput.Load() {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte("no focused text field"))
				return
			}
			var req struct {
				Text    string `json:"text"`
				Replace bool   `json:"replace"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"text": req.Text})
		case r.Method == http.MethodPost && r.URL.Path == "/erase":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":""}`))
		case r.Method == http.MethodPost && r.URL.Path == "/unfocus":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/idle":
			w.Header().Set("Content-Type", "application/json")
			if idleCalls.Add(1) == 1 {
				_, _ = w.Write([]byte(`{"idle":false,"hasScheduledFrame":true,"transientCallbacks":2}`))
				return
			}
			_, _ = w.Write([]byte(`{"idle":true,"hasScheduledFrame":false,"transientCallbacks":0}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Disabled port is always unavailable.
	disabled := droidsim.NewFlutterBridge(0)
	if disabled.Ping() || disabled.Available() {
		t.Fatal("port 0 bridge should be unavailable")
	}
	if _, err := disabled.Semantics(); !errors.Is(err, droidsim.ErrBridgeUnavailable) || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("disabled Semantics err = %v", err)
	}

	b := droidsim.NewFlutterBridgeAt(srv.URL)
	// Before Ping(), cached Available is false and every method returns unavailable.
	if b.Available() {
		t.Fatal("Available() true before Ping()")
	}
	for name, err := range map[string]error{
		"Input":   func() error { _, e := b.Input("a", false); return e }(),
		"Erase":   func() error { _, e := b.Erase(1); return e }(),
		"Unfocus": b.Unfocus(),
		"Idle":    func() error { _, e := b.Idle(); return e }(),
	} {
		if !errors.Is(err, droidsim.ErrBridgeUnavailable) {
			t.Errorf("%s before Ping(): err = %v, want ErrBridgeUnavailable", name, err)
		}
	}

	if !b.Ping() || !b.Available() {
		t.Fatal("Ping() should succeed against httptest server")
	}

	sem, err := b.Semantics()
	if err != nil || len(sem.Roots) != 1 {
		t.Fatalf("Semantics() = %+v, err=%v", sem, err)
	}

	gotText, err := b.Input("Hiệp test", false)
	if err != nil || gotText != "Hiệp test" {
		t.Fatalf("Input = %q, %v", gotText, err)
	}
	conflictInput.Store(true)
	if _, err := b.Input("x", false); !errors.Is(err, droidsim.ErrNoFocusedTextField) {
		t.Fatalf("Input 409 = %v, want ErrNoFocusedTextField", err)
	}
	conflictInput.Store(false)

	if _, err := b.Erase(5); err != nil {
		t.Fatalf("Erase: %v", err)
	}
	if err := b.Unfocus(); err != nil {
		t.Fatalf("Unfocus: %v", err)
	}

	st1, err := b.Idle()
	if err != nil || st1.Idle || !st1.HasScheduledFrame || st1.TransientCallbacks != 2 {
		t.Fatalf("Idle #1 = %+v, err=%v", st1, err)
	}
	st2, err := b.Idle()
	if err != nil || !st2.Idle {
		t.Fatalf("Idle #2 = %+v, err=%v", st2, err)
	}

	// Server stops -> Ping marks bridge unavailable again.
	srv.Close()
	if b.Ping() || b.Available() {
		t.Fatal("expected bridge unavailable after server close")
	}
	if _, err := b.Idle(); !errors.Is(err, droidsim.ErrBridgeUnavailable) {
		t.Fatalf("Idle after close = %v, want ErrBridgeUnavailable", err)
	}
}

func TestGraftFlutterLogin(t *testing.T) {
	d := loadDump(t, "dump_flutter.json")
	sem := loadSemantics(t, "flutter_login_semantics.json")

	if !droidsim.GraftFlutter(d, sem) {
		t.Fatal("GraftFlutter returned false")
	}

	// Find FlutterView and FlutterSurfaceView in the grafted ViewDump.
	var fv, fsv *droidsim.Node
	var findViews func(n *droidsim.Node)
	findViews = func(n *droidsim.Node) {
		if n == nil {
			return
		}
		if strings.Contains(n.Class, "FlutterView") {
			fv = n
		}
		if strings.Contains(n.Class, "FlutterSurfaceView") {
			fsv = n
		}
		for _, c := range n.Children {
			findViews(c)
		}
	}
	findViews(d.Windows[0].Root)
	if fv == nil {
		t.Fatal("FlutterView not found in dump_flutter.json")
	}
	// FlutterSurfaceView is a child of FlutterView and must not get a duplicate copy.
	if fsv == nil || len(fsv.Children) != 0 {
		t.Fatalf("FlutterSurfaceView should have 0 grafted children, got %d", len(fsv.Children))
	}

	// Total grafted virtual nodes under FlutterView (excluding FlutterSurfaceView sibling).
	var flutterRoots []*droidsim.Node
	for _, c := range fv.Children {
		if c.Virtual {
			flutterRoots = append(flutterRoots, c)
		}
	}
	if got := countSubtree(flutterRoots); got != 24 {
		t.Fatalf("grafted node count = %d, want 24", got)
	}

	// Check EditText class + value/label + bounds mapping on username (11) & password (14).
	userNode := findNodeByVirtualID(flutterRoots, 11)
	if userNode == nil {
		t.Fatal("nodeId 11 not found")
	}
	if userNode.Class != "android.widget.EditText" {
		t.Errorf("nodeId 11 class = %q, want android.widget.EditText", userNode.Class)
	}
	if got := droidsim.Str(userNode.Text); got != "huy" {
		t.Errorf("nodeId 11 text = %q, want %q (from value)", got, "huy")
	}
	if got := droidsim.Str(userNode.Desc); got != "Tên đăng nhập" {
		t.Errorf("nodeId 11 desc = %q, want %q", got, "Tên đăng nhập")
	}
	if got := userNode.Bounds; len(got) != 4 || got[0] != 66 || got[1] != 795 || got[2] != 1014 || got[3] != 952 {
		t.Errorf("nodeId 11 bounds = %v, want [66 795 1014 952]", got)
	}

	passNode := findNodeByVirtualID(flutterRoots, 14)
	if passNode == nil || passNode.Class != "android.widget.EditText" {
		t.Fatalf("nodeId 14 = %+v", passNode)
	}
	if got := droidsim.Str(passNode.Text); got != "Nhập mật khẩu" {
		t.Errorf("nodeId 14 text = %q, want %q (fallback to label when value empty)", got, "Nhập mật khẩu")
	}

	// Trimmed leading space: " Đăng ký" -> "Đăng ký".
	regNode := findNodeByVirtualID(flutterRoots, 20)
	if regNode == nil || regNode.Class != "android.view.View" {
		t.Fatalf("nodeId 20 = %+v", regNode)
	}
	if got := droidsim.Str(regNode.Text); got != "Đăng ký" {
		t.Errorf("nodeId 20 text = %q, want %q", got, "Đăng ký")
	}

	// Verify UIAutomator XML output and Maestro selector matching.
	xmlBytes, err := droidsim.ToUIAutomatorXML(d)
	if err != nil {
		t.Fatal(err)
	}
	xmlStr := string(xmlBytes)
	if !strings.Contains(xmlStr, `text="Đăng nhập"`) {
		t.Errorf("XML missing text=\"Đăng nhập\":\n%s", xmlStr)
	}
	if !strings.Contains(xmlStr, `resource-id="account_login_btn_login_loginbtn"`) {
		t.Errorf("XML missing resource-id=\"account_login_btn_login_loginbtn\":\n%s", xmlStr)
	}

	elems, err := uia2.ParsePageSource(xmlStr)
	if err != nil {
		t.Fatal(err)
	}
	one(t, elems, flow.Selector{Text: "Đăng nhập"})
	one(t, elems, flow.Selector{Text: "Đăng ký"})
	one(t, elems, flow.Selector{ID: "account_login_btn_login_loginbtn"})
	one(t, elems, flow.Selector{ID: "account_login_inp_login_usernameacc"})
}

func TestGraftFlutterHomeAndBoundsFilter(t *testing.T) {
	d := loadDump(t, "dump_flutter.json")
	sem := loadSemantics(t, "flutter_home_semantics.json")
	if !droidsim.GraftFlutter(d, sem) {
		t.Fatal("GraftFlutter home returned false")
	}

	xmlBytes, err := droidsim.ToUIAutomatorXML(d)
	if err != nil {
		t.Fatal(err)
	}
	elems, err := uia2.ParsePageSource(string(xmlBytes))
	if err != nil {
		t.Fatal(err)
	}
	// Preserve newline inside label: "Xin chào, Demo QR Order\n👋"
	greeting := one(t, elems, flow.Selector{Text: "Xin chào, Demo QR Order\n👋"})
	if greeting.Text != "Xin chào, Demo QR Order\n👋" {
		t.Errorf("greeting text = %q", greeting.Text)
	}
	one(t, elems, flow.Selector{ID: "account_pagebuilder_tap_home_product_group"})

	// Empty / negative bounds must be filtered out; FlutterTextureView hosts too.
	texDump := &droidsim.ViewDump{
		Display: droidsim.Display{Width: 1080, Height: 2400},
		Windows: []droidsim.Window{{
			Name:  "pkg/Act",
			Title: "pkg/Act",
			Root:  &droidsim.Node{Class: "io.flutter.embedding.android.FlutterTextureView", Bounds: []int{0, 0, 1080, 2400}, Visibility: "VISIBLE"},
		}},
	}
	droidsim.GraftFlutter(texDump, &droidsim.SemanticsDump{
		Roots: []droidsim.SemanticsNode{{
			NodeID: 1,
			Bounds: []int{0, 0, 1080, 2400},
			Children: []droidsim.SemanticsNode{
				{NodeID: 2, Label: "Empty", Bounds: []int{0, 0, 0, 0}},
				{NodeID: 3, Label: "Inverted", Bounds: []int{100, 100, 50, 200}},
				{NodeID: 4, Label: "Negative", Bounds: []int{-20, -20, -5, -5}},
				{NodeID: 5, Label: "Valid", Bounds: []int{10, 20, 100, 80}},
			},
		}},
	})
	root := texDump.Windows[0].Root.Children[0]
	if len(root.Children) != 1 || droidsim.Str(root.Children[0].Text) != "Valid" {
		t.Fatalf("filtered children = %+v, want only [Valid]", root.Children)
	}
}

func TestParseBridgeLogLineAndPingExpect(t *testing.T) {
	logcat := strings.Join([]string{
		"04-16 12:00:00.100 1000 1000 I flutter : unrelated message",
		"04-16 12:00:00.200 1000 1000 I flutter : AUTOTEST_BRIDGE listening port=41001 pkg=vn.softdreams.other pid=111",
		"04-16 12:00:01.000 1000 1000 I flutter : AUTOTEST_BRIDGE listening port=41002 pkg=vn.softdreams.easypos.staging pid=222",
		"04-16 12:00:02.000 1000 1000 I flutter : AUTOTEST_BRIDGE listening port=41003 pkg=vn.softdreams.easypos.staging pid=333",
		"04-16 12:00:03.000 1000 1000 I flutter : AUTOTEST_BRIDGE error: bind() failed: -1 errno=98",
	}, "\n")

	port, pkg, pid, ok := droidsim.FindLatestBridgeEntry(logcat, "vn.softdreams.easypos.staging")
	if !ok || port != 41003 || pkg != "vn.softdreams.easypos.staging" || pid != 333 {
		t.Fatalf("FindLatestBridgeEntry = (%d, %q, %d, %v), want (41003, staging, 333, true)", port, pkg, pid, ok)
	}
	if _, _, _, ok := droidsim.FindLatestBridgeEntry(logcat, "com.missing.app"); ok {
		t.Fatal("expected ok=false for missing package")
	}

	var pingMode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch pingMode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"pkg":"vn.softdreams.easypos.staging","pid":333}`))
		case 1:
			_, _ = w.Write([]byte("ok")) // legacy plain-text /ping
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"pkg":"vn.softdreams.other","pid":333}`))
		case 3:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"pkg":"vn.softdreams.easypos.staging","pid":999}`))
		}
	}))
	defer srv.Close()

	b := droidsim.NewFlutterBridgeAt(srv.URL)
	if ok, reason := b.PingExpect("vn.softdreams.easypos.staging", 333); !ok {
		t.Fatalf("PingExpect match failed: %s", reason)
	}
	if gotPkg, gotPid := b.Identity(); gotPkg != "vn.softdreams.easypos.staging" || gotPid != 333 {
		t.Errorf("Identity = (%q, %d), want (staging, 333)", gotPkg, gotPid)
	}

	pingMode.Store(1)
	if ok, reason := b.PingExpect("vn.softdreams.easypos.staging", 333); ok || !strings.Contains(reason, "legacy") {
		t.Fatalf("legacy /ping = (%v, %q), want rejected with legacy reason", ok, reason)
	}

	pingMode.Store(2)
	if ok, reason := b.PingExpect("vn.softdreams.easypos.staging", 333); ok || !strings.Contains(reason, "pkg mismatch") {
		t.Fatalf("pkg mismatch = (%v, %q), want pkg mismatch", ok, reason)
	}

	pingMode.Store(3)
	if ok, reason := b.PingExpect("vn.softdreams.easypos.staging", 333); ok || !strings.Contains(reason, "pid mismatch") {
		t.Fatalf("pid mismatch = (%v, %q), want pid mismatch", ok, reason)
	}
}
