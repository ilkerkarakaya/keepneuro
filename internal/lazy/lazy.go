// Package lazy delays work until its first use. Every hook starts a new
// process, so a pattern that is compiled at start-up costs time on each prompt.
package lazy

import (
	"regexp"
	"sync"
)

// Regexp compiles a pattern when it is used first.
func Regexp(pattern string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(pattern) })
}
