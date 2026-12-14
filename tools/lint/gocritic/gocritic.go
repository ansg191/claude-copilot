// Package gocritic runs github.com/go-critic/go-critic in nogo.
package gocritic

import (
	"github.com/go-critic/go-critic/checkers/analyzer"
	"golang.org/x/tools/go/analysis"
)

// Analyzer is upstream's analyzer under the name "gocritic". Upstream names
// it "ruleguard", which is what findings and //nolint comments would show.
var Analyzer = makeAnalyzer()

const (
	enabled  = "#diagnostic,#style,#security,#performance"
	disabled = ""
)

func makeAnalyzer() *analysis.Analyzer {
	// The flags are package variables upstream, which its Run reads.
	setFlag("enable", enabled)
	setFlag("disable", disabled)

	return &analysis.Analyzer{
		Name: "gocritic",
		Doc:  analyzer.Analyzer.Doc,
		URL:  "https://go-critic.com/overview",
		Run:  analyzer.Analyzer.Run,
	}
}

func setFlag(name, value string) {
	err := analyzer.Analyzer.Flags.Set(name, value)
	if err != nil {
		panic(err)
	}
}
