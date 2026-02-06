package executor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// SecondOpinionStreams holds both stderr and stdout from second opinion command.
type SecondOpinionStreams struct {
	Stderr io.Reader
	Stdout io.Reader
}

// SecondOpinionRunner abstracts command execution for second opinion.
// Returns both stderr (streaming progress) and stdout (final response).
type SecondOpinionRunner interface {
	Run(ctx context.Context, name string, args ...string) (streams SecondOpinionStreams, wait func() error, err error)
}

// execSecondOpinionRunner is the default command runner using os/exec for second opinion.
// second opinion outputs streaming progress to stderr, final response to stdout.
type execSecondOpinionRunner struct{}

func (r *execSecondOpinionRunner) Run(ctx context.Context, name string, args ...string) (SecondOpinionStreams, func() error, error) {
	// check context before starting to avoid spawning a process that will be immediately killed
	if err := ctx.Err(); err != nil {
		return SecondOpinionStreams{}, nil, fmt.Errorf("context already canceled: %w", err)
	}

	// use exec.Command (not CommandContext) because we handle cancellation ourselves
	// to ensure the entire process group is killed, not just the direct child
	cmd := exec.Command(name, args...) //nolint:noctx // intentional: we handle context cancellation via process group kill

	// create new process group so we can kill all descendants on cleanup
	setupProcessGroup(cmd)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return SecondOpinionStreams{}, nil, fmt.Errorf("stderr pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return SecondOpinionStreams{}, nil, fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return SecondOpinionStreams{}, nil, fmt.Errorf("start command: %w", err)
	}

	// setup process group cleanup with graceful shutdown on context cancellation
	cleanup := newProcessGroupCleanup(cmd, ctx.Done())

	return SecondOpinionStreams{Stderr: stderr, Stdout: stdout}, cleanup.Wait, nil
}

// SecondOpinionExecutor runs second opinion CLI commands and filters output.
type SecondOpinionExecutor struct {
	Command              string              // command to execute, defaults to "second-opinion"
	Model                string              // model to use, defaults to gpt-5.2-codex
	ReasoningEffort      string              // reasoning effort level, defaults to "xhigh"
	TimeoutMs            int                 // stream idle timeout in ms, defaults to 3600000
	Sandbox              string              // sandbox mode, defaults to "read-only"
	ProjectDoc           string              // path to project documentation file
	OutputHandler        func(text string)   // called for each filtered output line in real-time
	Debug                bool                // enable debug output
	ErrorPatterns        []string            // patterns to detect in output (e.g., rate limit messages)
	runner               SecondOpinionRunner // for testing, nil uses default (codex path)
	cursorAgentCmdRunner CommandRunner       // for testing cursor-agent stream-json path, nil uses execMergedRunner
}

// secondOpinionFilterState tracks header separator count for filtering.
type secondOpinionFilterState struct {
	headerCount int             // tracks "--------" separators seen (show content between first two)
	seen        map[string]bool // track all shown lines for deduplication
}

// Run executes second opinion CLI with the given prompt and returns filtered output.
// cursor-agent: uses stream-json, process-level merge, parseCursorAgentStream.
// codex: stderr for progress, stdout for final response.
func (e *SecondOpinionExecutor) Run(ctx context.Context, prompt string) Result {
	cmd := e.Command
	if cmd == "" {
		cmd = "second-opinion"
	}

	var args []string
	if strings.Contains(strings.ToLower(cmd), "cursor-agent") {
		args = e.buildCursorAgentArgs(prompt)
	} else {
		args = e.buildCodexArgs(prompt)
	}

	if strings.Contains(strings.ToLower(cmd), "cursor-agent") {
		return e.runCursorAgentStreamJSON(ctx, cmd, args)
	}

	runner := e.runner
	if runner == nil {
		runner = &execSecondOpinionRunner{}
	}

	streams, wait, err := runner.Run(ctx, cmd, args...)
	if err != nil {
		return Result{Error: fmt.Errorf("start second opinion: %w", err)}
	}

	stderrDone := make(chan error, 1)
	go func() {
		stderrDone <- e.processStderr(ctx, streams.Stderr)
	}()

	stdoutContent, stdoutErr := e.readStdout(streams.Stdout)
	stderrErr := <-stderrDone
	waitErr := wait()

	var finalErr error
	switch {
	case stderrErr != nil && !errors.Is(stderrErr, context.Canceled):
		finalErr = stderrErr
	case stdoutErr != nil:
		finalErr = stdoutErr
	case waitErr != nil:
		if ctx.Err() != nil {
			finalErr = fmt.Errorf("context error: %w", ctx.Err())
		} else {
			finalErr = fmt.Errorf("second opinion exited with error: %w", waitErr)
		}
	}

	signal := detectSignal(stdoutContent)

	if pattern := checkErrorPatterns(stdoutContent, e.ErrorPatterns); pattern != "" {
		return Result{
			Output: stdoutContent,
			Signal: signal,
			Error:  &PatternMatchError{Pattern: pattern, HelpCmd: "second-opinion /status"},
		}
	}

	return Result{Output: stdoutContent, Signal: signal, Error: finalErr}
}

// runCursorAgentStreamJSON runs cursor-agent with stream-json (process-level merge).
func (e *SecondOpinionExecutor) runCursorAgentStreamJSON(ctx context.Context, cmd string, args []string) Result {
	runner := e.cursorAgentCmdRunner
	if runner == nil {
		runner = &execMergedRunner{}
	}

	stdout, wait, err := runner.Run(ctx, cmd, args...)
	if err != nil {
		return Result{Error: fmt.Errorf("start cursor-agent: %w", err)}
	}

	result := parseCursorAgentStream(stdout, e.OutputHandler)

	if waitErr := wait(); waitErr != nil {
		if ctx.Err() != nil {
			return Result{Output: result.Output, Signal: result.Signal, Error: ctx.Err()}
		}
		if result.Output == "" {
			return Result{Error: fmt.Errorf("cursor-agent exited with error: %w", waitErr)}
		}
	}

	if pattern := checkErrorPatterns(result.Output, e.ErrorPatterns); pattern != "" {
		return Result{
			Output: result.Output,
			Signal: result.Signal,
			Error:  &PatternMatchError{Pattern: pattern, HelpCmd: "cursor-agent --help"},
		}
	}

	return result
}

// buildCodexArgs builds arguments for codex command interface.
func (e *SecondOpinionExecutor) buildCodexArgs(prompt string) []string {
	model := e.Model
	if model == "" {
		model = "gpt-5.2-codex"
	}

	reasoningEffort := e.ReasoningEffort
	if reasoningEffort == "" {
		reasoningEffort = "xhigh"
	}

	timeoutMs := e.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 3600000
	}

	sandbox := e.Sandbox
	if sandbox == "" {
		sandbox = "read-only"
	}

	args := []string{
		"exec",
		"--sandbox", sandbox,
		"-c", fmt.Sprintf("model=%q", model),
		"-c", "model_reasoning_effort=" + reasoningEffort,
		"-c", fmt.Sprintf("stream_idle_timeout_ms=%d", timeoutMs),
	}

	if e.ProjectDoc != "" {
		args = append(args, "-c", fmt.Sprintf("project_doc=%q", e.ProjectDoc))
	}

	args = append(args, prompt)
	return args
}

// buildCursorAgentArgs builds arguments for cursor-agent command interface.
func (e *SecondOpinionExecutor) buildCursorAgentArgs(prompt string) []string {
	model := e.Model
	if model == "" {
		model = "gpt-5.2-codex"
	}

	// map sandbox modes: read-only/none -> enabled, full -> disabled
	sandbox := e.Sandbox
	if sandbox == "" {
		sandbox = "read-only"
	}
	var sandboxMode string
	switch sandbox {
	case "full":
		sandboxMode = "disabled"
	default: // read-only, none, or any other value defaults to enabled (safe default)
		sandboxMode = "enabled"
	}

	args := []string{
		"--print",
		"--output-format", "stream-json",
		"--mode", "plan",
		"--sandbox", sandboxMode,
		"--model", model,
	}

	args = append(args, prompt)
	return args
}

// processStderr reads stderr line-by-line, filters for progress display.
// shows header block (between first two "--------" separators) and bold summaries.
func (e *SecondOpinionExecutor) processStderr(ctx context.Context, r io.Reader) error {
	state := &secondOpinionFilterState{}
	scanner := bufio.NewScanner(r)
	// increase buffer size for large output lines
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, maxScannerBuffer)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("context done: %w", ctx.Err())
		default:
		}

		line := scanner.Text()
		if show, filtered := e.shouldDisplay(line, state); show {
			if e.OutputHandler != nil {
				e.OutputHandler(filtered + "\n")
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read stderr: %w", err)
	}
	return nil
}

// readStdout reads the entire stdout content as the final response.
func (e *SecondOpinionExecutor) readStdout(r io.Reader) (string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", fmt.Errorf("read stdout: %w", err)
	}
	return string(data), nil
}

// shouldDisplay implements a simple filter for second_opinion stderr output.
// shows: header block (between first two "--------" separators) and bold summaries.
// also deduplicates lines to avoid non-consecutive repeats.
func (e *SecondOpinionExecutor) shouldDisplay(line string, state *secondOpinionFilterState) (bool, string) {
	s := strings.TrimSpace(line)
	if s == "" {
		return false, ""
	}

	var show bool
	var filtered string
	var skipDedup bool // separators are not deduplicated

	switch {
	case strings.HasPrefix(s, "--------"):
		// track "--------" separators for header block
		state.headerCount++
		show = state.headerCount <= 2 // show first two separators
		filtered = line
		skipDedup = true // don't deduplicate separators
	case state.headerCount == 1:
		// show everything between first two separators (header block)
		show = true
		filtered = line
	case strings.HasPrefix(s, "**"):
		// show bold summaries after header (progress indication)
		show = true
		filtered = e.stripBold(s)
	}

	// check for duplicates before returning (except separators)
	if show && !skipDedup {
		if state.seen == nil {
			state.seen = make(map[string]bool)
		}
		if state.seen[filtered] {
			return false, "" // skip duplicate
		}
		state.seen[filtered] = true
	}

	return show, filtered
}

// stripBold removes markdown bold markers (**text**) from text.
func (e *SecondOpinionExecutor) stripBold(s string) string {
	// replace **text** with text
	result := s
	for {
		start := strings.Index(result, "**")
		if start == -1 {
			break
		}
		end := strings.Index(result[start+2:], "**")
		if end == -1 {
			break
		}
		// remove both markers
		result = result[:start] + result[start+2:start+2+end] + result[start+2+end+2:]
	}
	return result
}
