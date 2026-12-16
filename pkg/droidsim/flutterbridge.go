package droidsim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultFlutterBridgePort (-1) enables auto-discovery from logcat.
// Pass >0 for a fixed port or 0 to disable.
const DefaultFlutterBridgePort = -1

const (
	bridgeShortTimeout = 500 * time.Millisecond
	bridgeInputTimeout = 3 * time.Second
)

// ErrBridgeUnavailable is returned when the Flutter bridge is disabled or was
// not reachable at the last ping.
var ErrBridgeUnavailable = errors.New("flutter bridge: unavailable")

// ErrNoFocusedTextField is returned when /input or /erase receives HTTP 409
// because no Flutter text field currently holds focus.
var ErrNoFocusedTextField = errors.New("flutter bridge: no focused text field")

// FlutterBridge is an HTTP client for the in-app Flutter autotest bridge
// (127.0.0.1:<port>) that exposes the SemanticsNode tree, input/erase/unfocus
// endpoints and idle state when Dart VM Service is unavailable.
type FlutterBridge struct {
	port       int
	baseURL    string
	httpClient *http.Client
	available  atomic.Bool
	mu         sync.Mutex
	pkg        string
	pid        int
}

// PingResponse is the JSON payload returned by GET /ping.
type PingResponse struct {
	OK  bool   `json:"ok"`
	Pkg string `json:"pkg"`
	Pid int    `json:"pid"`
}

// SemanticsDump is the JSON payload returned by GET /semantics.
type SemanticsDump struct {
	Roots []SemanticsNode `json:"roots"`
}

// SemanticsNode mirrors one Flutter SemanticsNode serialized by the bridge.
type SemanticsNode struct {
	NodeID        int64           `json:"nodeId"`
	Identifier    string          `json:"identifier"`
	Label         string          `json:"label"`
	Value         string          `json:"value"`
	Hint          string          `json:"hint"`
	Bounds        []int           `json:"bounds"`
	Clickable     bool            `json:"clickable"`
	LongClickable bool            `json:"longClickable"`
	Scrollable    bool            `json:"scrollable"`
	TextField     bool            `json:"textField"`
	Password      bool            `json:"password"`
	Focused       bool            `json:"focused"`
	Enabled       bool            `json:"enabled"`
	Checkable     bool            `json:"checkable"`
	Checked       bool            `json:"checked"`
	Selected      bool            `json:"selected"`
	Children      []SemanticsNode `json:"children"`
}

// IdleStatus is the JSON payload returned by GET /idle.
type IdleStatus struct {
	Idle               bool `json:"idle"`
	HasScheduledFrame  bool `json:"hasScheduledFrame"`
	TransientCallbacks int  `json:"transientCallbacks"`
}

// NewFlutterBridge returns a bridge client targeting 127.0.0.1:port.
// A port <= 0 returns a disabled client whose Available() is always false.
func NewFlutterBridge(port int) *FlutterBridge {
	if port <= 0 {
		return &FlutterBridge{
			port:       0,
			httpClient: &http.Client{Timeout: bridgeInputTimeout},
		}
	}
	return &FlutterBridge{
		port:       port,
		baseURL:    fmt.Sprintf("http://127.0.0.1:%d", port),
		httpClient: &http.Client{Timeout: bridgeInputTimeout},
	}
}

// NewFlutterBridgeAt returns a bridge client targeting an explicit base URL (tests).
func NewFlutterBridgeAt(baseURL string) *FlutterBridge {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return &FlutterBridge{
		port:       -1,
		baseURL:    baseURL,
		httpClient: &http.Client{Timeout: bridgeInputTimeout},
	}
}

// Port returns the configured port (0 when disabled, -1 when created via NewFlutterBridgeAt).
func (b *FlutterBridge) Port() int {
	if b == nil {
		return 0
	}
	return b.port
}

// Identity returns the package name and process ID reported by the last /ping.
func (b *FlutterBridge) Identity() (pkg string, pid int) {
	if b == nil {
		return "", 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pkg, b.pid
}

// Available reports whether the bridge responded to the last Ping.
func (b *FlutterBridge) Available() bool {
	return b != nil && b.baseURL != "" && b.available.Load()
}

// SetAvailable updates the cached Available state.
func (b *FlutterBridge) SetAvailable(v bool) {
	if b == nil {
		return
	}
	b.available.Store(v)
}

// Ping checks GET /ping, updates the cached Available state, and reports the result.
func (b *FlutterBridge) Ping() bool {
	ok, _ := b.PingExpect("", 0)
	return ok
}

// PingExpect checks GET /ping against the JSON contract {"ok":true,"pkg":...,"pid":...}.
// When expectedPkg != "" or expectedPid > 0, both must match. Legacy plain-text
// "ok" replies are rejected so stale/unverified servers are never trusted.
func (b *FlutterBridge) PingExpect(expectedPkg string, expectedPid int) (bool, string) {
	if b == nil || b.baseURL == "" {
		return false, "bridge disabled"
	}
	ctx, cancel := context.WithTimeout(context.Background(), bridgeShortTimeout)
	defer cancel()
	body, status, err := b.do(ctx, http.MethodGet, "/ping", nil)
	if err != nil {
		b.available.Store(false)
		return false, fmt.Sprintf("ping error: %v", err)
	}
	if status != http.StatusOK {
		b.available.Store(false)
		return false, fmt.Sprintf("ping HTTP %d", status)
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || trimmed[0] != '{' {
		b.available.Store(false)
		return false, fmt.Sprintf("legacy or non-JSON /ping reply %q", trimmed)
	}
	var res PingResponse
	if err := json.Unmarshal([]byte(trimmed), &res); err != nil {
		b.available.Store(false)
		return false, fmt.Sprintf("invalid /ping JSON: %v", err)
	}
	if !res.OK {
		b.available.Store(false)
		return false, "ping ok=false"
	}
	if expectedPkg != "" && res.Pkg != expectedPkg {
		b.available.Store(false)
		return false, fmt.Sprintf("pkg mismatch: got %q want %q", res.Pkg, expectedPkg)
	}
	if expectedPid > 0 && res.Pid != expectedPid {
		b.available.Store(false)
		return false, fmt.Sprintf("pid mismatch: got %d want %d", res.Pid, expectedPid)
	}
	b.mu.Lock()
	b.pkg = res.Pkg
	b.pid = res.Pid
	b.mu.Unlock()
	b.available.Store(true)
	return true, ""
}

// IsBridgeTransportError reports whether err is a socket/connection/timeout
// error talking to the bridge (meaning the process likely restarted or died),
// rather than an expected HTTP response such as 409 Conflict.
func IsBridgeTransportError(err error) bool {
	if err == nil || errors.Is(err, ErrBridgeUnavailable) || errors.Is(err, ErrNoFocusedTextField) || errors.Is(err, context.Canceled) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	return !strings.Contains(err.Error(), ": HTTP ")
}

// ParseBridgeLogLine parses a flutter logcat line containing
// `AUTOTEST_BRIDGE listening port=<port> pkg=<packageName> pid=<pid>`.
func ParseBridgeLogLine(line string) (port int, pkg string, pid int, ok bool) {
	const marker = "AUTOTEST_BRIDGE listening "
	idx := strings.Index(line, marker)
	if idx < 0 {
		return 0, "", 0, false
	}
	rest := strings.TrimSpace(line[idx+len(marker):])
	for _, tok := range strings.Fields(rest) {
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			continue
		}
		switch k {
		case "port":
			port, _ = strconv.Atoi(v)
		case "pkg":
			pkg = v
		case "pid":
			pid, _ = strconv.Atoi(v)
		}
	}
	if port <= 0 || pkg == "" || pid <= 0 {
		return 0, "", 0, false
	}
	return port, pkg, pid, true
}

// FindLatestBridgeEntry scans logcat lines and returns the last
// AUTOTEST_BRIDGE listening entry matching appID (or any pkg when appID == "").
func FindLatestBridgeEntry(logcat, appID string) (port int, pkg string, pid int, ok bool) {
	return FindLatestBridgeEntryForPIDs(logcat, appID, nil)
}

// FindLatestBridgeEntryForPIDs scans logcat lines and returns the last
// AUTOTEST_BRIDGE listening entry matching appID and (when non-empty) allowedPIDs.
// Multiple droidsim instances share one host logcat buffer, so filtering by the
// instance's host PID avoids connecting to a sibling instance's bridge.
func FindLatestBridgeEntryForPIDs(logcat, appID string, allowedPIDs map[int]bool) (port int, pkg string, pid int, ok bool) {
	for _, line := range strings.Split(logcat, "\n") {
		p, lpkg, lpid, matched := ParseBridgeLogLine(line)
		if !matched {
			continue
		}
		if appID != "" && lpkg != appID {
			continue
		}
		if len(allowedPIDs) > 0 && !allowedPIDs[lpid] {
			continue
		}
		port, pkg, pid, ok = p, lpkg, lpid, true
	}
	return port, pkg, pid, ok
}

// Semantics fetches the live SemanticsNode tree from GET /semantics.
func (b *FlutterBridge) Semantics() (*SemanticsDump, error) {
	if !b.Available() {
		return nil, ErrBridgeUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), bridgeShortTimeout)
	defer cancel()
	body, status, err := b.do(ctx, http.MethodGet, "/semantics", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("flutter bridge /semantics: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var dump SemanticsDump
	if err := json.Unmarshal(body, &dump); err != nil {
		return nil, fmt.Errorf("flutter bridge /semantics: decode: %w", err)
	}
	return &dump, nil
}

// Input sends text to the currently focused Flutter text field via POST /input.
// Returns ErrNoFocusedTextField when the bridge answers HTTP 409.
func (b *FlutterBridge) Input(text string, replace bool) (string, error) {
	if !b.Available() {
		return "", ErrBridgeUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), bridgeInputTimeout)
	defer cancel()
	payload := struct {
		Text    string `json:"text"`
		Replace bool   `json:"replace"`
	}{Text: text, Replace: replace}
	body, status, err := b.do(ctx, http.MethodPost, "/input", payload)
	if err != nil {
		return "", err
	}
	if status == http.StatusConflict {
		return "", ErrNoFocusedTextField
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("flutter bridge /input: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var res struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return "", fmt.Errorf("flutter bridge /input: decode: %w", err)
	}
	return res.Text, nil
}

// Erase deletes count characters before the cursor via POST /erase (-1 clears all).
// Returns ErrNoFocusedTextField when the bridge answers HTTP 409.
func (b *FlutterBridge) Erase(count int) (string, error) {
	if !b.Available() {
		return "", ErrBridgeUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), bridgeInputTimeout)
	defer cancel()
	payload := struct {
		Count int `json:"count"`
	}{Count: count}
	body, status, err := b.do(ctx, http.MethodPost, "/erase", payload)
	if err != nil {
		return "", err
	}
	if status == http.StatusConflict {
		return "", ErrNoFocusedTextField
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("flutter bridge /erase: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var res struct {
		Text string `json:"text"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &res); err != nil {
			return "", fmt.Errorf("flutter bridge /erase: decode: %w", err)
		}
	}
	return res.Text, nil
}

// Unfocus removes focus from the currently focused Flutter node via POST /unfocus.
func (b *FlutterBridge) Unfocus() error {
	if !b.Available() {
		return ErrBridgeUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), bridgeShortTimeout)
	defer cancel()
	body, status, err := b.do(ctx, http.MethodPost, "/unfocus", struct{}{})
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return fmt.Errorf("flutter bridge /unfocus: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}

// Idle reads the Flutter scheduler idle status from GET /idle.
func (b *FlutterBridge) Idle() (IdleStatus, error) {
	return b.IdleContext(context.Background())
}

// IdleContext reads GET /idle bounded by ctx (and at most 500ms).
func (b *FlutterBridge) IdleContext(ctx context.Context) (IdleStatus, error) {
	if !b.Available() {
		return IdleStatus{}, ErrBridgeUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, bridgeShortTimeout)
	defer cancel()
	body, status, err := b.do(reqCtx, http.MethodGet, "/idle", nil)
	if err != nil {
		return IdleStatus{}, err
	}
	if status != http.StatusOK {
		return IdleStatus{}, fmt.Errorf("flutter bridge /idle: HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var st IdleStatus
	if err := json.Unmarshal(body, &st); err != nil {
		return IdleStatus{}, fmt.Errorf("flutter bridge /idle: decode: %w", err)
	}
	return st, nil
}

func (b *FlutterBridge) do(ctx context.Context, method, path string, payload interface{}) ([]byte, int, error) {
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, 0, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return out, resp.StatusCode, nil
}

// GraftFlutter attaches sem's root nodes as Children of the first Flutter host
// view (FlutterView, FlutterSurfaceView, or FlutterTextureView) in each window
// of d. Returns true if at least one Flutter host node was grafted.
func GraftFlutter(d *ViewDump, sem *SemanticsDump) bool {
	if d == nil || sem == nil || len(sem.Roots) == 0 {
		return false
	}
	var roots []*Node
	for _, sn := range sem.Roots {
		if n := convertSemanticsNode(sn); n != nil {
			roots = append(roots, n)
		}
	}
	if len(roots) == 0 {
		return false
	}
	grafted := false
	for i := range d.Windows {
		if d.Windows[i].Root == nil {
			continue
		}
		if graftNode(d.Windows[i].Root, roots) {
			grafted = true
		}
	}
	return grafted
}

func graftNode(n *Node, roots []*Node) bool {
	if n == nil {
		return false
	}
	if isFlutterHostClass(n.Class) {
		n.Children = append(n.Children, roots...)
		// Stop here so nested FlutterSurfaceView/FlutterTextureView inside a
		// FlutterView does not receive a duplicate copy of the tree.
		return true
	}
	grafted := false
	for _, c := range n.Children {
		if graftNode(c, roots) {
			grafted = true
		}
	}
	return grafted
}

func isFlutterHostClass(cls string) bool {
	return strings.Contains(cls, "FlutterView") ||
		strings.Contains(cls, "FlutterSurfaceView") ||
		strings.Contains(cls, "FlutterTextureView")
}

func convertSemanticsNode(sn SemanticsNode) *Node {
	if len(sn.Bounds) != 4 {
		return nil
	}
	l, t, r, b := sn.Bounds[0], sn.Bounds[1], sn.Bounds[2], sn.Bounds[3]
	if r <= l || b <= t || r <= 0 || b <= 0 {
		return nil
	}

	cls := "android.view.View"
	if sn.TextField {
		cls = "android.widget.EditText"
	}

	var resID *string
	if sn.Identifier != "" {
		id := sn.Identifier
		resID = &id
	}

	label := strings.TrimSpace(sn.Label)
	text := label
	if sn.TextField && sn.Value != "" {
		text = strings.TrimSpace(sn.Value)
	}

	var textPtr, descPtr, hintPtr *string
	if text != "" {
		textPtr = &text
	}
	if label != "" {
		descPtr = &label
	}
	if sn.Hint != "" {
		h := sn.Hint
		hintPtr = &h
	}

	shown := true
	enabled := sn.Enabled
	scrollable := sn.Scrollable
	selected := sn.Selected
	password := sn.Password

	node := &Node{
		Class:         cls,
		ResourceID:    resID,
		Bounds:        []int{l, t, r, b},
		Visibility:    "VISIBLE",
		Shown:         &shown,
		Virtual:       true,
		VirtualID:     sn.NodeID,
		Text:          textPtr,
		Desc:          descPtr,
		Hint:          hintPtr,
		Focused:       sn.Focused,
		Focusable:     sn.Focused || sn.TextField,
		Enabled:       &enabled,
		Clickable:     sn.Clickable,
		LongClickable: sn.LongClickable,
		Scrollable:    &scrollable,
		Selected:      &selected,
		Password:      &password,
	}
	if sn.Checkable || sn.Checked {
		checkable := true
		checked := sn.Checked
		node.Checkable = &checkable
		node.Checked = &checked
	}

	if len(sn.Children) > 0 {
		children := make([]*Node, 0, len(sn.Children))
		for _, c := range sn.Children {
			if cn := convertSemanticsNode(c); cn != nil {
				children = append(children, cn)
			}
		}
		node.Children = children
	}
	return node
}
