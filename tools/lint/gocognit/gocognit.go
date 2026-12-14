// Package gocognit runs github.com/uudashr/gocognit in nogo. It reports
// functions whose cognitive complexity (how hard the code is to follow:
// branches, loops and nesting) is over a limit.
package gocognit

import (
	"github.com/uudashr/gocognit"
	"golang.org/x/tools/go/analysis"
)

// Analyzer is upstream's analyzer with the limit set.
var Analyzer = makeAnalyzer()

// over is the highest complexity allowed, SonarQube's default (cognitive
// complexity comes from SonarQube). Upstream's default is 0, which reports
// every function with a branch.
const over = "15"

func makeAnalyzer() *analysis.Analyzer {
	err := gocognit.Analyzer.Flags.Set("over", over)
	if err != nil {
		panic(err)
	}

	return gocognit.Analyzer
}
