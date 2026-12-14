// Package modernize runs the golang.org/x/tools modernize analyzers in nogo.
//
// Upstream has no single Analyzer, only a Suite of them. nogo takes one
// Analyzer per package and reports only the findings of the analyzers it is
// given, not of the ones they require. So this analyzer runs each analyzer
// of the suite itself and reports their findings as its own.
package modernize

import (
	"fmt"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/modernize"
)

// Analyzer reports code that newer Go features or library functions can
// make simpler, such as a loop that min or slices.Contains could replace.
var Analyzer = &analysis.Analyzer{
	Name:     "modernize",
	Doc:      "runs the analyzers of golang.org/x/tools/go/analysis/passes/modernize",
	URL:      "https://pkg.go.dev/golang.org/x/tools/go/analysis/passes/modernize",
	Requires: collectRequires(modernize.Suite),
	Run:      run,
}

// collectRequires lists every analyzer that some analyzer of suite needs,
// so their results are in the pass this analyzer gets.
func collectRequires(suite []*analysis.Analyzer) []*analysis.Analyzer {
	var reqs []*analysis.Analyzer

	for _, a := range suite {
		for _, req := range a.Requires {
			if !slices.Contains(reqs, req) {
				reqs = append(reqs, req)
			}
		}
	}

	return reqs
}

func run(pass *analysis.Pass) (any, error) {
	for _, a := range modernize.Suite {
		err := runAnalyzer(pass, a)
		if err != nil {
			return nil, err
		}
	}

	return nil, nil
}

// runAnalyzer runs a on the package of pass. Its findings are reported
// through pass, with a's name in front so it is clear which check found it.
func runAnalyzer(pass *analysis.Pass, a *analysis.Analyzer) error {
	sub := *pass
	sub.Analyzer = a
	sub.Report = func(d analysis.Diagnostic) {
		d.Message = a.Name + ": " + d.Message
		pass.Report(d)
	}

	_, err := a.Run(&sub)
	if err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}

	return nil
}
