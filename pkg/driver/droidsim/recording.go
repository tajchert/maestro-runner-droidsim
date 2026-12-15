package droidsim

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	"github.com/devicelab-dev/maestro-runner/pkg/logger"
)

// --record / --video support (core.ScreenRecorder).
//
// droidsim has no screenrecord: its adbd cannot run it and the app draws into
// a host-side surface. The recorder captures the display host-side instead,
// polling the control socket's screenshot command. A frame is taken only when
// the app's frame counters moved since the last one, so a still screen costs
// two cheap counter reads per tick. On stop, ffmpeg turns the frames into an
// MP4 that keeps their real timing (variable frame rate), so the clip plays
// in real time however fast the screenshots came.

// DefaultRecordInterval is the shortest gap between two captured frames
// (MAESTRO_DROIDSIM_RECORD_INTERVAL_MS overrides it).
const DefaultRecordInterval = 100 * time.Millisecond

// recordIntervalEnv names the environment variable that overrides
// DefaultRecordInterval, in milliseconds.
const recordIntervalEnv = "MAESTRO_DROIDSIM_RECORD_INTERVAL_MS"

// recordIdleFactor keeps the recorder off the app for this many times as long
// as its last screenshot took. droidsim draws a screenshot by redrawing the
// app's windows (about 130 ms for a full-screen Compose app), so on a screen
// that never stops animating, back-to-back screenshots slowed the flow
// threefold; a factor of 3 holds the recorder to a quarter of the time.
const recordIdleFactor = 3

// errRecordingActive is returned by a second StartScreenRecording.
var errRecordingActive = errors.New("droidsim: a screen recording is already running")

// execCommand builds the ffmpeg command; tests replace it.
var execCommand = exec.CommandContext

// lookPath finds ffmpeg; tests replace it.
var lookPath = exec.LookPath

// recordedFrame is one captured screenshot and when it was taken.
type recordedFrame struct {
	path string
	at   time.Time
}

// recording is a capture in progress.
type recording struct {
	ffmpeg string
	dir    string
	cancel context.CancelFunc
	done   chan struct{}

	mu     sync.Mutex
	frames []recordedFrame
	err    error // last capture error, reported when no frame was taken
}

// StartScreenRecording implements core.ScreenRecorder: it starts capturing
// frames in the background until StopScreenRecording.
func (c *Client) StartScreenRecording() error {
	ffmpeg, err := lookPath("ffmpeg")
	if err != nil {
		return fmt.Errorf("droidsim screen recording needs ffmpeg on PATH: %w", err)
	}
	c.recMu.Lock()
	defer c.recMu.Unlock()
	if c.rec != nil {
		return errRecordingActive
	}
	dir, err := os.MkdirTemp("", "maestro-runner-droidsim-rec-")
	if err != nil {
		return fmt.Errorf("droidsim: recording directory: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	rec := &recording{ffmpeg: ffmpeg, dir: dir, cancel: cancel, done: make(chan struct{})}
	c.rec = rec
	go c.capture(ctx, rec, recordInterval())
	return nil
}

// StopScreenRecording implements core.ScreenRecorder: it stops the capture
// and writes the frames to hostPath as an MP4.
func (c *Client) StopScreenRecording(hostPath string) error {
	c.recMu.Lock()
	rec := c.rec
	c.rec = nil
	c.recMu.Unlock()
	if rec == nil {
		return errors.New("droidsim: no screen recording is running")
	}
	stoppedAt := time.Now()
	rec.cancel()
	<-rec.done
	defer os.RemoveAll(rec.dir)

	rec.mu.Lock()
	frames := append([]recordedFrame(nil), rec.frames...)
	captureErr := rec.err
	rec.mu.Unlock()
	if len(frames) == 0 {
		if captureErr != nil {
			return fmt.Errorf("droidsim: no frame captured: %w", captureErr)
		}
		return errors.New("droidsim: no frame captured")
	}
	list := filepath.Join(rec.dir, "frames.txt")
	if err := os.WriteFile(list, []byte(concatList(frames, stoppedAt)), 0o644); err != nil {
		return fmt.Errorf("droidsim: frame list: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := execCommand(ctx, rec.ffmpeg, encodeArgs(list, hostPath)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("droidsim: ffmpeg: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// capture takes a frame whenever the app drew since the last one, at most
// once per interval, until ctx ends.
func (c *Client) capture(ctx context.Context, rec *recording, interval time.Duration) {
	defer close(rec.done)
	lastCounters := ""
	for n := 0; ; {
		tick := time.Now()
		wait := interval
		counters, err := c.frameCounters(ctx)
		if err == nil && (n == 0 || counters != lastCounters) {
			shot := time.Now()
			if err = c.captureFrame(ctx, rec, n); err == nil {
				lastCounters = counters
				n++
			}
			wait = captureWait(interval, time.Since(shot))
		}
		if err != nil && ctx.Err() == nil {
			rec.mu.Lock()
			rec.err = err
			rec.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait - time.Since(tick)):
		}
	}
}

// captureWait is the gap between the start of one tick and the next after a
// screenshot that took shot: interval, or longer when the screenshot was slow
// enough that the recorder would otherwise take more than its share of the
// app's time (recordIdleFactor).
func captureWait(interval, shot time.Duration) time.Duration {
	if w := shot * (recordIdleFactor + 1); w > interval {
		return w
	}
	return interval
}

// captureFrame writes one screenshot as frame n.
func (c *Client) captureFrame(ctx context.Context, rec *recording, n int) error {
	at := time.Now()
	png, err := c.sock.Screenshot(ctx)
	if err != nil {
		return err
	}
	path := filepath.Join(rec.dir, fmt.Sprintf("%06d.png", n))
	if err := os.WriteFile(path, png, 0o644); err != nil {
		return err
	}
	rec.mu.Lock()
	rec.frames = append(rec.frames, recordedFrame{path: path, at: at})
	rec.mu.Unlock()
	return nil
}

// concatList is an ffmpeg concat-demuxer script that shows each frame until
// the next one was taken, and the last one until the recording stopped. The
// concat demuxer ignores the last entry's duration, so that frame is listed
// twice.
func concatList(frames []recordedFrame, stoppedAt time.Time) string {
	var b strings.Builder
	for i, f := range frames {
		end := stoppedAt
		if i+1 < len(frames) {
			end = frames[i+1].at
		}
		d := end.Sub(f.at).Seconds()
		if d < 0.001 {
			d = 0.001
		}
		fmt.Fprintf(&b, "file '%s'\nduration %.3f\n", escapeConcatPath(f.path), d)
	}
	fmt.Fprintf(&b, "file '%s'\n", escapeConcatPath(frames[len(frames)-1].path))
	return b.String()
}

// escapeConcatPath quotes a path for a single-quoted concat-script entry.
func escapeConcatPath(p string) string {
	return strings.ReplaceAll(p, "'", `'\''`)
}

// encodeArgs encodes the concat script to an H.264 MP4 at half the display
// size (even dimensions, as yuv420p requires), keeping each frame's timing.
func encodeArgs(list, out string) []string {
	return []string{
		"-y", "-loglevel", "error",
		"-f", "concat", "-safe", "0", "-i", list,
		"-vf", "scale=trunc(iw/4)*2:trunc(ih/4)*2,format=yuv420p",
		"-fps_mode", "vfr",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "28",
		"-movflags", "+faststart",
		out,
	}
}

// recordInterval is DefaultRecordInterval unless the environment sets a
// positive number of milliseconds.
func recordInterval() time.Duration {
	v := strings.TrimSpace(os.Getenv(recordIntervalEnv))
	if v == "" {
		return DefaultRecordInterval
	}
	ms, err := strconv.Atoi(v)
	if err != nil || ms <= 0 {
		logger.Warn("%s=%q is not a positive number of milliseconds; using %s", recordIntervalEnv, v, DefaultRecordInterval)
		return DefaultRecordInterval
	}
	return time.Duration(ms) * time.Millisecond
}

var _ core.ScreenRecorder = (*Client)(nil)
