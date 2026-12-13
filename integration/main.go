// Command integration runs the integration tests: it starts a fresh stack
// from compose.yaml (GitLab, Postgres and the bot), runs the tests listed in
// tests/tests.go against it, and removes the stack. See README.md.
//
//	bazel run //integration -- [-run REGEXP] [-parallel N] [-keep]
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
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
	log.SetFlags(0)

	selected, err := selectTests(*run)
	if err != nil {
		log.Fatal(err)
	}
	if *parallel < 1 {
		log.Fatal("-parallel must be at least 1")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := loadImage(ctx, *load); err != nil {
		log.Fatal(err)
	}
	// `bazel run` starts the program in its runfiles; work in the source tree.
	if dir := os.Getenv("BUILD_WORKSPACE_DIRECTORY"); dir != "" {
		if err := os.Chdir(dir); err != nil {
			log.Fatal(err)
		}
	}

	failed := runTests(ctx, selected, *parallel, *keep)
	if failed > 0 {
		log.Printf("FAIL: %d of %d tests failed", failed, len(selected))
		os.Exit(1)
	}
	log.Print("PASS")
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
	log.Print("Loading the bot's image into Docker...")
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
// a stack that does not start counts as every test failing.
func runTests(ctx context.Context, selected []tests.Test, parallel int, keep bool) int {
	defer func() {
		if keep {
			log.Printf("The stack is still running; remove it with: docker compose --project-name %s down --volumes", stack.ComposeProject)
			return
		}
		// Remove the stack even after Ctrl-C, which cancels ctx.
		if err := stack.Stop(context.Background()); err != nil {
			log.Print(err)
		}
	}()

	// Jobs keep running after the test that started them passes, so the bot
	// gets twice as many workers as tests run at once.
	s, err := stack.Start(ctx, 2*parallel)
	if err != nil {
		log.Print(err)
		return len(selected)
	}

	hasClaude := os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != ""
	var failed atomic.Int64
	var wg sync.WaitGroup
	slots := make(chan struct{}, parallel) // one per test running
	for _, t := range selected {
		if t.NeedsClaude && !hasClaude {
			log.Printf("--- SKIP %s: needs ANTHROPIC_API_KEY or CLAUDE_CODE_OAUTH_TOKEN", t.Name)
			continue
		}

		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			log.Print("Interrupted; skipping the remaining tests")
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

// runTest runs t, logs the result, and reports whether t passed.
func runTest(ctx context.Context, t tests.Test, s *stack.Stack) bool {
	log.Printf("=== RUN  %s", t.Name)
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	err := t.Run(ctx, s)
	if err == nil {
		err = s.CheckBotNotesForAdminToken(ctx)
	}

	took := time.Since(start).Round(time.Second)
	if err != nil {
		log.Printf("--- FAIL %s (%s): %v", t.Name, took, err)
		return false
	}
	log.Printf("--- PASS %s (%s)", t.Name, took)
	return true
}
