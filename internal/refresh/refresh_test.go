package refresh

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juev/freshgo/internal/fetch"
	"github.com/juev/freshgo/internal/hooks"
	"github.com/juev/freshgo/internal/store"
	"github.com/juev/freshgo/internal/storetest"

	"github.com/prometheus/client_golang/prometheus"
)

// start is the clock of a test at its beginning; every feed created by the
// helpers has never been refreshed and is therefore due.
var start = time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)

// world is a database, a web server and a Refresher over them.
type world struct {
	t        *testing.T
	db       *store.Store
	registry *hooks.Registry
	r        *Refresher
	clock    time.Time

	// logs is what the Refresher reported.
	logs *syncBuffer

	server *httptest.Server
	mu     sync.Mutex
	pages  map[string]http.HandlerFunc
	hits   map[string]int
}

// syncBuffer is a buffer several goroutines may write to.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// eachEngine runs the test against every available database engine.
func eachEngine(t *testing.T, test func(t *testing.T, w *world)) {
	t.Helper()
	for _, e := range storetest.Engines() {
		t.Run(e.Name, func(t *testing.T) {
			driver, dsn := e.New(t)
			db, err := store.Open(context.Background(), driver, dsn)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			test(t, newWorld(t, db))
		})
	}
}

func newWorld(t *testing.T, db *store.Store) *world {
	t.Helper()
	w := &world{t: t, db: db, registry: &hooks.Registry{}, clock: start, logs: &syncBuffer{},
		pages: map[string]http.HandlerFunc{}, hits: map[string]int{}}
	w.server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		w.mu.Lock()
		w.hits[req.URL.Path]++
		page := w.pages[req.URL.Path]
		w.mu.Unlock()
		if page == nil {
			http.NotFound(rw, req)
			return
		}
		page(rw, req)
	}))
	t.Cleanup(w.server.Close)
	w.r = w.refresher()
	return w
}

// refresher returns one more Refresher over the same database and clock, as
// a second process would have.
func (w *world) refresher() *Refresher {
	w.t.Helper()
	host := strings.TrimPrefix(w.server.URL, "http://")
	client, err := fetch.New(fetch.Options{UserAgent: "freshgo/test", Allowlist: []string{host, otherHost(w.server)}})
	if err != nil {
		w.t.Fatal(err)
	}
	r := New(w.db, client, w.registry, slog.New(slog.NewTextHandler(w.logs, nil)))
	r.now = func() time.Time { return w.clock }
	return r
}

// serve makes the server answer path with the handler.
func (w *world) serve(path string, h http.HandlerFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pages[path] = h
}

// serveBody makes the server answer path with a document.
func (w *world) serveBody(path, contentType, body string) {
	w.serve(path, func(rw http.ResponseWriter, _ *http.Request) {
		rw.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(rw, body)
	})
}

func (w *world) hitCount(path string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hits[path]
}

func (w *world) user(name string, settings string) *store.User {
	w.t.Helper()
	u := &store.User{Name: name, Settings: json.RawMessage(settings)}
	if err := w.db.CreateUser(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
	return u
}

// feed subscribes the user to a path of the server.
func (w *world) feed(u *store.User, path string, change func(*store.Feed)) *store.Feed {
	w.t.Helper()
	f := &store.Feed{UserID: u.ID, URL: w.server.URL + path, Name: "feed " + path}
	if change != nil {
		change(f)
	}
	if err := w.db.CreateFeed(context.Background(), f); err != nil {
		w.t.Fatal(err)
	}
	return f
}

// run refreshes and fails the test on an error of the run itself.
func (w *world) run(o Options) []Stats {
	w.t.Helper()
	stats, err := w.r.Run(context.Background(), o)
	if err != nil {
		w.t.Fatalf("Run: %v", err)
	}
	return stats
}

// runOne refreshes with a single user in the database and returns their stats.
func (w *world) runOne() Stats {
	w.t.Helper()
	stats := w.run(Options{})
	if len(stats) != 1 {
		w.t.Fatalf("Run returned stats for %d users, want 1", len(stats))
	}
	return stats[0]
}

// later moves the clock past the longest period of a feed that has none of
// its own.
func (w *world) later() {
	w.clock = w.clock.Add(25 * time.Hour)
}

// attempt is when the refresher says the feed is due next and why then.
func (w *world) attempt(u *store.User, f *store.Feed) Attempt {
	w.t.Helper()
	attempts, err := w.r.Attempts(context.Background(), u, []*store.Feed{w.storedFeed(f)}, w.clock.Unix())
	if err != nil {
		w.t.Fatal(err)
	}
	return attempts[f.ID]
}

func (w *world) storedFeed(f *store.Feed) *store.Feed {
	w.t.Helper()
	got, err := w.db.FeedByID(context.Background(), f.UserID, f.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	return got
}

func (w *world) entries(f *store.Feed) []*store.Entry {
	w.t.Helper()
	entries, err := w.db.EntriesByFeed(context.Background(), f.UserID, f.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	return entries
}

// entry returns the entry of the feed with the given guid.
func (w *world) entry(f *store.Feed, guid string) *store.Entry {
	w.t.Helper()
	for _, e := range w.entries(f) {
		if e.GUID == guid {
			return e
		}
	}
	w.t.Fatalf("feed %d has no entry %q", f.ID, guid)
	return nil
}

func titles(entries []*store.Entry) []string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Title)
	}
	return out
}

type item struct {
	guid, title, link, date, body string
}

// rss builds an RSS 2.0 document. Items are written as given: the last one
// is the one FreshRSS, and freshgo, stores first.
func rss(title string, items ...item) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>%s</title>`+
		`<link>https://example.org/</link><description>About %s</description>`, title, title)
	for _, it := range items {
		b.WriteString("<item>")
		if it.guid != "" {
			fmt.Fprintf(&b, `<guid isPermaLink="false">%s</guid>`, it.guid)
		}
		fmt.Fprintf(&b, "<title>%s</title>", it.title)
		if it.link != "" {
			fmt.Fprintf(&b, "<link>%s</link>", it.link)
		}
		if it.date != "" {
			fmt.Fprintf(&b, "<pubDate>%s</pubDate>", it.date)
		}
		fmt.Fprintf(&b, "<description>%s</description></item>", it.body)
	}
	b.WriteString("</channel></rss>")
	return b.String()
}

const rssType = "application/rss+xml; charset=utf-8"

func TestNewFeedIsFilledIn(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		w.serveBody("/feed", rssType, rss("The Blog",
			item{guid: "b", title: "Second", link: "https://example.org/b", date: "Tue, 06 Oct 2026 10:00:00 GMT", body: "two"},
			item{guid: "a", title: "First", link: "https://example.org/a", date: "Mon, 05 Oct 2026 10:00:00 GMT", body: "one"},
			item{guid: "c", title: "Undated", link: "https://example.org/c", body: "three"},
		))
		f := w.feed(u, "/feed", func(f *store.Feed) { f.Name = "" })

		st := w.runOne()
		// A feed read whole is not an unchanged one.
		if want := (Stats{User: "alice", Refreshed: 1, NewEntries: 3}); st != want {
			t.Errorf("stats = %+v, want %+v", st, want)
		}
		got := w.storedFeed(f)
		if got.Name != "The Blog" || got.Website != "https://example.org/" || got.Description != "About The Blog" {
			t.Errorf("feed = name %q, website %q, description %q", got.Name, got.Website, got.Description)
		}
		if got.LastUpdate != start.Unix() || got.Error != 0 {
			t.Errorf("feed: last update %d, error %d; want %d, 0", got.LastUpdate, got.Error, start.Unix())
		}

		// Identifiers grow with the date; the undated entry is dated by the
		// refresh and so comes last.
		entries := w.entries(f)
		if want := []string{"First", "Second", "Undated"}; !reflect.DeepEqual(titles(entries), want) {
			t.Fatalf("entries in id order = %q, want %q", titles(entries), want)
		}
		for _, e := range entries {
			if e.LastSeen != start.Unix() || e.Hash == nil || e.IsRead || e.IsFavorite || e.LastModified != 0 {
				t.Errorf("entry %q: %+v", e.Title, e)
			}
		}
		if entries[0].Published != time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC).Unix() || entries[2].Published != start.Unix() {
			t.Errorf("dates: %d, %d", entries[0].Published, entries[2].Published)
		}
		if entries[0].Link != "https://example.org/a" || entries[0].Content != "one" {
			t.Errorf("entry: link %q, content %q", entries[0].Link, entries[0].Content)
		}
	})
}

// R3 in the small: refreshing an unchanged feed adds nothing, a new item adds
// exactly one entry with a greater identifier.
func TestRefreshAddsOnlyWhatIsNew(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		a := item{guid: "a", title: "First", link: "https://example.org/a", date: "Mon, 05 Oct 2026 10:00:00 GMT", body: "one"}
		b := item{guid: "b", title: "Second", link: "https://example.org/b", date: "Tue, 06 Oct 2026 10:00:00 GMT", body: "two"}
		w.serveBody("/feed", rssType, rss("Blog", b, a))
		f := w.feed(u, "/feed", nil)
		w.runOne()
		before := w.entries(f)

		w.later()
		if st := w.runOne(); st.Refreshed != 1 || st.NewEntries != 0 || st.UpdatedEntries != 0 {
			t.Errorf("unchanged feed: stats %+v", st)
		}
		after := w.entries(f)
		for _, e := range after {
			if e.LastSeen != w.clock.Unix() {
				t.Errorf("entry %q: last seen %d, want %d", e.Title, e.LastSeen, w.clock.Unix())
			}
			e.LastSeen = start.Unix()
		}
		if !reflect.DeepEqual(after, before) {
			t.Errorf("entries changed:\n got %+v\nwant %+v", after, before)
		}

		// An older item appears: it still gets the greatest identifier.
		old := item{guid: "old", title: "Old", link: "https://example.org/old", date: "Thu, 01 Oct 2026 10:00:00 GMT", body: "zero"}
		w.serveBody("/feed", rssType, rss("Blog", old, b, a))
		w.later()
		if st := w.runOne(); st.NewEntries != 1 || st.UpdatedEntries != 0 {
			t.Errorf("one new item: stats %+v", st)
		}
		entries := w.entries(f)
		if len(entries) != 3 || entries[2].Title != "Old" || entries[2].ID <= before[1].ID {
			t.Errorf("entries = %q, ids %d then %d", titles(entries), before[1].ID, entries[len(entries)-1].ID)
		}
	})
}

// R4: a changed entry is rewritten in place.
func TestChangedEntryIsUpdated(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		u := w.user("alice", `{}`)
		a := item{guid: "a", title: "First", link: "https://example.org/a", date: "Mon, 05 Oct 2026 10:00:00 GMT", body: "one"}
		b := item{guid: "b", title: "Second", link: "https://example.org/b", date: "Tue, 06 Oct 2026 10:00:00 GMT", body: "two"}
		w.serveBody("/feed", rssType, rss("Blog", b, a))
		f := w.feed(u, "/feed", nil)
		w.runOne()

		// The user reads and stars the first entry.
		first := w.entry(f, "a")
		first.IsRead, first.IsFavorite, first.LastUserModified = true, true, start.Unix()+60
		if err := w.db.UpdateEntry(ctx, first); err != nil {
			t.Fatal(err)
		}
		second := w.entry(f, "b")

		a.title, a.body = "First, corrected", "one and a half"
		w.serveBody("/feed", rssType, rss("Blog", b, a))
		w.later()
		if st := w.runOne(); st.NewEntries != 0 || st.UpdatedEntries != 1 {
			t.Errorf("stats %+v, want one updated entry", st)
		}
		got := w.entry(f, "a")
		if got.ID != first.ID || got.Title != "First, corrected" || got.Content != "one and a half" {
			t.Errorf("updated entry: id %d (was %d), title %q, content %q", got.ID, first.ID, got.Title, got.Content)
		}
		if !got.IsFavorite || !got.IsRead || got.LastUserModified != first.LastUserModified {
			t.Errorf("updated entry lost the user's state: %+v", got)
		}
		if got.LastModified != w.clock.Unix() || got.Published != first.Published {
			t.Errorf("updated entry: last modified %d, published %d", got.LastModified, got.Published)
		}
		if other := w.entry(f, "b"); other.LastModified != 0 || !reflect.DeepEqual(other.Hash, second.Hash) {
			t.Errorf("the unchanged entry was rewritten: %+v", other)
		}
	})
}

func TestChangedEntryBecomesUnreadWhenAsked(t *testing.T) {
	cases := []struct {
		name               string
		userSettings       string
		feedAttributes     string
		wantRead, wantHook bool
	}{
		{"by default it stays read", `{}`, `{}`, true, false},
		{"user setting", `{"mark_updated_article_unread":true}`, `{}`, false, true},
		{"feed attribute", `{}`, `{"mark_updated_article_unread":true}`, false, true},
		{"feed attribute wins over the user setting", `{"mark_updated_article_unread":true}`, `{"mark_updated_article_unread":false}`, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			eachEngine(t, func(t *testing.T, w *world) {
				var reported []string
				w.registry.EntryAutoUnread.Add(0, func(_ context.Context, a hooks.EntryAuto) bool {
					reported = append(reported, a.Entry.GUID+":"+a.Why)
					return false
				})
				u := w.user("alice", c.userSettings)
				a := item{guid: "a", title: "First", link: "https://example.org/a", body: "one"}
				w.serveBody("/feed", rssType, rss("Blog", a))
				f := w.feed(u, "/feed", func(f *store.Feed) { f.Attributes = json.RawMessage(c.feedAttributes) })
				w.runOne()
				e := w.entry(f, "a")
				e.IsRead, e.IsFavorite = true, true
				if err := w.db.UpdateEntry(context.Background(), e); err != nil {
					t.Fatal(err)
				}

				a.title = "First, corrected"
				w.serveBody("/feed", rssType, rss("Blog", a))
				w.later()
				w.runOne()
				got := w.entry(f, "a")
				if got.Title != "First, corrected" || got.IsRead != c.wantRead || !got.IsFavorite {
					t.Errorf("entry: title %q, read %v, favorite %v; want read %v", got.Title, got.IsRead, got.IsFavorite, c.wantRead)
				}
				if hooked := len(reported) > 0; hooked != c.wantHook {
					t.Errorf("EntryAutoUnread calls: %v", reported)
				} else if hooked && !reflect.DeepEqual(reported, []string{"a:updated_article"}) {
					t.Errorf("EntryAutoUnread calls: %v", reported)
				}
			})
		})
	}
}

func TestRefreshAppliesPublicationDateCorrection(t *testing.T) {
	for _, markUnread := range []bool{false, true} {
		t.Run(fmt.Sprintf("mark updated unread=%t", markUnread), func(t *testing.T) {
			eachEngine(t, func(t *testing.T, w *world) {
				ctx := context.Background()
				u := w.user("alice", fmt.Sprintf(`{"mark_updated_article_unread":%t}`, markUnread))
				a := item{guid: "a", title: "First", link: "https://example.org/a", date: "Thu, 01 Feb 2024 12:30:00 GMT", body: "one"}
				w.serveBody("/feed", rssType, rss("Blog", a))
				f := w.feed(u, "/feed", nil)
				if st := w.runOne(); st.NewEntries != 1 {
					t.Fatalf("initial refresh: %+v", st)
				}
				first := w.entry(f, "a")
				first.IsRead, first.IsFavorite = true, true
				if err := w.db.UpdateEntry(ctx, first); err != nil {
					t.Fatal(err)
				}

				a.date = "Thu, 01 Feb 2024 12:45:00 GMT"
				w.serveBody("/feed", rssType, rss("Blog", a))
				w.later()
				if st := w.runOne(); st.UpdatedEntries != 1 || st.NewEntries != 0 {
					t.Errorf("date correction: %+v, want one update", st)
				}
				got := w.entry(f, "a")
				if got.ID != first.ID || got.Published != 1706791500 || got.LastModified != w.clock.Unix() || got.IsRead == markUnread || !got.IsFavorite {
					t.Errorf("corrected entry: %+v, want same ID and star, new date and modification time, read=%t", got, !markUnread)
				}

				// Neither repeating the explicit date nor omitting it is an update.
				for _, date := range []string{a.date, ""} {
					a.date = date
					w.serveBody("/feed", rssType, rss("Blog", a))
					w.later()
					if st := w.runOne(); st.UpdatedEntries != 0 || st.NewEntries != 0 || st.Failed != 0 {
						t.Errorf("refresh with date %q: %+v, want no changes", date, st)
					}
					after := w.entry(f, "a")
					after.LastSeen = got.LastSeen
					if !reflect.DeepEqual(after, got) {
						t.Errorf("refresh with date %q changed entry: %+v, want %+v", date, after, got)
					}
				}

				a.title = "First, corrected"
				w.serveBody("/feed", rssType, rss("Blog", a))
				w.later()
				if st := w.runOne(); st.UpdatedEntries != 1 {
					t.Errorf("content correction with no date: %+v, want one update", st)
				}
				if after := w.entry(f, "a"); after.Published != 1706791500 || after.Title != a.title {
					t.Errorf("content correction with no date changed the publication date: %+v", after)
				}
			})
		})
	}
}

// R4: an imported entry has no hash to compare with. The first refresh takes
// it as it is; from then on changes are noticed.
func TestImportedEntryIsNotTakenAsChanged(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		u := w.user("alice", `{}`)
		a := item{guid: "a", title: "Title in the feed", link: "https://example.org/a", body: "one"}
		w.serveBody("/feed", rssType, rss("Blog", a))
		f := w.feed(u, "/feed", nil)
		imported := &store.Entry{FeedID: f.ID, GUID: "a", Title: "Title as imported", Content: "as imported",
			ID: 1700000000000000, Published: 1700000000, LastSeen: 1700000000, IsRead: true}
		if err := w.db.InsertEntries(ctx, u.ID, []*store.Entry{imported}); err != nil {
			t.Fatal(err)
		}

		if st := w.runOne(); st.NewEntries != 0 || st.UpdatedEntries != 0 {
			t.Errorf("first refresh after import: stats %+v", st)
		}
		got := w.entry(f, "a")
		if got.ID != imported.ID || got.Title != "Title as imported" || got.Content != "as imported" || !got.IsRead || got.LastModified != 0 {
			t.Errorf("the imported entry was rewritten: %+v", got)
		}
		if got.Hash == nil || got.LastSeen != start.Unix() {
			t.Errorf("the imported entry got hash %x, last seen %d", got.Hash, got.LastSeen)
		}

		w.later()
		if st := w.runOne(); st.UpdatedEntries != 0 {
			t.Errorf("second refresh of the same feed: stats %+v", st)
		}
		a.title = "Title changed in the feed"
		w.serveBody("/feed", rssType, rss("Blog", a))
		w.later()
		if st := w.runOne(); st.UpdatedEntries != 1 {
			t.Errorf("refresh after a change: stats %+v", st)
		}
		if got := w.entry(f, "a"); got.ID != imported.ID || got.Title != "Title changed in the feed" {
			t.Errorf("entry after a change: %+v", got)
		}
	})
}

func TestRepeatedGUIDs(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)

		// One repeat among twenty items is tolerated: the item nearest to the
		// end of the document stands.
		var many []item
		for i := range 19 {
			many = append(many, item{guid: fmt.Sprintf("g%d", i), title: fmt.Sprintf("T%d", i), link: fmt.Sprintf("https://example.org/%d", i), body: "x"})
		}
		many = append(many, item{guid: "g0", title: "Repeat", link: "https://example.org/repeat", body: "x"})
		w.serveBody("/tolerated", rssType, rss("Blog", many...))
		tolerated := w.feed(u, "/tolerated", func(f *store.Feed) { f.Attributes = json.RawMessage(`{"keep":1}`) })

		// Every item with the same identifier: the feed is keyed by link
		// and date from now on.
		w.serveBody("/broken", rssType, rss("Blog",
			item{guid: "same", title: "A", link: "https://example.org/a", date: "Mon, 05 Oct 2026 10:00:00 GMT", body: "x"},
			item{guid: "same", title: "B", link: "https://example.org/b", date: "Mon, 05 Oct 2026 11:00:00 GMT", body: "x"},
			item{guid: "same", title: "C", link: "https://example.org/c", date: "Mon, 05 Oct 2026 12:00:00 GMT", body: "x"},
		))
		broken := w.feed(u, "/broken", func(f *store.Feed) { f.Attributes = json.RawMessage(`{"keep":1}`) })
		// The same feed with the key fixed by the user.
		forced := w.feed(u, "/broken", func(f *store.Feed) { f.Attributes = json.RawMessage(`{"unicityCriteriaForced":true}`) })
		// A feed FreshRSS once marked as keyed by link, whose links repeat too.
		w.serveBody("/same-links", rssType, rss("Blog",
			item{guid: "same", title: "A", link: "https://example.org/", date: "Mon, 05 Oct 2026 10:00:00 GMT", body: "x"},
			item{guid: "same", title: "B", link: "https://example.org/", date: "Mon, 05 Oct 2026 11:00:00 GMT", body: "x"},
		))
		legacy := w.feed(u, "/same-links", func(f *store.Feed) { f.Attributes = json.RawMessage(`{"hasBadGuids":true}`) })

		if st := w.runOne(); st.Failed != 0 || st.NewEntries != 19+3+1+2 {
			t.Errorf("stats %+v", st)
		}
		if got := string(w.storedFeed(legacy).Attributes); got != `{"unicityCriteria":"sha1:link_published"}` || len(w.entries(legacy)) != 2 {
			t.Errorf("legacy feed: attributes %s, %d entries", got, len(w.entries(legacy)))
		}
		entries := w.entries(tolerated)
		if len(entries) != 19 {
			t.Fatalf("tolerated feed: %d entries, want 19", len(entries))
		}
		if e := w.entry(tolerated, "g0"); e.Title != "Repeat" {
			t.Errorf("of two items with one GUID %q was stored, want the last in the document", e.Title)
		}
		if got := string(w.storedFeed(tolerated).Attributes); got != `{"keep":1}` {
			t.Errorf("tolerated feed: attributes %s", got)
		}

		if got := titles(w.entries(broken)); !reflect.DeepEqual(got, []string{"A", "B", "C"}) {
			t.Errorf("broken feed: entries %q", got)
		}
		var attrs map[string]any
		if err := json.Unmarshal(w.storedFeed(broken).Attributes, &attrs); err != nil {
			t.Fatal(err)
		}
		if want := map[string]any{"unicityCriteria": "sha1:link_published", "keep": float64(1)}; !reflect.DeepEqual(attrs, want) {
			t.Errorf("broken feed: attributes %v, want %v", attrs, want)
		}
		if got := titles(w.entries(forced)); !reflect.DeepEqual(got, []string{"C"}) {
			t.Errorf("feed with a forced key: entries %q", got)
		}

		// The new key is stable: nothing is added on the next refresh.
		w.later()
		if st := w.runOne(); st.NewEntries != 0 || st.UpdatedEntries != 0 {
			t.Errorf("second refresh: stats %+v", st)
		}
	})
}

func TestWhichFeedsAreRefreshed(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		var order []string
		w.registry.FeedsListBeforeActualize.Add(0, func(_ context.Context, feeds []*store.Feed) ([]*store.Feed, bool) {
			for _, f := range feeds {
				order = append(order, f.Name)
			}
			return feeds, true
		})
		var maintained []string
		w.registry.UserMaintenance.Add(0, func(_ context.Context, u *store.User) { maintained = append(maintained, u.Name) })

		now := start.Unix()
		u := w.user("alice", `{}`)
		for _, path := range []string{"/never", "/quiet-fresh", "/quiet-stale", "/fresh", "/stale", "/lately", "/lately-fresh", "/own-ttl-fresh", "/own-ttl-stale", "/muted", "/failed", "/off"} {
			w.serveBody(path, rssType, rss("Blog", item{guid: "a", title: "A", body: "x"}))
		}
		// hourly gives the feed an entry an hour for the last week.
		hourly := func(f *store.Feed) {
			var entries []*store.Entry
			for i := range 168 {
				entries = append(entries, &store.Entry{UserID: u.ID, FeedID: f.ID, GUID: fmt.Sprintf("h%d", i), Published: now - int64(i)*3600})
			}
			w.insert(u, entries...)
		}
		w.feed(u, "/never", func(f *store.Feed) { f.Name = "never" })
		// A feed that has published nothing lately is asked once an hour by
		// a user who has set no other period.
		w.feed(u, "/quiet-fresh", func(f *store.Feed) { f.Name, f.LastUpdate = "quiet-fresh", now-3600 })
		quiet := w.feed(u, "/quiet-stale", func(f *store.Feed) { f.Name, f.LastUpdate = "quiet-stale", now-3601 })
		// What it published before the last week does not count, nor do
		// entries dated ahead.
		w.insert(u, &store.Entry{UserID: u.ID, FeedID: quiet.ID, GUID: "old", Published: now - 8*86400})
		for i := range 50 {
			w.insert(u, &store.Entry{UserID: u.ID, FeedID: quiet.ID, GUID: fmt.Sprintf("ahead%d", i), Published: now + int64(i+1)*3600})
		}
		// A feed with an entry an hour is asked about once an hour: 168
		// entries in the 167 hours since the oldest of them.
		hourly(w.feed(u, "/fresh", func(f *store.Feed) { f.Name, f.LastUpdate = "fresh", now-3578 }))
		hourly(w.feed(u, "/stale", func(f *store.Feed) { f.Name, f.LastUpdate = "stale", now-3579 }))
		// A feed subscribed just now has the entries of its document alone,
		// and those say how often it publishes: twenty in a quarter of an
		// hour, which is as often as any feed is asked, once in five minutes.
		for _, f := range []*store.Feed{
			w.feed(u, "/lately-fresh", func(f *store.Feed) { f.Name, f.LastUpdate = "lately-fresh", now-300 }),
			w.feed(u, "/lately", func(f *store.Feed) { f.Name, f.LastUpdate = "lately", now-301 }),
		} {
			for i := range 20 {
				w.insert(u, &store.Entry{UserID: u.ID, FeedID: f.ID, GUID: fmt.Sprintf("l%d", i), Published: now - int64(i)*45})
			}
		}
		w.feed(u, "/own-ttl-fresh", func(f *store.Feed) { f.Name, f.LastUpdate, f.TTL = "own-ttl-fresh", now-5000, 7200 })
		w.feed(u, "/own-ttl-stale", func(f *store.Feed) { f.Name, f.LastUpdate, f.TTL = "own-ttl-stale", now-7201, 7200 })
		w.feed(u, "/muted", func(f *store.Feed) { f.Name, f.TTL = "muted", -3600 })
		// A failed feed is tried again on every run, whatever its period.
		w.feed(u, "/failed", func(f *store.Feed) { f.Name, f.LastUpdate, f.Error = "failed", now-90000, now-60 })
		disabled := w.user("bob", `{"enabled":false}`)
		w.feed(disabled, "/off", nil)

		stats := w.run(Options{})
		if len(stats) != 1 || stats[0].User != "alice" || stats[0].Refreshed != 6 {
			t.Errorf("stats = %+v, want 6 feeds of alice", stats)
		}
		for path, want := range map[string]int{"/never": 1, "/quiet-fresh": 0, "/quiet-stale": 1, "/fresh": 0, "/stale": 1, "/lately": 1, "/lately-fresh": 0, "/own-ttl-fresh": 0,
			"/own-ttl-stale": 1, "/muted": 0, "/failed": 1, "/off": 0} {
			if got := w.hitCount(path); got != want {
				t.Errorf("%s was requested %d times, want %d", path, got, want)
			}
		}
		// Longest without an attempt first.
		if want := []string{"never", "muted", "own-ttl-stale", "own-ttl-fresh", "quiet-stale", "quiet-fresh", "stale", "fresh", "lately", "lately-fresh", "failed"}; !reflect.DeepEqual(order, want) {
			t.Errorf("feeds were offered as %q, want %q", order, want)
		}
		if !reflect.DeepEqual(maintained, []string{"alice"}) {
			t.Errorf("UserMaintenance ran for %q", maintained)
		}

		// Forced: every feed that is not muted.
		if stats := w.run(Options{Force: true}); stats[0].Refreshed != 10 {
			t.Errorf("forced run: stats %+v, want 10 feeds", stats)
		}
		if w.hitCount("/fresh") != 1 || w.hitCount("/muted") != 0 || w.hitCount("/off") != 0 {
			t.Errorf("forced run requested: fresh %d, muted %d, disabled user's %d", w.hitCount("/fresh"), w.hitCount("/muted"), w.hitCount("/off"))
		}
	})
}

func TestPeriodOfAFeed(t *testing.T) {
	const minute, hour = 60, 3600
	now := start.Unix()
	for name, c := range map[string]struct {
		ttl, entries int
		oldest       int64 // how long ago, in seconds
		limit, want  int
	}{
		"nothing in the window":                     {0, 0, 0, hour, hour},
		"nothing in the window, a limit of a day":   {0, 0, 0, 24 * hour, 24 * hour},
		"an entry every two hours for a week":       {0, 84, 168 * hour, hour, hour},
		"the same, a limit of four hours":           {0, 84, 168 * hour, 4 * hour, 2 * hour},
		"subscribed just now, a busy feed":          {0, 20, 18 * minute, hour, 5 * minute},
		"a busy feed of a user in a hurry":          {0, 20, 18 * minute, 2 * minute, 2 * minute},
		"an entry every six minutes":                {0, 10, hour, hour, 6 * minute},
		"subscribed just now, two entries an hour":  {0, 25, 14 * hour, hour, 2016},
		"three entries a day ago, silence since":    {0, 3, 24 * hour, 12 * hour, 8 * hour},
		"one entry a minute ago":                    {0, 1, minute, hour, 5 * minute},
		"one entry six days ago":                    {0, 1, 6 * 24 * hour, 24 * hour, 24 * hour},
		"entries of this very second":               {0, 20, 0, hour, 5 * minute},
		"a period of its own, nothing published":    {7200, 0, 0, hour, 7200},
		"a period of its own, a busy feed":          {7200, 2000, hour, hour, 7200},
		"a period of its own longer than the limit": {172800, 168, 168 * hour, hour, 172800},
	} {
		published := store.Published{Entries: c.entries, Oldest: now - c.oldest}
		if got := period(&store.Feed{TTL: c.ttl}, published, now, c.limit); got != c.want {
			t.Errorf("%s: period %d s, want %d", name, got, c.want)
		}
	}
}

// The longest a feed without a period of its own is left alone is what its
// user has set, and an hour for a user who has set nothing usable.
func TestPeriodLimitOfTheUser(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		now := start.Unix()
		for _, path := range []string{"/four-fresh", "/four-stale", "/none-fresh", "/none-stale", "/bad-fresh", "/bad-stale"} {
			w.serveBody(path, rssType, rss("Blog", item{guid: "a", title: "A", body: "x"}))
		}
		four := w.user("alice", `{"ttl_default":14400}`)
		w.feed(four, "/four-fresh", func(f *store.Feed) { f.LastUpdate = now - 14400 })
		w.feed(four, "/four-stale", func(f *store.Feed) { f.LastUpdate = now - 14401 })
		none := w.user("bob", `{}`)
		w.feed(none, "/none-fresh", func(f *store.Feed) { f.LastUpdate = now - 3600 })
		w.feed(none, "/none-stale", func(f *store.Feed) { f.LastUpdate = now - 3601 })
		bad := w.user("carol", `{"ttl_default":"often"}`)
		w.feed(bad, "/bad-fresh", func(f *store.Feed) { f.LastUpdate = now - 3600 })
		w.feed(bad, "/bad-stale", func(f *store.Feed) { f.LastUpdate = now - 3601 })

		w.run(Options{})
		for path, want := range map[string]int{"/four-fresh": 0, "/four-stale": 1, "/none-fresh": 0, "/none-stale": 1, "/bad-fresh": 0, "/bad-stale": 1} {
			if got := w.hitCount(path); got != want {
				t.Errorf("%s was requested %d times, want %d", path, got, want)
			}
		}
	})
}

func TestUnchangedFeed(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		body := rss("Blog",
			item{guid: "b", title: "Second", link: "https://example.org/b", body: "two"},
			item{guid: "a", title: "First", link: "https://example.org/a", body: "one"})
		var conditional atomic.Int32
		w.serve("/feed", func(rw http.ResponseWriter, req *http.Request) {
			rw.Header().Set("ETag", `"v1"`)
			if req.Header.Get("If-None-Match") == `"v1"` && req.Header.Get("If-Modified-Since") == "Tue, 06 Oct 2026 09:00:00 GMT" {
				conditional.Add(1)
				rw.WriteHeader(http.StatusNotModified)
				return
			}
			rw.Header().Set("Last-Modified", "Tue, 06 Oct 2026 09:00:00 GMT")
			rw.Header().Set("Content-Type", rssType)
			_, _ = io.WriteString(rw, body)
		})
		f := w.feed(u, "/feed", nil)
		w.runOne()
		if got := w.storedFeed(f); got.HTTPETag != `"v1"` || got.HTTPLastModified != "Tue, 06 Oct 2026 09:00:00 GMT" {
			t.Fatalf("validators were not kept: %q, %q", got.HTTPETag, got.HTTPLastModified)
		}
		// An entry the feed no longer listed at the last refresh.
		gone := &store.Entry{FeedID: f.ID, GUID: "gone", Title: "Gone", LastSeen: start.Unix() - 86400}
		if err := w.db.InsertEntries(context.Background(), u.ID, []*store.Entry{gone}); err != nil {
			t.Fatal(err)
		}
		before := w.entries(f)

		w.later()
		// The feed is counted as refreshed and, of those, as unchanged.
		if st := w.runOne(); st != (Stats{User: "alice", Refreshed: 1, Unchanged: 1}) {
			t.Errorf("stats %+v", st)
		}
		if conditional.Load() != 1 {
			t.Fatalf("the server saw %d conditional requests, want 1", conditional.Load())
		}
		got := w.storedFeed(f)
		if got.LastUpdate != w.clock.Unix() || got.Error != 0 || got.HTTPETag != `"v1"` || got.HTTPLastModified == "" {
			t.Errorf("feed after 304: %+v", got)
		}
		// The listed entries are seen again; nothing else about them changes.
		after := w.entries(f)
		for i, e := range after {
			wantSeen := w.clock.Unix()
			if e.GUID == "gone" {
				wantSeen = start.Unix() - 86400
			}
			if e.LastSeen != wantSeen {
				t.Errorf("entry %q: last seen %d, want %d", e.GUID, e.LastSeen, wantSeen)
			}
			e.LastSeen = before[i].LastSeen
		}
		if !reflect.DeepEqual(after, before) {
			t.Errorf("entries changed on 304:\n got %+v\nwant %+v", after, before)
		}
	})
}

func TestFeedAddressFollowsPermanentRedirect(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		w.serveBody("/new", rssType, rss("Blog", item{guid: "a", title: "A", body: "x"}))
		w.serve("/moved", func(rw http.ResponseWriter, req *http.Request) {
			http.Redirect(rw, req, "/moved-again", http.StatusMovedPermanently)
		})
		w.serve("/moved-again", func(rw http.ResponseWriter, req *http.Request) {
			http.Redirect(rw, req, "/new", http.StatusPermanentRedirect)
		})
		w.serve("/elsewhere-for-now", func(rw http.ResponseWriter, req *http.Request) {
			http.Redirect(rw, req, "/new", http.StatusFound)
		})
		moved := w.feed(u, "/moved", nil)
		temporary := w.feed(u, "/elsewhere-for-now", nil)
		// An address that is written differently once parsed, with
		// credentials in it: not a redirect, so it stays as the user gave it.
		odd := strings.Replace(w.server.URL, "http://", "HTTP://bob:pa!ss@", 1) + "/new|x"
		w.serveBody("/new|x", rssType, rss("Blog", item{guid: "a", title: "A", body: "x"}))
		spelled := w.feed(u, "/", func(f *store.Feed) { f.URL = odd })

		if st := w.runOne(); st.Refreshed != 3 || st.NewEntries != 3 {
			t.Errorf("stats %+v", st)
		}
		if got := w.storedFeed(spelled).URL; got != odd {
			t.Errorf("feed without a redirect: URL %q, want %q", got, odd)
		}
		if got := w.storedFeed(moved).URL; got != w.server.URL+"/new" {
			t.Errorf("feed behind 301 and 308: URL %q, want %q", got, w.server.URL+"/new")
		}
		if got := w.storedFeed(temporary).URL; got != w.server.URL+"/elsewhere-for-now" {
			t.Errorf("feed behind 302: URL %q changed", got)
		}
	})
}

func TestFailedFeed(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		good := rss("Blog", item{guid: "a", title: "A", body: "x"})
		w.serve("/broken", func(rw http.ResponseWriter, _ *http.Request) { http.Error(rw, "boom", http.StatusInternalServerError) })
		w.serveBody("/not-a-feed", "text/html", "<html><body>Hello</body></html>")
		w.serveBody("/no-items", "text/html", "<html><body>Hello</body></html>")
		w.serve("/gone", func(rw http.ResponseWriter, _ *http.Request) { http.Error(rw, "gone", http.StatusGone) })
		w.serve("/gone-own-ttl", func(rw http.ResponseWriter, _ *http.Request) { http.Error(rw, "gone", http.StatusGone) })
		w.serveBody("/fine", rssType, good)

		broken := w.feed(u, "/broken", nil)
		notFeed := w.feed(u, "/not-a-feed", nil)
		noItems := w.feed(u, "/no-items", func(f *store.Feed) {
			f.Kind, f.Attributes = 10, json.RawMessage(`{"xpath":{"item":"//article","itemTitle":"h2"}}`)
		})
		badSettings := w.feed(u, "/fine", func(f *store.Feed) {
			f.Attributes = json.RawMessage(`{"curl_params":{"10004":"proxy.example","101":4}}`)
		})
		gone := w.feed(u, "/gone", nil)
		goneOwnTTL := w.feed(u, "/gone-own-ttl", func(f *store.Feed) { f.TTL = 7200 })
		fine := w.feed(u, "/fine", nil)

		// Feeds are refreshed in parallel, so a handler guards what it shares.
		var mu sync.Mutex
		var parsed []string
		w.registry.ParseAfter.Add(0, func(_ context.Context, p hooks.Parsed) bool {
			mu.Lock()
			defer mu.Unlock()
			if p.Document == nil {
				parsed = append(parsed, fmt.Sprintf("%d failed", p.Feed.ID))
			} else {
				parsed = append(parsed, fmt.Sprintf("%d ok", p.Feed.ID))
			}
			return false
		})

		st := w.runOne()
		if st.Refreshed != 1 || st.Failed != 6 || st.NewEntries != 1 {
			t.Errorf("stats %+v, want 1 refreshed and 6 failed", st)
		}
		for name, f := range map[string]*store.Feed{"500": broken, "not a feed": notFeed, "no items": noItems, "bad settings": badSettings} {
			if got := w.storedFeed(f); got.Error != start.Unix() || got.LastUpdate != 0 || got.TTL != f.TTL {
				t.Errorf("%s: error %d, last update %d, ttl %d", name, got.Error, got.LastUpdate, got.TTL)
			}
		}
		if got := w.storedFeed(gone); got.Error != start.Unix() || got.TTL != store.MutedTTL {
			t.Errorf("410: error %d, ttl %d; want the feed muted", got.Error, got.TTL)
		}
		if got := w.storedFeed(broken); !strings.Contains(got.ErrorMessage, "500") || got.Failures != 1 {
			t.Errorf("500: the feed keeps %q after %d failures, want the cause", got.ErrorMessage, got.Failures)
		}
		if got := w.attempt(u, broken); got != (Attempt{At: start.Unix(), Hold: HoldBackoff}) {
			t.Errorf("500: next attempt %+v, want the next run", got)
		}
		if got := w.attempt(u, gone); got != (Attempt{Hold: HoldMuted}) {
			t.Errorf("410: next attempt %+v, want none", got)
		}
		if got := w.storedFeed(goneOwnTTL); got.TTL != -7200 {
			t.Errorf("410 with a period of its own: ttl %d, want -7200", got.TTL)
		}
		if got := w.storedFeed(fine); got.Error != 0 || got.LastUpdate != start.Unix() {
			t.Errorf("the good feed: %+v", got)
		}
		if len(parsed) != 7 {
			t.Errorf("ParseAfter calls: %q", parsed)
		}

		// The failed feeds are tried on the next run although their period
		// has not passed; the muted ones are not.
		w.serveBody("/broken", rssType, good)
		w.clock = w.clock.Add(time.Minute)
		st = w.runOne()
		if st.Refreshed != 1 || st.Failed != 3 {
			t.Errorf("next run: stats %+v, want 1 recovered and 3 failed", st)
		}
		if got := w.storedFeed(broken); got.Error != 0 || got.ErrorMessage != "" || got.Failures != 0 || got.LastUpdate != w.clock.Unix() || len(w.entries(broken)) != 1 {
			t.Errorf("recovered feed: %+v", got)
		}
		if w.hitCount("/gone") != 1 || w.hitCount("/gone-own-ttl") != 1 {
			t.Errorf("muted feeds were requested again: %d, %d", w.hitCount("/gone"), w.hitCount("/gone-own-ttl"))
		}
	})
}

func TestFailedFeedDiagnosticsOmitURLSecrets(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		const secret = "synthetic-query-value"
		u := w.user("alice", "{}")
		f := w.feed(u, "/feed?key="+secret, nil)
		w.serve("/feed", func(rw http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("key") != secret {
				t.Error("refresh did not send the configured query")
			}
			rw.WriteHeader(http.StatusInternalServerError)
		})
		var hookError string
		w.registry.ParseAfter.Add(0, func(_ context.Context, p hooks.Parsed) bool {
			hookError = p.Error
			return false
		})
		if st := w.runOne(); st.Failed != 1 {
			t.Fatalf("stats = %+v, want one failed feed", st)
		}
		for surface, message := range map[string]string{
			"hook": hookError, "stored error": w.storedFeed(f).ErrorMessage, "log": w.logs.String(),
		} {
			if !strings.Contains(message, "500") || strings.Contains(message, secret) {
				t.Errorf("%s = %q, want the HTTP status and no secret", surface, message)
			}
		}
	})
}

func TestFailingFeedWaits(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		broken := func(rw http.ResponseWriter, _ *http.Request) { http.Error(rw, "boom", http.StatusInternalServerError) }
		w.serve("/feed", broken)
		f := w.feed(u, "/feed", func(f *store.Feed) { f.TTL = 900 })
		// after runs once the clock has moved, and says how often the feed
		// has been requested and how many failures in a row it has by then.
		after := func(step time.Duration, o Options) (hits, failures int) {
			t.Helper()
			w.clock = w.clock.Add(step)
			w.run(o)
			return w.hitCount("/feed"), w.storedFeed(f).Failures
		}
		for _, c := range []struct {
			what           string
			step           time.Duration
			o              Options
			hits, failures int
		}{
			{"the first attempt", 0, Options{}, 1, 1},
			{"the run after the first failure", time.Minute, Options{}, 2, 2},
			{"the wait", 0, Options{}, 2, 2},
			{"nine minutes after the second failure", 9 * time.Minute, Options{}, 2, 2},
			{"ten minutes after the second failure", time.Minute, Options{}, 3, 3},
			{"nineteen minutes after the third failure", 19 * time.Minute, Options{}, 3, 3},
			{"twenty minutes after the third failure", time.Minute, Options{}, 4, 4},
			{"a forced run within the wait", time.Minute, Options{Force: true}, 5, 5},
		} {
			if hits, failures := after(c.step, c.o); hits != c.hits || failures != c.failures {
				t.Errorf("%s: %d requests and %d failures in a row, want %d and %d", c.what, hits, failures, c.hits, c.failures)
			}
			if c.what == "the wait" {
				if got, want := w.attempt(u, f), (Attempt{At: w.clock.Unix() + 600, Hold: HoldBackoff}); got != want {
					t.Errorf("after the second failure: next attempt %+v, want %+v", got, want)
				}
			}
		}

		// A success ends the row: the next failure is the first again.
		w.serveBody("/feed", rssType, rss("Blog", item{guid: "a", title: "A", body: "x"}))
		if hits, failures := after(80*time.Minute, Options{}); hits != 6 || failures != 0 || w.storedFeed(f).Error != 0 {
			t.Errorf("after the feed recovered: %d requests, %d failures in a row, feed %+v", hits, failures, w.storedFeed(f))
		}
		w.serve("/feed", broken)
		if hits, failures := after(time.Hour, Options{}); hits != 7 || failures != 1 {
			t.Errorf("the first failure of a new row: %d requests, %d failures in a row", hits, failures)
		}
		if hits, failures := after(time.Minute, Options{}); hits != 8 || failures != 2 {
			t.Errorf("the run after it: %d requests, %d failures in a row", hits, failures)
		}
	})
}

func TestServerSaysWhenToComeBack(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		body := rss("Blog", item{guid: "a", title: "A", body: "x"})
		cached := func(control string) http.HandlerFunc {
			return func(rw http.ResponseWriter, _ *http.Request) {
				rw.Header().Set("Cache-Control", control)
				rw.Header().Set("Content-Type", rssType)
				_, _ = rw.Write([]byte(body))
			}
		}
		w.serve("/six-hours", cached("public, max-age=21600"))
		w.serve("/minute", cached("max-age=60"))
		w.serve("/week", cached("max-age=604800"))
		var asked atomic.Int32
		w.serve("/busy", func(rw http.ResponseWriter, req *http.Request) {
			if asked.Add(1) > 1 {
				cached("")(rw, req)
				return
			}
			rw.Header().Set("Retry-After", "7200")
			rw.WriteHeader(http.StatusTooManyRequests)
		})
		hourly := func(f *store.Feed) { f.TTL = 3600 }
		sixHours, minute, week := w.feed(u, "/six-hours", hourly), w.feed(u, "/minute", hourly), w.feed(u, "/week", hourly)
		w.runOne()
		// The feed that is told to wait is asked by a process of its own: the
		// pause holds the whole host back in the memory of that one.
		busy := w.feed(u, "/busy", hourly)
		w.r = w.refresher()
		w.runOne()
		t0 := start.Unix()
		for name, c := range map[string]struct {
			feed *store.Feed
			want int64
		}{"max-age of six hours": {sixHours, t0 + 3600}, "max-age of a minute": {minute, t0 + 60}, "max-age of a week": {week, t0 + 3600},
			"Retry-After of two hours": {busy, t0 + 7200}} {
			if got := w.storedFeed(c.feed).NotBefore; got != c.want {
				t.Errorf("%s: not before %d, want %d", name, got, c.want)
			}
		}
		// A pause no longer than the period holds nothing back.
		for name, c := range map[string]struct {
			feed *store.Feed
			want Attempt
		}{"max-age of six hours": {sixHours, Attempt{t0 + 3601, HoldPeriod}}, "max-age of a minute": {minute, Attempt{t0 + 3601, HoldPeriod}},
			"Retry-After of two hours": {busy, Attempt{t0 + 7200, HoldRetryAfter}}} {
			if got := w.attempt(u, c.feed); got != c.want {
				t.Errorf("%s: next attempt %+v, want %+v", name, got, c.want)
			}
		}

		// A new process knows the pauses from the feeds alone.
		w.r = w.refresher()
		hits := func() [4]int {
			return [4]int{w.hitCount("/six-hours"), w.hitCount("/minute"), w.hitCount("/week"), w.hitCount("/busy")}
		}
		for _, c := range []struct {
			step time.Duration
			want [4]int
		}{
			// The period of an hour the feeds were given is the last word:
			// a max-age beyond it holds none of them back.
			{time.Hour + time.Minute, [4]int{2, 2, 2, 1}},
			{time.Hour, [4]int{2, 2, 2, 2}},      // 2:01, the pause of two hours is over
			{4 * time.Hour, [4]int{3, 3, 3, 3}},  // 6:01
			{18 * time.Hour, [4]int{4, 4, 4, 4}}, // 24:01
		} {
			w.clock = w.clock.Add(c.step)
			w.runOne()
			if got := hits(); got != c.want {
				t.Errorf("%s after the first run: requests %v, want %v", w.clock.Sub(start), got, c.want)
			}
		}

		// A forced run asks whatever the server said.
		w.run(Options{Force: true})
		if got, want := hits(), [4]int{5, 5, 5, 5}; got != want {
			t.Errorf("after a forced run: requests %v, want %v", got, want)
		}
	})
}

// F12: a feed without a period of its own is put off by its server no
// further than the period of its user.
func TestServerWaitWithinPeriodOfUser(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{"ttl_default":7200}`)
		// Two entries dated by the first refresh: the feed is due after five
		// minutes as far as its entries go.
		body := rss("Blog", item{guid: "a", title: "A", body: "x"}, item{guid: "b", title: "B", body: "y"})
		cached := func(control string) http.HandlerFunc {
			return func(rw http.ResponseWriter, _ *http.Request) {
				rw.Header().Set("Cache-Control", control)
				rw.Header().Set("Content-Type", rssType)
				_, _ = rw.Write([]byte(body))
			}
		}
		w.serve("/half-hour", cached("max-age=1800"))
		w.serve("/month", cached("public, max-age=2592000"))
		halfHour, month := w.feed(u, "/half-hour", nil), w.feed(u, "/month", nil)
		w.runOne()
		t0 := start.Unix()
		if got := w.storedFeed(halfHour).NotBefore; got != t0+1800 {
			t.Errorf("max-age of half an hour: not before %d, want %d", got, t0+1800)
		}
		if got := w.storedFeed(month).NotBefore; got != t0+7200 {
			t.Errorf("max-age of a month: not before %d, want the period of the user, %d", got, t0+7200)
		}
		for name, c := range map[string]struct {
			feed *store.Feed
			want Attempt
		}{"max-age of half an hour": {halfHour, Attempt{t0 + 1800, HoldFresh}}, "max-age of a month": {month, Attempt{t0 + 7200, HoldFresh}}} {
			if got := w.attempt(u, c.feed); got != c.want {
				t.Errorf("%s: next attempt %+v, want %+v", name, got, c.want)
			}
		}
		for _, c := range []struct {
			step time.Duration
			want [2]int
		}{
			{20 * time.Minute, [2]int{1, 1}}, // 0:20, both servers still hold
			{11 * time.Minute, [2]int{2, 1}}, // 0:31
			{88 * time.Minute, [2]int{3, 1}}, // 1:59
			{2 * time.Minute, [2]int{3, 2}},  // 2:01, the period of the user is over
		} {
			w.clock = w.clock.Add(c.step)
			w.runOne()
			if got := [2]int{w.hitCount("/half-hour"), w.hitCount("/month")}; got != c.want {
				t.Errorf("%s after the first run: requests %v, want %v", w.clock.Sub(start), got, c.want)
			}
		}
	})
}

func TestFreshUntil(t *testing.T) {
	now := start.Unix()
	date := func(seconds int64) string { return time.Unix(now+seconds, 0).UTC().Format(http.TimeFormat) }
	for name, c := range map[string]struct {
		control []string
		expires string
		want    int64
	}{
		"nothing":                       {nil, "", 0},
		"max-age":                       {[]string{"max-age=600"}, "", now + 600},
		"max-age among others":          {[]string{"public, Max-Age=600, must-revalidate"}, "", now + 600},
		"max-age in a second header":    {[]string{"public", `max-age="900"`}, "", now + 900},
		"max-age wins over Expires":     {[]string{"max-age=600"}, date(7200), now + 600},
		"max-age of zero":               {[]string{"max-age=0"}, date(7200), 0},
		"too long":                      {[]string{"max-age=31536000"}, "", now + 86400},
		"no-cache":                      {[]string{"no-cache, max-age=600"}, date(7200), 0},
		"no-store":                      {[]string{"max-age=600", "no-store"}, "", 0},
		"s-maxage is for shared caches": {[]string{"s-maxage=600"}, "", 0},
		"not a number":                  {[]string{"max-age=soon"}, date(7200), now + 7200},
		"Expires":                       {nil, date(7200), now + 7200},
		"Expires too far":               {nil, date(864000), now + 86400},
		"Expires in the past":           {nil, date(-60), 0},
		"Expires that is not a date":    {nil, "0", 0},
	} {
		h := http.Header{}
		for _, v := range c.control {
			h.Add("Cache-Control", v)
		}
		if c.expires != "" {
			h.Set("Expires", c.expires)
		}
		if got := freshUntil(h, now, 86400); got != c.want {
			t.Errorf("%s: fresh until %d, want %d", name, got, c.want)
		}
	}
	// What a cache on the way has held the answer for is spent of max-age,
	// and of max-age alone: Expires is a moment already.
	for name, c := range map[string]struct {
		control, age, expires string
		want                  int64
	}{
		"held for a part of max-age":      {"max-age=3600", "600", "", now + 3000},
		"held for longer than max-age":    {"public, max-age=86400, must-revalidate", "185640", "", 0},
		"held for all of max-age":         {"max-age=600", "600", "", 0},
		"a long max-age held for a while": {"max-age=31536000", "86400", "", now + 86400},
		"an age that is not a number":     {"max-age=3600", "long", "", now + 3600},
		"an age below zero":               {"max-age=3600", "-600", "", now + 3600},
		"an age beside Expires":           {"", "3600", date(7200), now + 7200},
	} {
		h := http.Header{}
		if c.control != "" {
			h.Set("Cache-Control", c.control)
		}
		h.Set("Age", c.age)
		if c.expires != "" {
			h.Set("Expires", c.expires)
		}
		if got := freshUntil(h, now, 86400); got != c.want {
			t.Errorf("%s: fresh until %d, want %d", name, got, c.want)
		}
	}
}

func TestRetryWait(t *testing.T) {
	for failures, want := range map[int]int64{0: 0, 1: 0, 2: 600, 3: 1200, 4: 2400, 9: 76800, 10: 86400, 11: 86400, 1000: 86400} {
		if got := retryWait(failures); got != want {
			t.Errorf("wait after %d failures in a row = %d s, want %d", failures, got, want)
		}
	}
}

// R8 in the pipeline.
func TestHooksInThePipeline(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		a := item{guid: "a", title: "Keep", link: "https://example.org/a", body: "x"}
		b := item{guid: "b", title: "Drop on insert", link: "https://example.org/b", body: "x"}
		c := item{guid: "c", title: "Drop on add", link: "https://example.org/c", body: "x"}
		w.serve("/feed", func(rw http.ResponseWriter, req *http.Request) {
			if req.Header.Get("X-From-Hook") != "yes" {
				http.Error(rw, "no header", http.StatusForbidden)
				return
			}
			rw.Header().Set("Content-Type", rssType)
			_, _ = io.WriteString(rw, rss("Blog", c, b, a))
		})
		w.serveBody("/skipped", rssType, rss("Blog", a))
		f := w.feed(u, "/feed", nil)
		w.feed(u, "/skipped", func(f *store.Feed) { f.Name = "skip me" })

		var mu sync.Mutex
		var calls []string
		note := func(s string) {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, s)
		}
		w.registry.FeedBeforeActualize.Add(0, func(_ context.Context, f *store.Feed) (*store.Feed, bool) {
			return f, f.Name != "skip me"
		})
		w.registry.FetchBefore.Add(0, func(_ context.Context, a hooks.Fetch) bool {
			a.Request.Params.Header = http.Header{"X-From-Hook": {"yes"}}
			return false
		})
		w.registry.ParseAfter.Add(0, func(_ context.Context, p hooks.Parsed) bool {
			for _, it := range p.Document.Items {
				note("parsed " + it.GUID)
				it.Tags = append(it.Tags, "from-hook")
			}
			return false
		})
		// Two handlers of different priority, added in reverse: the second
		// gets what the first returned.
		w.registry.EntryBeforeInsert.Add(5, func(_ context.Context, e *store.Entry) (*store.Entry, bool) {
			note("insert-late " + e.Title)
			return e, true
		})
		w.registry.EntryBeforeInsert.Add(1, func(_ context.Context, e *store.Entry) (*store.Entry, bool) {
			if e.Title == "Drop on insert" {
				return nil, false
			}
			e.Title += "!"
			return e, true
		})
		w.registry.EntryBeforeAdd.Add(0, func(_ context.Context, e *store.Entry) (*store.Entry, bool) {
			note("add " + e.Title)
			return e, e.Title != "Drop on add!"
		})
		w.registry.EntryBeforeUpdate.Add(0, func(_ context.Context, e *store.Entry) (*store.Entry, bool) {
			note("update " + e.Title)
			e.Content += " (seen by the hook)"
			return e, true
		})

		st := w.runOne()
		if st.Refreshed != 1 || st.Failed != 0 || st.NewEntries != 1 {
			t.Errorf("stats %+v, want one feed and one new entry", st)
		}
		if w.hitCount("/skipped") != 0 {
			t.Error("a feed taken out by FeedBeforeActualize was requested")
		}
		entries := w.entries(f)
		if len(entries) != 1 || entries[0].Title != "Keep!" || !reflect.DeepEqual(entries[0].Tags, []string{"from-hook"}) {
			t.Fatalf("stored entries: %+v", entries)
		}
		want := []string{"parsed a", "parsed b", "parsed c", "insert-late Keep!", "add Keep!", "insert-late Drop on add!", "add Drop on add!"}
		if !reflect.DeepEqual(calls, want) {
			t.Errorf("hook calls:\n got %q\nwant %q", calls, want)
		}

		// A changed entry goes through EntryBeforeInsert and EntryBeforeUpdate.
		// The dropped ones are offered again, as they are not stored.
		calls = nil
		a.body = "changed"
		w.later()
		if st := w.runOne(); st.NewEntries != 0 || st.UpdatedEntries != 1 {
			t.Errorf("stats %+v, want one updated entry", st)
		}
		if got := w.entry(f, "a"); got.Content != "changed (seen by the hook)" || got.Title != "Keep!" {
			t.Errorf("updated entry: %+v", got)
		}
		want = []string{"parsed a", "parsed b", "parsed c", "insert-late Keep!", "update Keep!", "insert-late Drop on add!", "add Drop on add!"}
		if !reflect.DeepEqual(calls, want) {
			t.Errorf("hook calls on update:\n got %q\nwant %q", calls, want)
		}
	})
}

// Two processes refreshing the same new feed at once store each entry once.
func TestConcurrentRefreshOfOneFeed(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		var items []item
		for i := range 30 {
			items = append(items, item{guid: fmt.Sprintf("g%d", i), title: fmt.Sprintf("T%d", i), link: fmt.Sprintf("https://example.org/%d", i), body: "x"})
		}
		w.serveBody("/feed", rssType, rss("Blog", items...))
		f := w.feed(u, "/feed", nil)

		const processes = 4
		var wg sync.WaitGroup
		results := make(chan []Stats, processes)
		for range processes {
			r := w.refresher()
			wg.Add(1)
			go func() {
				defer wg.Done()
				stats, err := r.Run(context.Background(), Options{})
				if err != nil {
					t.Errorf("Run: %v", err)
				}
				results <- stats
			}()
		}
		wg.Wait()
		close(results)
		added := 0
		for stats := range results {
			for _, st := range stats {
				if st.Failed != 0 {
					t.Errorf("stats %+v", st)
				}
				added += st.NewEntries
			}
		}
		if n := len(w.entries(f)); n != 30 || added != 30 {
			t.Errorf("%d entries stored, %d reported as new; want 30 and 30", n, added)
		}
		if got := w.storedFeed(f); got.Error != 0 {
			t.Errorf("feed is marked as failing: %+v", got)
		}
	})
}

func TestScheduleRunsUntilCancelled(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		w.serveBody("/feed", rssType, rss("Blog", item{guid: "a", title: "A", body: "x"}))
		w.feed(u, "/feed", nil)
		// Every look at the clock finds the feed due again.
		var ticks atomic.Int64
		w.r.now = func() time.Time { return start.Add(time.Duration(ticks.Add(1)) * 2 * time.Hour) }

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			w.r.Schedule(ctx, 10*time.Millisecond)
			close(done)
		}()
		deadline := time.After(10 * time.Second)
		for w.hitCount("/feed") < 3 {
			select {
			case <-deadline:
				t.Fatalf("the feed was requested %d times in 10 s, want 3", w.hitCount("/feed"))
			case <-time.After(5 * time.Millisecond):
			}
		}
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Schedule did not return after the context was cancelled")
		}
	})
}

func TestScrapedFeedKinds(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		w.serve("/page", func(rw http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("Accept"), "text/html") {
				http.Error(rw, "wrong Accept", http.StatusNotAcceptable)
				return
			}
			rw.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(rw, `<html><body><article><h2>One</h2><a href="/one">read</a></article>`+
				`<article><h2>Two</h2><a href="/two">read</a></article></body></html>`)
		})
		w.serve("/api", func(rw http.ResponseWriter, req *http.Request) {
			if !strings.HasPrefix(req.Header.Get("Accept"), "application/json") {
				http.Error(rw, "wrong Accept", http.StatusNotAcceptable)
				return
			}
			rw.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(rw, `{"posts":[{"t":"J1","u":"https://example.org/j1"},{"t":"J2","u":"https://example.org/j2"}]}`)
		})
		page := w.feed(u, "/page", func(f *store.Feed) {
			f.Kind, f.Attributes = 10, json.RawMessage(`{"xpath":{"item":"//article","itemTitle":"descendant::h2","itemUri":"descendant::a/@href"}}`)
		})
		api := w.feed(u, "/api", func(f *store.Feed) {
			f.Kind, f.Attributes = 30, json.RawMessage(`{"json_dotnotation":{"item":"posts","itemTitle":"t","itemUri":"u"}}`)
		})

		if st := w.runOne(); st.Failed != 0 || st.NewEntries != 4 {
			t.Fatalf("stats %+v", st)
		}
		pageURL, _ := url.Parse(w.server.URL)
		got := map[string]string{}
		for _, e := range append(w.entries(page), w.entries(api)...) {
			got[e.Title] = e.Link
		}
		want := map[string]string{"One": "http://" + pageURL.Host + "/one", "Two": "http://" + pageURL.Host + "/two",
			"J1": "https://example.org/j1", "J2": "https://example.org/j2"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("entries %v, want %v", got, want)
		}
		w.later()
		if st := w.runOne(); st.NewEntries != 0 || st.UpdatedEntries != 0 {
			t.Errorf("second refresh: stats %+v", st)
		}
	})
}

// The end of the last run that reached every user is kept for the health
// check; a run that stops early leaves it as it was.
func TestLastRun(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		w.user("alice", `{}`)
		if at, ok := w.r.LastRun(); ok {
			t.Fatalf("before a run: LastRun = %v, true; want false", at)
		}
		if _, err := w.r.Run(context.Background(), Options{}); err != nil {
			t.Fatal(err)
		}
		if at, ok := w.r.LastRun(); !ok || !at.Equal(w.clock) {
			t.Errorf("after a run: LastRun = %v, %v; want %v", at, ok, w.clock)
		}
		ended := w.clock
		w.later()
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := w.r.Run(cancelled, Options{}); err == nil {
			t.Fatal("a cancelled run: no error")
		}
		if at, _ := w.r.LastRun(); !at.Equal(ended) {
			t.Errorf("after a cancelled run: LastRun = %v, want %v", at, ended)
		}
	})
}

// The metrics of the runs count the feeds by result, with how long each
// took, and the entries stored.
func TestMetrics(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{}`)
		a := item{guid: "a", title: "First", link: "https://example.org/a", date: "Mon, 05 Oct 2026 10:00:00 GMT", body: "one"}
		b := item{guid: "b", title: "Second", link: "https://example.org/b", date: "Tue, 06 Oct 2026 10:00:00 GMT", body: "two"}
		w.serveBody("/feed", rssType, rss("Blog", b, a))
		w.feed(u, "/feed", nil)
		w.feed(u, "/missing", nil)
		w.runOne()
		b.body = "two, corrected"
		w.serveBody("/feed", rssType, rss("Blog", b, a))
		w.later()
		w.runOne()

		metrics := prometheus.NewRegistry()
		metrics.MustRegister(w.r.Collectors()...)
		families, err := metrics.Gather()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]float64{}
		for _, family := range families {
			for _, m := range family.GetMetric() {
				name := family.GetName()
				for _, l := range m.GetLabel() {
					name += " " + l.GetValue()
				}
				switch {
				case m.Histogram != nil:
					got[name] = float64(m.GetHistogram().GetSampleCount())
				case m.Counter != nil:
					got[name] = m.GetCounter().GetValue()
				case m.Gauge != nil:
					got[name] = m.GetGauge().GetValue()
				}
			}
		}
		want := map[string]float64{
			"freshgo_refresh_feed_duration_seconds refreshed": 2,
			"freshgo_refresh_feed_duration_seconds unchanged": 0,
			"freshgo_refresh_feed_duration_seconds failed":    2,
			"freshgo_refresh_entries_total new":               2,
			"freshgo_refresh_entries_total updated":           1,
			"freshgo_refresh_last_run_timestamp_seconds":      float64(w.clock.Unix()),
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("metrics:\n got %v\nwant %v", got, want)
		}
	})
}

// otherHost names the test server by "localhost" instead of its address:
// another host, so another website, on the same listener.
func otherHost(s *httptest.Server) string {
	u, _ := url.Parse(s.URL)
	return "localhost:" + u.Port()
}
