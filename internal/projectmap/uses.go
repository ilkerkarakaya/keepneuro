// Package projectmap finds how the files, documents and notes of a project are
// connected. It works on local text only and never calls a model.
package projectmap

import (
	"maps"
	"slices"
)

// Use says that one source file uses a name that another file declares.
type Use struct {
	From, To, Name string
	Line           int // first line in From
	Count          int
}

// CodeUses connects the source files of a project. Files is a map from project
// path to content. Go names are resolved by type. Python, JavaScript,
// TypeScript, C, C++, Java and Kotlin files are connected by their imports.
func CodeUses(files map[string][]byte) []Use {
	return append(goUses(files), importUses(files)...)
}

func sortedPaths[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
