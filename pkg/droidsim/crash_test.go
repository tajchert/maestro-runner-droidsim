package droidsim

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDetectCrash(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	// Old crash log before `since` should be ignored.
	oldLog := filepath.Join(dir, "adbd-com.example.app-20260101-000001.log")
	if err := os.WriteFile(oldLog, []byte("DROIDSIM-RUN crash signal=11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-5 * time.Minute)
	if err := os.Chtimes(oldLog, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if crashed, lp := DetectCrash(dir, "com.example.app", now, "Element not found"); crashed || lp != "" {
		t.Fatalf("unrelated failure got (%v, %q), want (false, empty)", crashed, lp)
	}

	// Socket missing alone triggers crash detection even without log file.
	if crashed, lp := DetectCrash(dir, "com.example.app", now, "Failed to scroll: droidsim: no app running (control socket missing)"); !crashed || lp != "" {
		t.Fatalf("socket missing got (%v, %q), want (true, empty)", crashed, lp)
	}

	// Recent crash log matching appID is detected and returns exact path.
	newLog := filepath.Join(dir, "adbd-com.example.app-20261216-122813.log")
	if err := os.WriteFile(newLog, []byte("some stderr\nDROIDSIM-RUN crash signal=11\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if crashed, lp := DetectCrash(dir, "com.example.app", now, "step timed out"); !crashed || lp != newLog {
		t.Fatalf("crash log detection got (%v, %q), want (true, %q)", crashed, lp, newLog)
	}

	// Crash log for another appID is ignored when appID is specified.
	if crashed, lp := DetectCrash(dir, "com.other.app", now, "step timed out"); crashed || lp != "" {
		t.Fatalf("other appID crash log got (%v, %q), want (false, empty)", crashed, lp)
	}
}
