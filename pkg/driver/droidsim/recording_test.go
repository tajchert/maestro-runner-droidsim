package droidsim

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeFFmpeg replaces ffmpeg: it keeps the concat script it was given and
// writes a placeholder MP4 to the output path.
type fakeFFmpeg struct {
	mu   sync.Mutex
	list string
	out  string
}

func (f *fakeFFmpeg) install(t *testing.T) {
	t.Helper()
	oldLook, oldExec := lookPath, execCommand
	t.Cleanup(func() { lookPath, execCommand = oldLook, oldExec })
	lookPath = func(string) (string, error) { return "/fake/ffmpeg", nil }
	execCommand = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		f.mu.Lock()
		defer f.mu.Unlock()
		for i, a := range args {
			if a == "-i" && i+1 < len(args) {
				b, _ := os.ReadFile(args[i+1])
				f.list = string(b)
			}
		}
		f.out = args[len(args)-1]
		return exec.CommandContext(ctx, "touch", f.out)
	}
}

// frameCountersReply answers vsync and gpu with counters read from swaps.
func frameCountersReply(swaps func() string) func(string) string {
	return func(line string) string {
		switch line {
		case "vsync":
			return "delivered=1\n"
		case "gpu":
			return "swaps=" + swaps() + "\n"
		}
		return ""
	}
}

func TestScreenRecording_EncodesCapturedFrames(t *testing.T) {
	t.Setenv(recordIntervalEnv, "10")
	ff := &fakeFFmpeg{}
	ff.install(t)
	c, f, _ := newTestClient(t)
	var mu sync.Mutex
	swaps := 0
	f.reply = frameCountersReply(func() string {
		mu.Lock()
		defer mu.Unlock()
		swaps++
		return strings.Repeat("1", swaps%5+1)
	})

	if err := c.StartScreenRecording(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	out := filepath.Join(t.TempDir(), "recording.mp4")
	if err := c.StopScreenRecording(out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatalf("no MP4 written: %v", err)
	}
	files := strings.Count(ff.list, "file '")
	durations := strings.Count(ff.list, "duration ")
	if durations < 2 || files != durations+1 {
		t.Errorf("concat script: %d files, %d durations; want ≥2 durations and the last frame repeated:\n%s", files, durations, ff.list)
	}
}

func TestScreenRecording_StillScreenTakesOneFrame(t *testing.T) {
	t.Setenv(recordIntervalEnv, "5")
	ff := &fakeFFmpeg{}
	ff.install(t)
	c, f, _ := newTestClient(t)
	f.reply = frameCountersReply(func() string { return "7" })

	if err := c.StartScreenRecording(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if err := c.StopScreenRecording(filepath.Join(t.TempDir(), "recording.mp4")); err != nil {
		t.Fatal(err)
	}
	shots := 0
	for _, line := range f.sent() {
		if line == "screenshot" {
			shots++
		}
	}
	if shots != 1 {
		t.Errorf("took %d screenshots of a still screen, want 1", shots)
	}
}

func TestScreenRecording_NeedsFFmpeg(t *testing.T) {
	oldLook := lookPath
	t.Cleanup(func() { lookPath = oldLook })
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	c, _, _ := newTestClient(t)

	if err := c.StartScreenRecording(); err == nil || !strings.Contains(err.Error(), "ffmpeg") {
		t.Fatalf("want an ffmpeg error, got %v", err)
	}
	if c.rec != nil {
		t.Error("recording left running after a failed start")
	}
}

func TestScreenRecording_StartTwiceAndStopWithoutStart(t *testing.T) {
	ff := &fakeFFmpeg{}
	ff.install(t)
	c, f, _ := newTestClient(t)
	f.reply = frameCountersReply(func() string { return "1" })

	if err := c.StopScreenRecording(filepath.Join(t.TempDir(), "x.mp4")); err == nil {
		t.Error("stop without a recording: want an error")
	}
	if err := c.StartScreenRecording(); err != nil {
		t.Fatal(err)
	}
	if err := c.StartScreenRecording(); !errors.Is(err, errRecordingActive) {
		t.Errorf("second start: got %v, want errRecordingActive", err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := c.StopScreenRecording(filepath.Join(t.TempDir(), "x.mp4")); err != nil {
		t.Fatal(err)
	}
}

func TestScreenRecording_NoFrameWhenAppNotRunning(t *testing.T) {
	t.Setenv(recordIntervalEnv, "5")
	ff := &fakeFFmpeg{}
	ff.install(t)
	c, f, _ := newTestClient(t)
	_ = os.Remove(f.path)

	if err := c.StartScreenRecording(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := c.StopScreenRecording(filepath.Join(t.TempDir(), "x.mp4")); err == nil {
		t.Error("want an error when no frame could be captured")
	}
	if ff.out != "" {
		t.Error("ffmpeg ran without frames")
	}
}

func TestConcatList(t *testing.T) {
	t0 := time.Unix(100, 0)
	frames := []recordedFrame{
		{path: "/r/000000.png", at: t0},
		{path: "/r/it's.png", at: t0.Add(250 * time.Millisecond)},
	}
	got := concatList(frames, t0.Add(1250*time.Millisecond))
	want := "file '/r/000000.png'\nduration 0.250\n" +
		"file '/r/it'\\''s.png'\nduration 1.000\n" +
		"file '/r/it'\\''s.png'\n"
	if got != want {
		t.Errorf("concatList:\n%s\nwant:\n%s", got, want)
	}
}

func TestRecordInterval(t *testing.T) {
	for _, tt := range []struct {
		env  string
		want time.Duration
	}{
		{"", DefaultRecordInterval},
		{"250", 250 * time.Millisecond},
		{"0", DefaultRecordInterval},
		{"fast", DefaultRecordInterval},
	} {
		t.Setenv(recordIntervalEnv, tt.env)
		if got := recordInterval(); got != tt.want {
			t.Errorf("%s=%q: got %s, want %s", recordIntervalEnv, tt.env, got, tt.want)
		}
	}
}

func TestCaptureWait(t *testing.T) {
	for _, tt := range []struct {
		interval, shot, want time.Duration
	}{
		{100 * time.Millisecond, 10 * time.Millisecond, 100 * time.Millisecond},
		{100 * time.Millisecond, 130 * time.Millisecond, 520 * time.Millisecond},
		{time.Second, 130 * time.Millisecond, time.Second},
	} {
		if got := captureWait(tt.interval, tt.shot); got != tt.want {
			t.Errorf("captureWait(%s, %s) = %s, want %s", tt.interval, tt.shot, got, tt.want)
		}
	}
}
