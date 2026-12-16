package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/logger"
	"github.com/devicelab-dev/maestro-runner/pkg/report"
)

// flowRetries runs flows that failed again, up to Retries more times (or 1x
// automatic infra retry when CheckInfraCrash detects a droidsim crash), in
// the same run: the driver and the on-device agent stay up, and the report
// keeps every attempt.
type flowRetries struct {
	outputDir  string
	retries    int
	checkCrash CrashCheckFunc
	details    []report.FlowDetail
	pristine   [][]byte // each flow's detail before its first attempt
	attempts   []int
	normalUsed []int
	infraUsed  []bool
}

// newFlowRetries snapshots the flow details before they run; nil when neither
// --retries nor infra crash retry is enabled.
func newFlowRetries(cfg RunnerConfig, details []report.FlowDetail) *flowRetries {
	if cfg.Retries <= 0 && cfg.CheckInfraCrash == nil {
		return nil
	}
	fr := &flowRetries{
		outputDir:  cfg.OutputDir,
		retries:    cfg.Retries,
		checkCrash: cfg.CheckInfraCrash,
		details:    details,
		pristine:   make([][]byte, len(details)),
		attempts:   make([]int, len(details)),
		normalUsed: make([]int, len(details)),
		infraUsed:  make([]bool, len(details)),
	}
	for i := range details {
		data, err := json.Marshal(details[i])
		if err != nil {
			logger.Warn("retries: snapshot %s: %v", details[i].ID, err)
		}
		fr.pristine[i] = data
	}
	return fr
}

// run reruns the qualifying failed flows round by round. rerun runs the given
// flow indexes and writes their results into results.
func (fr *flowRetries) run(ctx context.Context, results []FlowResult, startedAt []time.Time, indexWriter *report.IndexWriter, rerun func(indexes []int)) {
	for i := range results {
		if results[i].Status != report.StatusSkipped {
			fr.attempts[i] = 1
		}
	}
	for round := 1; ctx.Err() == nil; round++ {
		failed := failedFlowIndexes(results)
		if len(failed) == 0 {
			break
		}
		var toRerun []int
		errMsgs := map[int]string{}
		infraReasons := map[int]string{}
		for _, i := range failed {
			if fr.checkCrash != nil && !fr.infraUsed[i] {
				var since time.Time
				if i < len(startedAt) {
					since = startedAt[i]
				}
				if crashed, reason := fr.checkCrash(results[i], fr.details[i], since); crashed {
					fr.infraUsed[i] = true
					if reason == "" {
						reason = "infra retry: droidsim crash"
					}
					errMsgs[i] = annotateInfraError(reason, results[i].Error)
					infraReasons[i] = reason
					toRerun = append(toRerun, i)
					continue
				}
			}
			if fr.normalUsed[i] < fr.retries {
				fr.normalUsed[i]++
				errMsgs[i] = results[i].Error
				toRerun = append(toRerun, i)
			}
		}
		if len(toRerun) == 0 {
			break
		}
		if len(infraReasons) == len(toRerun) {
			for _, i := range toRerun {
				fmt.Printf("\n  %s↻ %s — retrying %s once%s\n",
					color(colorCyan), infraReasons[i], fr.details[i].Name, color(colorReset))
				logger.Warn("%s for %s", infraReasons[i], fr.details[i].Name)
			}
		} else {
			fmt.Printf("\n  %s↻ Retrying %d failed flow(s) (round %d)%s\n",
				color(colorCyan), len(toRerun), round, color(colorReset))
			logger.Info("Retry round %d: %d failed flow(s)", round, len(toRerun))
			for i, reason := range infraReasons {
				logger.Warn("%s for %s", reason, fr.details[i].Name)
			}
		}
		for _, i := range toRerun {
			archived := fr.archive(i, fr.attempts[i])
			indexWriter.RecordAttempt(fr.details[i].ID, fr.attempts[i], results[i].Status, results[i].Duration, errMsgs[i], archived)
			fr.restore(i)
			fr.attempts[i]++
		}
		rerun(toRerun)
	}
	// The last attempt of a retried flow is the flow's own data file.
	for i := range results {
		if fr.attempts[i] > 1 {
			indexWriter.RecordAttempt(fr.details[i].ID, fr.attempts[i], results[i].Status, results[i].Duration, results[i].Error,
				filepath.Join("flows", fr.details[i].ID+".json"))
			results[i].Attempts = fr.attempts[i]
		} else if fr.retries > 0 {
			results[i].Attempts = fr.attempts[i]
		}
	}
}

func annotateInfraError(reason, origErr string) string {
	if origErr == "" {
		return reason
	}
	return reason + ": " + origErr
}

func failedFlowIndexes(results []FlowResult) []int {
	var failed []int
	for i := range results {
		if results[i].Status == report.StatusFailed {
			failed = append(failed, i)
		}
	}
	return failed
}

// archive keeps a finished attempt next to the flow's files, as
// flows/<id>.attempt-<n>.json and assets/<id>.attempt-<n>/, before the next
// attempt overwrites them. Returns the archived data file, relative to the
// output directory ("" when there was nothing to keep).
func (fr *flowRetries) archive(i, attempt int) string {
	id := fr.details[i].ID
	suffix := fmt.Sprintf(".attempt-%d", attempt)
	assets := filepath.Join(fr.outputDir, "assets", id)
	if _, err := os.Stat(assets); err == nil {
		if err := os.Rename(assets, assets+suffix); err != nil {
			logger.Warn("retries: keep assets of %s attempt %d: %v", id, attempt, err)
		}
	}
	dataFile := filepath.Join("flows", id+".json")
	data, err := os.ReadFile(filepath.Join(fr.outputDir, dataFile))
	if err != nil {
		return ""
	}
	// Artifact paths in the detail point into the renamed assets folder.
	from, to := filepath.ToSlash(filepath.Join("assets", id))+"/", filepath.ToSlash(filepath.Join("assets", id+suffix))+"/"
	data = []byte(strings.ReplaceAll(string(data), from, to))
	archived := filepath.Join("flows", id+suffix+".json")
	if err := os.WriteFile(filepath.Join(fr.outputDir, archived), data, 0o644); err != nil {
		logger.Warn("retries: keep detail of %s attempt %d: %v", id, attempt, err)
		return ""
	}
	return archived
}

// restore puts a flow's detail back as it was before its first attempt.
func (fr *flowRetries) restore(i int) {
	if fr.pristine[i] == nil {
		return
	}
	device := fr.details[i].Device
	var fresh report.FlowDetail
	if err := json.Unmarshal(fr.pristine[i], &fresh); err != nil {
		logger.Warn("retries: restore %s: %v", fr.details[i].ID, err)
		return
	}
	fresh.Device = device
	fr.details[i] = fresh
}
