// Package wsl runs github.com/bombsimon/wsl/v5 in nogo. nogo needs a package
// with an Analyzer variable, and upstream only has NewAnalyzer.
package wsl

import "github.com/bombsimon/wsl/v5"

// Analyzer reports missing or extra blank lines around statements and
// blocks, with wsl's default checks.
var Analyzer = wsl.NewAnalyzer(nil)
