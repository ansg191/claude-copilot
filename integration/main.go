// Command integration runs the integration tests: it starts a fresh stack
// from compose.yaml (GitLab, Postgres and the bot), runs the tests listed in
// tests/tests.go against it, and removes the stack. See README.md.
//
//	bazel run //integration -- [-run REGEXP] [-parallel N] [-keep]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ansg191/claude-copilot/integration/stack"
	"github.com/ansg191/claude-copilot/integration/tests"
)

// testTimeout is how long one test may take.
const testTimeout = 15 * time.Minute

func main() {
	load := flag.String("load", "", "the program that loads the bot's image into Docker (set by Bazel)")
	run := flag.String("run", "", "run only the tests whose names match this regexp")
	parallel := flag.Int("parallel", 4, "run up to this many tests at once")
	keep := flag.Bool("keep", false, "leave the stack running after the tests")

	flag.Parse()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	selected, err := selectTests(*run)
	if err != nil {
		exitWithError(err)
	}

	if *parallel < 1 {
		exitWithError(errors.New("-parallel must be at least 1"))
	}

	os.Exit(loadAndRunTests(*load, selected, *parallel, *keep))
}

// loadAndRunTests loads the bot's image and runs the selected tests. It
// returns the exit code, so that its defers run before os.Exit.
func loadAndRunTests(load string, selected []tests.Test, parallel int, keep bool) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := loadImage(ctx, load); err != nil {
		slog.Error("integration tests could not run", "err", err)
		return 1
	}

	// `bazel run` starts the program in its runfiles; work in the source tree.
	if dir := os.Getenv("BUILD_WORKSPACE_DIRECTORY"); dir != "" {
		if err := os.Chdir(dir); err != nil {
			slog.Error("integration tests could not run", "err", err)
			return 1
		}
	}

	failed := runTests(ctx, selected, parallel, keep)
	if failed > 0 {
		slog.Error("FAIL", "failed", failed, "tests", len(selected))
		return 1
	}

	slog.Info("PASS", "tests", len(selected))

	return 0
}

// exitWithError logs err and exits with status 1.
func exitWithError(err error) {
	slog.Error("integration tests could not run", "err", err)
	os.Exit(1)
}

// selectTests returns the tests whose names match the regexp pattern.
func selectTests(pattern string) ([]tests.Test, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("-run: %w", err)
	}

	var selected []tests.Test

	for _, t := range tests.All {
		if re.MatchString(t.Name) {
			selected = append(selected, t)
		}
	}

	return selected, nil
}

// loadImage runs the program at path, which loads the bot's image, built from
// this source tree, into Docker.
func loadImage(ctx context.Context, path string) error {
	if path == "" {
		return fmt.Errorf("no -load program; run with: bazel run //integration")
	}

	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	// The program finds its files in this program's runfiles.
	self, err := os.Executable()
	if err != nil {
		return err
	}

	slog.Info("loading the bot's image into Docker")

	cmd := exec.CommandContext(ctx, path)

	cmd.Env = append(os.Environ(), "RUNFILES_DIR="+self+".runfiles")

	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("load the bot's image: %w", err)
	}

	return nil
}

// runTests starts the stack, runs the tests on it, up to parallel at once,
// and removes the stack unless keep is set. It returns how many tests failed;
// a stack that does not start counts as every test failing. After a failure
// it prints the bot's logs first.
func runTests(ctx context.Context, selected []tests.Test, parallel int, keep bool) (numFailed int) {
	defer func() { cleanUpStack(numFailed, keep) }()

	// Jobs keep running after the test that started them passes, so the bot
	// gets twice as many workers as tests run at once.
	s, err := stack.Start(ctx, 2*parallel)
	if err != nil {
		slog.Error("start the stack", "err", err)
		return len(selected)
	}

	hasClaude := os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != ""

	var (
		failed atomic.Int64
		wg     sync.WaitGroup
	)

	slots := make(chan struct{}, parallel) // one per test running

	for _, t := range selected {
		if t.NeedsClaude && !hasClaude {
			slog.Warn("--- SKIP", "test", t.Name, "reason", "needs ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN")
			continue
		}

		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}

		if ctx.Err() != nil {
			slog.Warn("interrupted; skipping the remaining tests")
			break
		}

		wg.Go(func() {
			defer func() { <-slots }()

			if !runTest(ctx, t, s) {
				failed.Add(1)
			}
		})
	}

	wg.Wait()

	return int(failed.Load())
}

// cleanUpStack runs after the tests: it prints the bot's logs if any of the
// numFailed tests failed, then removes the stack unless keep is set.
func cleanUpStack(numFailed int, keep bool) {
	// These use context.Background so they still run after Ctrl-C, which
	// cancels the tests' ctx.
	if numFailed > 0 {
		if err := stack.PrintBotLogs(context.Background()); err != nil {
			slog.Error("print the bot's logs", "err", err)
		}
	}

	if keep {
		slog.Info("the stack is still running; remove it with docker compose down",
			"command", "docker compose --project-name "+stack.ComposeProject+" down --volumes")

		return
	}

	if err := stack.Stop(context.Background()); err != nil {
		slog.Error("remove the stack", "err", err)
	}
}

// runTest runs t, logs the result, and reports whether t passed.
func runTest(ctx context.Context, t tests.Test, s *stack.Stack) bool {
	slog.Info("=== RUN", "test", t.Name)

	start := time.Now()

	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	err := t.Run(ctx, s)
	if err == nil {
		err = s.CheckBotNotesForAdminToken(ctx)
	}

	took := time.Since(start).Round(time.Second)
	if err != nil {
		slog.Error("--- FAIL", "test", t.Name, "took", took, "err", err)
		return false
	}

	slog.Info("--- PASS", "test", t.Name, "took", took)

	return true
}
