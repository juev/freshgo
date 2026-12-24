package sanitize

import (
	"strings"
	"testing"

	"github.com/juev/freshgo/internal/mediaproxy"
)

func TestHTMLKeepsResponsiveImages(t *testing.T) {
	const base = "http://example.net/articles/page"
	for _, tt := range []struct {
		name, html, want string
	}{
		{
			"picture and width fallback",
			`<picture><source srcset="/a,b.webp 320w, /big.webp 800w" sizes="100vw"><img src="data:image/gif;base64,AA" srcset="big.jpg 640w, small.jpg 320w" sizes="50vw"></picture>`,
			`<picture><source srcset="https://example.net/a,b.webp 320w, https://example.net/big.webp 800w" sizes="100vw"><img src="https://example.net/articles/small.jpg" srcset="https://example.net/articles/big.jpg 640w, https://example.net/articles/small.jpg 320w" sizes="50vw"></picture>`,
		},
		{
			"density and comma after bare candidate",
			`<img src="" srcset="/large.jpg 2x, /small.jpg, /medium.jpg 1.5x">`,
			`<img src="https://example.net/small.jpg" srcset="https://example.net/large.jpg 2x, https://example.net/small.jpg, https://example.net/medium.jpg 1.5x">`,
		},
		{
			"keep regular source and reject unsupported candidates",
			`<img src="/cover.jpg" srcset="mailto:picture@example.net 1x, data:image/png;base64,AA 2x, /invalid.jpg (1, 2), /ok.jpg?x=1&amp;y=2 3x">`,
			`<img src="https://example.net/cover.jpg" srcset="https://example.net/ok.jpg?x=1&amp;y=2 3x">`,
		},
		{
			"remove exhausted set and keep media source",
			`<img srcset="data:image/png;base64,AA 1x"><video><source src="/clip.webm" srcset="/irrelevant.jpg 1x"></video>`,
			`<img><video controls="controls" preload="none"><source src="https://example.net/clip.webm"></video>`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := HTML(tt.html, base, oracleHTTPS)
			if got != tt.want {
				t.Fatalf("got %s\nwant %s", got, tt.want)
			}
			if again := HTML(got, base, oracleHTTPS); again != got {
				t.Fatalf("cleaning the stored markup again gave %s", again)
			}
		})
	}
}

func TestSanitizedResponsiveImagesUseMediaProxy(t *testing.T) {
	content := HTML(`<picture><source srcset="/alternative.webp 2x"><img srcset="small.jpg 1x, large.jpg 2x"></picture>`, "https://example.org/article", nil)
	var requested []string
	got := mediaproxy.Rewrite(content, mediaproxy.ModeAll, func(url string) string {
		requested = append(requested, url)
		return "/proxy/" + strings.TrimPrefix(url, "https://example.org/")
	})
	if !strings.Contains(got, `srcset="/proxy/alternative.webp 2x"`) ||
		!strings.Contains(got, `srcset="/proxy/small.jpg 1x, /proxy/large.jpg 2x"`) ||
		!strings.Contains(got, `src="/proxy/small.jpg"`) || len(requested) != 4 {
		t.Fatalf("rendered %s from %v", got, requested)
	}
}
