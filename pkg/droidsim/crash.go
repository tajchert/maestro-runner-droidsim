package droidsim

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const crashSocketMissing = "no app running (control socket missing)"
const crashSignalMarker = "DROIDSIM-RUN crash signal"

// LogsDir returns the host directory where apksim writes per-launch app logs
// (~/.apksim/logs, or sibling logs/ of $APKSIM_RUN_DIR if overridden).
func LogsDir() string {
	if v := strings.TrimSpace(os.Getenv("APKSIM_LOG_DIR")); v != "" {
		return v
	}
	return filepath.Join(filepath.Dir(RunDir()), "logs")
}

// DetectCrash reports whether a failed flow likely failed because the droidsim
// app process crashed (either control.sock disappeared or an apksim log written
// since `since` contains "DROIDSIM-RUN crash signal"), and returns the matching
// log path if found.
func DetectCrash(logsDir, appID string, since time.Time, errMsg string) (crashed bool, logPath string) {
	socketMissing := strings.Contains(errMsg, crashSocketMissing)
	logPath = findCrashLog(logsDir, appID, since)
	return socketMissing || logPath != "", logPath
}

func findCrashLog(logsDir, appID string, since time.Time) string {
	if logsDir == "" {
		return ""
	}
	entries, err := os.ReadDir(logsDir)
	if err != nil {
		return ""
	}
	type candidate struct {
		path    string
		modTime time.Time
	}
	var cands []candidate
	cutoff := time.Time{}
	if !since.IsZero() {
		cutoff = since.Add(-2 * time.Second)
	}
	prefix := "adbd-"
	if appID != "" {
		prefix = "adbd-" + appID + "-"
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".log") || !strings.HasPrefix(name, prefix) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if !cutoff.IsZero() && info.ModTime().Before(cutoff) {
			continue
		}
		cands = append(cands, candidate{
			path:    filepath.Join(logsDir, name),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].modTime.After(cands[j].modTime)
	})
	for _, c := range cands {
		data, err := os.ReadFile(c.path)
		if err != nil {
			continue
		}
		if strings.Contains(string(data), crashSignalMarker) {
			return c.path
		}
	}
	return ""
}
