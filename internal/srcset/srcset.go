// Package srcset splits the image candidates of an HTML srcset attribute.
package srcset

import (
	"iter"
	"strings"
)

const space = " \t\n\f\r"

// Candidates yields each URL and its descriptors. Commas inside a URL and
// inside parenthesized descriptors do not end a candidate.
func Candidates(list string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for rest := list; ; {
			rest = strings.TrimLeft(rest, space+",")
			if rest == "" {
				return
			}
			end := strings.IndexAny(rest, space)
			if end < 0 {
				end = len(rest)
			}
			address := rest[:end]
			rest = rest[end:]
			if trimmed := strings.TrimRight(address, ","); trimmed != address {
				if !yield(trimmed, "") {
					return
				}
				continue
			}
			end = descriptorEnd(rest)
			if !yield(address, strings.Trim(rest[:end], space)) {
				return
			}
			rest = rest[end:]
		}
	}
}

func descriptorEnd(s string) int {
	inParens := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			inParens = true
		case ')':
			inParens = false
		case ',':
			if !inParens {
				return i
			}
		}
	}
	return len(s)
}
