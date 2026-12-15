//go:build e2e

package web

import (
	"fmt"
	"strings"
	"testing"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

func (b *browser) toggleGroup(control string) {
	b.t.Helper()
	b.tabTo("details:has(" + control + ") > summary")
	b.press(kb.Enter)
}

func TestE2ESettingsGroups(t *testing.T) {
	imported(t, Options{}, func(t *testing.T, s *site) {
		s.setting("alice", "queries", []map[string]any{{"name": "All", "get": "a", "state": 3}})
		s.setting("alice", "sharing", []map[string]any{{"type": "email", "name": strings.Repeat("n", 191)}})
		b := browse(t, s)
		b.run(command(emulation.SetScriptExecutionDisabled, emulation.SetScriptExecutionDisabledParams{Value: true}))
		b.login("alice")
		b.run(command(emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{Width: 360, Height: 740, DeviceScaleFactor: 1, Mobile: true}))
		for _, page := range []struct{ path, visible, folded string }{
			{"/settings/display", "#language, #look, #darkMode", "#content_width, #show_date"},
			{"/settings/reading", "#posts_per_page, #default_view", "#sort, #display_posts, #mark_article, #filters_read"},
			{"/settings/archiving", "#ttl_default", "#keep_max, form[action$=\"/purge\"] button"},
			{"/settings/profile", "#email", "#new, #totp-code, #api-new, #token"},
			{"/settings/queries/0", "#name, #search", "#default_sort, #share_rss"},
			{"/settings/integrations", "#add_type", "#name-0, #add_token"},
			{"/settings/keys", "#single", "#key-star, button[name=reset]"},
			{"/subscriptions/feeds/3", "#name, #url, #category", "#website, #ttl, #icon, #http_user, #path_entries, #filters_read, #keep_max, #default_sort, #kind, #proxy, form[action$=\"/reload\"] button"},
		} {
			b.open(page.path)
			if !read[bool](b, `document.documentElement.scrollWidth <= document.documentElement.clientWidth`) {
				t.Errorf("%s: settings scroll sideways", page.path)
			}
			for _, selector := range strings.Split(page.visible+", form.form button[type=submit]:not([formaction]):not([name])", ", ") {
				if !read[bool](b, `!!document.querySelector('`+selector+`')?.checkVisibility()`) {
					t.Errorf("%s: %s not visible", page.path, selector)
				}
			}
			for _, selector := range strings.Split(page.folded, ", ") {
				if !read[bool](b, `!!document.querySelector('`+selector+`')?.closest('details:not([open])')?.querySelector(':scope > summary')?.checkVisibility()`) {
					t.Errorf("%s: %s not in a collapsed group", page.path, selector)
				}
			}
		}
		b.open("/subscriptions/feeds/3")
		b.tabTo("#name")
		b.press(kb.End, " edited", kb.Enter)
		b.until("Enter saves the feed instead of previewing it", `document.querySelector('#messages').textContent.includes('Saved.') && document.querySelector('#name').value.endsWith(' edited')`)
		b.run(chromedp.Click("details:has(#path_entries) > summary"), chromedp.Click("details:has(#proxy) > summary"))
		if !read[bool](b, `document.querySelector('#path_entries').checkVisibility() && document.querySelector('#proxy').checkVisibility()`) {
			t.Fatal("opening the request settings hid the selector")
		}
		if !read[bool](b, `document.getElementById(document.querySelector('#path_entries_conditions').getAttribute('aria-describedby')).checkVisibility()`) {
			t.Error("the full text hint is hidden with the reading rules")
		}
		b.run(chromedp.SendKeys("#path_entries", "["), chromedp.Click("details:has(#path_entries) > summary"))
		b.tabTo("form.settings button[type=submit]:not([formaction])")
		b.press(kb.Enter)
		b.until("the invalid selector revealed", `document.querySelector('#form-problem') && document.querySelector('#path_entries').checkVisibility()`)

		b.open("/settings/reading")
		b.toggleGroup("#max_n_unread")
		b.tabTo("#max_n_unread")
		b.press("-1")
		b.toggleGroup("#max_n_unread")
		if !read[bool](b, `getComputedStyle(document.activeElement, '::after').content.includes('⚠')`) {
			t.Error("the closed group does not flag the invalid limit without JavaScript")
		}
		b.open("/settings/reading")
		b.toggleGroup("#display_posts")
		b.tabTo("#display_posts")
		b.press(" ")
		b.toggleGroup("#display_posts")
		b.tabTo("form.settings button[type=submit]")
		b.press(kb.Enter)
		b.until("saved with the group closed", `document.querySelector('#messages').textContent.includes('Saved.') && document.querySelector('#display_posts').checked`)
	})
}

// A fieldset's intrinsic minimum must not widen a phone's layout viewport.
// Check the form itself, not just the document: hiding overflow is not a fix.
func TestE2ENarrowFeedForm(t *testing.T) {
	imported(t, Options{}, func(t *testing.T, s *site) {
		b := browse(t, s)
		b.login("alice")
		for _, width := range []int64{360, 390, 430} {
			b.run(command(emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{Width: width, Height: 740, DeviceScaleFactor: 1, Mobile: true}))
			b.open("/subscriptions/feeds/3")
			b.run(chromedp.Evaluate[chromedp.Void](`document.querySelectorAll('form.settings details').forEach(d => d.open = true)`))
			for _, look := range looks {
				for _, theme := range []string{"light", "dark"} {
					where := fmt.Sprintf("%dpx, %s, %s", width, look, theme)
					b.run(chromedp.Evaluate[chromedp.Void](`document.documentElement.dataset.look = '` + look + `'; document.documentElement.dataset.theme = '` + theme + `'`))
					if got := b.text(`document.documentElement.scrollWidth <= document.documentElement.clientWidth`); got != "true" {
						t.Errorf("%s: feed form scrolls sideways: %s", where, b.text(`JSON.stringify({viewport: document.documentElement.clientWidth, scroll: document.documentElement.scrollWidth})`))
					}
					if got := b.text(`JSON.stringify([...document.querySelectorAll('.form fieldset, .form input, .form select, .form textarea, .form button')].filter(e => {
						if (!e.getClientRects().length) return false;
						const r = e.getBoundingClientRect(), form = e.closest('form').getBoundingClientRect();
						return r.width <= 0 || r.left < form.left - 1 || r.right > form.right + 1 || ['hidden', 'clip'].includes(getComputedStyle(e).overflowX) && e.tagName === 'FIELDSET';
					}).map(e => ({tag: e.tagName, id: e.id, width: e.getBoundingClientRect().width, right: e.getBoundingClientRect().right})))`); got != "[]" {
						t.Errorf("%s: form controls escape their column or are clipped: %s", where, got)
					}
				}
			}
			b.tabTo("#icon")
			b.press("\t")
			b.tabTo("#http_user")
		}
		b.accessible("the feed form, narrow")
	})
}
