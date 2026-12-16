// Package executor orchestrates flow execution, connecting drivers to reports.
package executor

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"github.com/devicelab-dev/maestro-runner/pkg/logger"

	"github.com/devicelab-dev/maestro-runner/pkg/core"
	"github.com/devicelab-dev/maestro-runner/pkg/flow"
	"github.com/devicelab-dev/maestro-runner/pkg/report"
)

// ArtifactMode determines when to capture screenshots/hierarchy.
type ArtifactMode int

const (
	// ArtifactOnFailure captures artifacts only when a step fails.
	ArtifactOnFailure ArtifactMode = iota
	// ArtifactAlways captures artifacts before and after every step.
	ArtifactAlways
	// ArtifactNever disables artifact capture.
	ArtifactNever
)

// RunnerConfig configures the test runner.
type RunnerConfig struct {
	OutputDir   string       // Report output directory
	Parallelism int          // Max concurrent flows (0 = sequential)
	StopOnFail  bool         // Stop all flows on first failure
	Retries     int          // Max retries per flow (0 = no retries)
	Artifacts   ArtifactMode // When to capture artifacts

	// UpdateScreenshots overwrites existing assertScreenshot baselines.
	// Missing baselines are always seeded on first run regardless of this flag.
	UpdateScreenshots bool

	// RecordMode decides what happens to a finished recording: "always" keeps
	// every one, "on-failure" keeps only the flows that failed. Empty behaves
	// as "always", so a caller that only sets Record keeps the old behaviour.
	RecordMode string
	// Record captures a screen recording of every flow into its assets
	// directory (--record). Best-effort: drivers that can't record are logged
	// and the run continues without video.
	Record bool

	// Device/App info for reports
	Device report.Device
	App    report.App
	CI     *report.CI

	// Runner metadata
	RunnerVersion string
	DriverName    string

	// Environment variables from CLI (-e KEY=VALUE)
	Env map[string]string

	// Driver settings
	WaitForIdleTimeout int // Global wait for idle timeout in ms
	TypingFrequency    int // Global WDA typing frequency in keys/sec (0 = WDA default)
	ConditionTimeout   int // Default timeout (ms) for when:/while: condition checks (0 = engine default)
	// FindTimeout is the default element lookup timeout (ms) for steps that
	// give no timeout of their own (--find-timeout). 0 keeps the driver's
	// default. A flow's commandTimeout overrides it.
	FindTimeout int
	Insecure    bool // Skip TLS verification for runScript http.* calls (--insecure)
	// DisableAnimations switches the device's system animations off for the
	// run and restores them at the end (--disable-animations, or Maestro's
	// workspace platform option). A flow's own disableAnimations overrides it.
	DisableAnimations bool
	// StepDelay pauses between top-level steps (ms). Flow config overrides it.
	// For pacing demos and apps whose animations outrun the assertions.
	StepDelay int

	// Pauser, when set, is asked what to do when a step fails the flow, with
	// the device left as the failure left it (--pause-on-failure, #246). Nil
	// (the default) never pauses. Sequential runs only: ParallelRunner
	// ignores it.
	Pauser FailurePauser

	// CheckInfraCrash, when set, classifies failed flow attempts caused by an
	// infrastructure crash (such as droidsim SIGSEGV) so they are retried once
	// automatically even when Retries == 0.
	CheckInfraCrash CrashCheckFunc

	// Device information (set by executor)
	DeviceInfo *report.Device

	// DeviceKind is DeviceKindDroidsim or DeviceKindEmulator when the run's
	// Android device was classified; empty runs every flow. Flows tagged for
	// the other kind (emulator-only, droidsim-only, EmulatorTags) are
	// reported skipped with the reason.
	DeviceKind string
	// EmulatorTags are extra flow tags that mean emulator-only
	// (--emulator-tags).
	EmulatorTags []string
	// OnFlowSkipped, when set, is told about a flow skipped because the
	// device may not run it.
	OnFlowSkipped func(name, file, reason string)

	// Live progress callbacks
	OnFlowStart       func(flowIdx, totalFlows int, name, file string)
	OnStepComplete    func(idx int, desc string, passed bool, durationMs int64, err string)
	OnNestedStep      func(depth int, desc string, passed bool, durationMs int64, err string)
	OnNestedFlowStart func(depth int, desc string)
	OnFlowEnd         func(name string, passed bool, durationMs int64, errMsg string)
}

// CrashCheckFunc inspects a failed flow attempt that started at startedAt and
// returns true plus a report reason (e.g. "infra retry: droidsim crash (<log>)")
// when the failure was caused by an infrastructure crash.
type CrashCheckFunc func(res FlowResult, detail report.FlowDetail, startedAt time.Time) (crashed bool, reason string)

// RunResult contains the outcome of a test run.
type RunResult struct {
	Status       report.Status
	TotalFlows   int
	PassedFlows  int
	FailedFlows  int
	SkippedFlows int
	Duration     int64 // Total duration in milliseconds
	FlowResults  []FlowResult
}

// FlowResult contains the outcome of a single flow execution.
type FlowResult struct {
	ID           string
	Name         string
	SourceFile   string // path to the source YAML file
	Status       report.Status
	Duration     int64
	Error        string
	StepsTotal   int
	StepsPassed  int
	StepsFailed  int
	StepsSkipped int
	// Attempts is how many times the flow ran (more than 1 with --retries).
	Attempts int
	// SessionID identifies the worker (Appium session) that ran this flow.
	// Empty for sequential single-device runs; set by ParallelRunner so cloud
	// providers can filter results to the worker that produced them.
	SessionID string
}

// Runner orchestrates flow execution.
type Runner struct {
	config RunnerConfig
	driver core.Driver
}

// New creates a new Runner.
func New(driver core.Driver, cfg RunnerConfig) *Runner {
	return &Runner{
		config: cfg,
		driver: driver,
	}
}

// Run executes all flows and generates reports.
func (r *Runner) Run(ctx context.Context, flows []flow.Flow) (*RunResult, error) {
	// Split suite files (suite: true) into their test case flows
	expandedFlows := expandSuites(flows)

	// Build report skeleton
	builderCfg := report.BuilderConfig{
		OutputDir:     r.config.OutputDir,
		Device:        r.config.Device,
		App:           r.config.App,
		CI:            r.config.CI,
		RunnerVersion: r.config.RunnerVersion,
		DriverName:    r.config.DriverName,
	}

	index, flowDetails, err := report.BuildSkeleton(expandedFlows, builderCfg)
	if err != nil {
		return nil, err
	}

	// Write initial skeleton to disk
	if err := report.WriteSkeleton(r.config.OutputDir, index, flowDetails); err != nil {
		return nil, err
	}

	// Create index writer for coordinated updates
	indexWriter := report.NewIndexWriter(r.config.OutputDir, index)
	defer indexWriter.Close()

	// Mark run as started
	indexWriter.Start()

	if r.config.DisableAnimations {
		setAnimationsDisabled(r.driver, true)
		defer setAnimationsDisabled(r.driver, false)
	}

	retries := newFlowRetries(r.config, flowDetails)

	// Execute flows
	startedAt := make([]time.Time, len(expandedFlows))
	results := r.executeFlows(ctx, expandedFlows, flowDetails, startedAt, indexWriter)
	if retries != nil {
		retries.run(ctx, results, startedAt, indexWriter, func(indexes []int) {
			for _, i := range indexes {
				startedAt[i] = time.Now()
				results[i] = r.executeFlow(ctx, expandedFlows[i], &flowDetails[i], indexWriter, i, len(expandedFlows))
			}
		})
	}

	// Mark run as complete
	cancelled := endRun(ctx, indexWriter)

	// Build result
	result := r.buildRunResult(results)
	if cancelled {
		failCancelledRun(result)
	}
	return result, nil
}

// endRun marks the run complete in the index, as cancelled when ctx was, and
// reports whether it was.
func endRun(ctx context.Context, indexWriter *report.IndexWriter) bool {
	if ctx.Err() != nil {
		indexWriter.EndCancelled()
		return true
	}
	indexWriter.End()
	return false
}

// failCancelledRun fails a cancelled run unless every flow passed. Flows the
// cancellation stopped stay skipped, and a run of skipped flows otherwise
// passes; one cancelled before its flows ran must not report "passed".
func failCancelledRun(result *RunResult) {
	if result.PassedFlows < result.TotalFlows {
		result.Status = report.StatusFailed
	}
}

// executeFlows runs flows either sequentially or in parallel.
func (r *Runner) executeFlows(ctx context.Context, flows []flow.Flow, flowDetails []report.FlowDetail, startedAt []time.Time, indexWriter *report.IndexWriter) []FlowResult {
	results := make([]FlowResult, len(flows))

	totalFlows := len(flows)
	gate := newSequenceGate()
	if r.config.Parallelism <= 0 {
		// Sequential execution
		for i := range flows {
			if ctx.Err() != nil {
				// Context cancelled, skip remaining
				results[i] = FlowResult{
					ID:     flowDetails[i].ID,
					Name:   flowDetails[i].Name,
					Status: report.StatusSkipped,
					Error:  report.RunCancelledError,
				}
				continue
			}
			if ok, why := FlowEligible(&flows[i], r.config.DeviceKind, r.config.EmulatorTags); !ok {
				results[i] = skipIneligible(&flows[i], &flowDetails[i], indexWriter, why)
				if r.config.OnFlowSkipped != nil {
					r.config.OnFlowSkipped(flowDetails[i].Name, flows[i].SourcePath, why)
				}
				continue
			}
			if skipped, ok := gate.skip(&flows[i], &flowDetails[i], indexWriter); ok {
				results[i] = skipped
				continue
			}
			startedAt[i] = time.Now()
			results[i] = r.executeFlow(ctx, flows[i], &flowDetails[i], indexWriter, i, totalFlows)
			gate.record(&flows[i], results[i])
		}
	} else {
		// Parallel execution with semaphore
		sem := make(chan struct{}, r.config.Parallelism)
		var wg sync.WaitGroup
		var mu sync.Mutex
		stopAll := false

		for i := range flows {
			// Check if we should stop
			mu.Lock()
			shouldStop := stopAll
			mu.Unlock()
			if shouldStop || ctx.Err() != nil {
				results[i] = FlowResult{
					ID:     flowDetails[i].ID,
					Name:   flowDetails[i].Name,
					Status: report.StatusSkipped,
					Error:  "run stopped",
				}
				continue
			}
			if ok, why := FlowEligible(&flows[i], r.config.DeviceKind, r.config.EmulatorTags); !ok {
				results[i] = skipIneligible(&flows[i], &flowDetails[i], indexWriter, why)
				if r.config.OnFlowSkipped != nil {
					r.config.OnFlowSkipped(flowDetails[i].Name, flows[i].SourcePath, why)
				}
				continue
			}

			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				sem <- struct{}{}        // Acquire
				defer func() { <-sem }() // Release

				startedAt[idx] = time.Now()
				result := r.executeFlow(ctx, flows[idx], &flowDetails[idx], indexWriter, idx, totalFlows)
				results[idx] = result

				// Check if we should stop all
				if r.config.StopOnFail && result.Status == report.StatusFailed {
					mu.Lock()
					stopAll = true
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
	}

	return results
}

// executeFlow runs a single flow.
//
// A panic anywhere below this point is contained to the flow that caused it.
// Without that, one bad step takes the process with it — and under --parallel
// that means every flow in flight dies mid-execution and every flow not yet
// scheduled never starts, turning a single flaky screen into a total run loss
// (#149). A crashed flow is reported as a failed flow, with the panic and its
// stack in the result, which is both more useful and more honest than an
// exit code and a wall of goroutine dump.
func (r *Runner) executeFlow(ctx context.Context, f flow.Flow, detail *report.FlowDetail, indexWriter *report.IndexWriter, flowIdx, totalFlows int) (result FlowResult) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		logger.Error("flow %q crashed the driver: %v\n%s", f.Config.Name, recovered, string(debug.Stack()))
		result = FlowResult{
			Name:       f.Config.Name,
			SourceFile: f.SourcePath,
			Status:     report.StatusFailed,
			Error:      fmt.Sprintf("driver panic: %v", recovered),
		}
	}()

	fr := &FlowRunner{
		ctx:         ctx,
		flow:        f,
		detail:      detail,
		driver:      r.driver,
		config:      r.config,
		indexWriter: indexWriter,
		flowIdx:     flowIdx,
		totalFlows:  totalFlows,
	}
	return fr.Run()
}

// buildRunResult aggregates flow results into a run result.
func (r *Runner) buildRunResult(flowResults []FlowResult) *RunResult {
	result := &RunResult{
		TotalFlows:  len(flowResults),
		FlowResults: flowResults,
	}

	for _, fr := range flowResults {
		result.Duration += fr.Duration
		switch fr.Status {
		case report.StatusPassed:
			result.PassedFlows++
		case report.StatusFailed:
			result.FailedFlows++
		case report.StatusSkipped:
			result.SkippedFlows++
		}
	}

	// Determine overall status
	if result.FailedFlows > 0 {
		result.Status = report.StatusFailed
	} else if result.PassedFlows == result.TotalFlows {
		result.Status = report.StatusPassed
	} else {
		result.Status = report.StatusPassed // All passed or skipped
	}

	return result
}

// expandSuites expands suite files into individual test case flows.
// A suite is a flow whose header says `suite: true` and that only contains runFlow steps of files
// (flow.IsSuite) - each runFlow becomes a separate flow. Other flows pass through unchanged: a flow made
// only of runFlow steps without the key is one flow, as in Maestro. Each case is logged, so a run that
// splits a file, or does not, says why.
func expandSuites(flows []flow.Flow) []flow.Flow {
	var expanded []flow.Flow

	for _, f := range flows {
		if !f.IsSuite() {
			switch problem := f.SuiteProblem(); {
			case f.Config.Suite:
				logger.Warn("%s has suite: true, but %s: running it as one flow", f.SourcePath, problem)
			case problem == "":
				logger.Info("%s is made only of runFlow steps: running it as one flow (suite: true in its header runs each as a flow of its own)", f.SourcePath)
			}
			expanded = append(expanded, f)
			continue
		}

		// Suite - expand each runFlow into a separate flow
		testCases := f.GetTestCases()
		logger.Info("%s has suite: true: running its %d runFlow files as separate flows", f.SourcePath, len(testCases))
		suiteDir := ""
		if f.SourcePath != "" {
			suiteDir = filepath.Dir(f.SourcePath)
		}

		for _, tc := range testCases {
			// Resolve the file path relative to suite location
			tcPath := tc.File
			if suiteDir != "" && !filepath.IsAbs(tcPath) {
				tcPath = filepath.Join(suiteDir, tcPath)
			}

			// Parse the test case flow
			tcFlow, err := flow.ParseFile(tcPath)
			if err != nil {
				// If we can't parse, create a placeholder that will fail
				expanded = append(expanded, flow.Flow{
					Sequence:   f.Sequence,
					SourcePath: tcPath,
					Config: flow.Config{
						Name: tc.File,
					},
					Steps: []flow.Step{},
				})
				continue
			}

			// A part runs as a flow of its own and is not split again.
			if tcFlow.Config.Suite {
				logger.Warn("%s has suite: true, but it is a part of the suite %s: running it as one flow (suite: true splits only a top-level flow file)", tcPath, f.SourcePath)
			}

			// Inherit appId/url from suite if not set in test case
			if tcFlow.Config.EffectiveAppID() == "" {
				if id := f.Config.EffectiveAppID(); id != "" {
					tcFlow.Config.AppID = id
				}
			}

			// Merge suite env with test case env (test case takes precedence)
			if len(f.Config.Env) > 0 {
				if tcFlow.Config.Env == nil {
					tcFlow.Config.Env = make(map[string]string)
				}
				for k, v := range f.Config.Env {
					if _, exists := tcFlow.Config.Env[k]; !exists {
						tcFlow.Config.Env[k] = v
					}
				}
			}

			// Merge runFlow-level env (highest precedence)
			if len(tc.Env) > 0 {
				if tcFlow.Config.Env == nil {
					tcFlow.Config.Env = make(map[string]string)
				}
				for k, v := range tc.Env {
					tcFlow.Config.Env[k] = v
				}
			}

			tcFlow.Sequence = f.Sequence
			expanded = append(expanded, *tcFlow)
		}
	}

	return expanded
}

// setAnimationsDisabled switches the device's animations when the driver can.
func setAnimationsDisabled(d core.Driver, disabled bool) {
	c, ok := core.Unwrap(d).(core.AnimationController)
	if !ok {
		if disabled {
			logger.Warn("disableAnimations: not supported by this driver; animations stay on")
		}
		return
	}
	if err := c.SetAnimationsDisabled(disabled); err != nil {
		logger.Warn("disableAnimations: %v", err)
	}
}
