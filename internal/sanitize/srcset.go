package sanitize

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/juev/freshgo/internal/srcset"
	"golang.org/x/net/html"
)

// Widths are positive integers; densities use HTML's decimal syntax.
var imageDescriptor = regexp.MustCompile(`^(?:([0-9]+)w|(-?(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)x)$`)

func imagePlaceholder(address string) bool {
	if strings.HasPrefix(address, "data:") {
		const gif = "data:image/gif;base64,"
		return len(address) < 128 || strings.EqualFold(address[:len(gif)], gif)
	}
	return !webScheme(address)
}

// cleanSrcset keeps web URLs, with the same base and HTTPS rules as src,
// and returns the smallest width, or the lowest density when no width is set.
func (s *sanitizer) cleanSrcset(n *html.Node) string {
	for i, a := range n.Attr {
		if a.Key != "srcset" {
			continue
		}
		var values []string
		var fallback string
		var best float64
		var bestWidth bool
		for address, descriptor := range srcset.Candidates(a.Val) {
			value, width, valid := candidateRank(descriptor)
			if !valid {
				continue
			}
			address, ok := Absolutize(address, s.base)
			if !ok || !webScheme(address) {
				continue
			}
			if s.forceHTTPS != nil {
				address = s.forceHTTPS(address)
			}
			if fallback == "" || width && !bestWidth || width == bestWidth && value < best {
				fallback, best, bestWidth = address, value, width
			}
			if descriptor != "" {
				address += " " + descriptor
			}
			values = append(values, address)
		}
		if len(values) == 0 {
			n.Attr = slices.Delete(n.Attr, i, i+1)
		} else {
			n.Attr[i].Val = strings.Join(values, ", ")
		}
		return fallback
	}
	return ""
}

func candidateRank(descriptor string) (value float64, width, valid bool) {
	if descriptor == "" {
		return 1, false, true
	}
	match := imageDescriptor.FindStringSubmatch(descriptor)
	if match == nil {
		return 0, false, false
	}
	if match[1] != "" {
		value, err := strconv.ParseFloat(match[1], 64)
		return value, true, err == nil && value > 0
	}
	value, err := strconv.ParseFloat(match[2], 64)
	return value, false, err == nil && value >= 0
}
