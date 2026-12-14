// Package usetesting runs github.com/ldez/usetesting in nogo. nogo needs a
// package with an Analyzer variable, and upstream only has NewAnalyzer.
package usetesting

import (
	"github.com/ldez/usetesting"
	"golang.org/x/tools/go/analysis"
)

// Analyzer reports calls in tests that the testing package replaces, such
// as context.Background() where t.Context() should be used.
var Analyzer = makeAnalyzer()

// extraChecks are off by default upstream. Turn them on: tests here use
// t.Context(), t.Setenv() and t.TempDir().
var extraChecks = []string{"contextbackground", "contexttodo", "ossetenv", "ostempdir"}

func makeAnalyzer() *analysis.Analyzer {
	a := usetesting.NewAnalyzer()
	for _, name := range extraChecks {
		err := a.Flags.Set(name, "true")
		if err != nil {
			panic(err)
		}
	}

	return a
}
