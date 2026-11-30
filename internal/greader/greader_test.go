package greader

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/juev/freshgo/internal/authguard"
	"github.com/juev/freshgo/internal/favicon"
	"github.com/juev/freshgo/internal/fetch"
	"github.com/juev/freshgo/internal/hooks"
	"github.com/juev/freshgo/internal/mediaproxy"
	"github.com/juev/freshgo/internal/refresh"
	"github.com/juev/freshgo/internal/sanitize"
	"github.com/juev/freshgo/internal/store"
	"github.com/juev/freshgo/internal/storetest"
)

// These tests cover what the reference installation has no example of. What
// they expect comes from reading the code of FreshRSS, not from running it,
// unless a test says otherwise.

const second = 1_000_000

// world is a database with the user alice and the API over it.
type world struct {
	t        *testing.T
	db       *store.Store
	registry *hooks.Registry
	handler  *Handler
	server   *httptest.Server
	// now is what the handler takes the time to be, in nanoseconds.
	now   atomic.Int64
	alice *store.User
	// auth is the Authorization header of alice.
	auth string
}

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
			w := &world{t: t, db: db, registry: &hooks.Registry{}}
			w.now.Store(time.Unix(1_000_000, 0).UnixNano())
			client, err := fetch.New(fetch.Options{Allowlist: []string{"*"}})
			if err != nil {
				t.Fatal(err)
			}
			log := slog.New(slog.NewTextHandler(io.Discard, nil))
			w.handler = New(Options{
				DB: db, Refresher: refresh.New(db, client, w.registry, log), Hooks: w.registry, Log: log,
			})
			w.handler.now = func() time.Time { return time.Unix(0, w.now.Load()) }
			w.server = httptest.NewServer(w.handler)
			t.Cleanup(w.server.Close)
			w.alice = w.user("alice", "")
			w.auth = w.login("alice")
			test(t, w)
		})
	}
}

// user creates a user whose API password is "<name>-password".
func (w *world) user(name, settings string) *store.User {
	w.t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(name+"-password"), bcrypt.MinCost)
	if err != nil {
		w.t.Fatal(err)
	}
	u := &store.User{Name: name, APIPasswordHash: string(hash), Settings: json.RawMessage(settings)}
	if err := w.db.CreateUser(context.Background(), u); err != nil {
		w.t.Fatal(err)
	}
	return u
}

func (w *world) login(name string) string {
	w.t.Helper()
	status, body := w.post("", "/accounts/ClientLogin", url.Values{"Email": {name}, "Passwd": {name + "-password"}}.Encode())
	for _, line := range strings.Split(body, "\n") {
		if token, ok := strings.CutPrefix(line, "Auth="); ok {
			return "GoogleLogin auth=" + token
		}
	}
	w.t.Fatalf("login of %s: status %d, body %q", name, status, body)
	return ""
}

func (w *world) do(method, auth, pathAndQuery, body string) (int, string) {
	w.t.Helper()
	req, err := http.NewRequest(method, w.server.URL+pathAndQuery, strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		w.t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

func (w *world) get(auth, pathAndQuery string) (int, string) {
	w.t.Helper()
	return w.do(http.MethodGet, auth, pathAndQuery, "")
}

func (w *world) post(auth, pathAndQuery, body string) (int, string) {
	w.t.Helper()
	return w.do(http.MethodPost, auth, pathAndQuery, body)
}

// ok is a POST by alice that has to be answered with OK.
func (w *world) ok(pathAndQuery, body string) {
	w.t.Helper()
	if status, answer := w.post(w.auth, pathAndQuery, body); status != http.StatusOK || answer != "OK" {
		w.t.Fatalf("POST %s %s: status %d, body %q; want OK", pathAndQuery, body, status, answer)
	}
}

// json is a GET by alice decoded into v.
func (w *world) json(pathAndQuery string, v any) {
	w.t.Helper()
	status, body := w.get(w.auth, pathAndQuery)
	if status != http.StatusOK {
		w.t.Fatalf("GET %s: status %d, body %q", pathAndQuery, status, body)
	}
	if err := json.Unmarshal([]byte(body), v); err != nil {
		w.t.Fatalf("GET %s: %v in %s", pathAndQuery, err, body)
	}
}

func (w *world) feed(u *store.User, f *store.Feed) *store.Feed {
	w.t.Helper()
	f.UserID = u.ID
	if f.URL == "" {
		f.URL = "https://example.org/" + strconv.Itoa(int(time.Now().UnixNano()))
	}
	if err := w.db.CreateFeed(context.Background(), f); err != nil {
		w.t.Fatal(err)
	}
	return f
}

func (w *world) entries(u *store.User, entries ...*store.Entry) {
	w.t.Helper()
	for _, e := range entries {
		if e.GUID == "" {
			e.GUID = strconv.FormatInt(e.ID, 10)
		}
	}
	if err := w.db.InsertEntries(context.Background(), u.ID, entries); err != nil {
		w.t.Fatal(err)
	}
}

type shownItem struct {
	ID         string
	Title      string
	Categories []string
	Canonical  []struct{ Href string }
	Summary    struct{ Content string }
	Enclosure  []map[string]any
	Author     string
	Origin     struct{ StreamID, Title, HTMLURL string }
}

// items asks for entries by identifier.
func (w *world) items(ids ...int64) []shownItem {
	w.t.Helper()
	form := url.Values{}
	for _, id := range ids {
		form.Add("i", strconv.FormatInt(id, 10))
	}
	status, body := w.post(w.auth, "/reader/api/0/stream/items/contents", form.Encode())
	if status != http.StatusOK {
		w.t.Fatalf("items: status %d, body %q", status, body)
	}
	var stream struct{ Items []shownItem }
	if err := json.Unmarshal([]byte(body), &stream); err != nil {
		w.t.Fatalf("items: %v in %s", err, body)
	}
	return stream.Items
}

func (w *world) ids(query string) []string {
	w.t.Helper()
	var answer struct {
		ItemRefs []struct{ ID string }
	}
	w.json("/reader/api/0/stream/items/ids?"+query, &answer)
	var ids []string
	for _, ref := range answer.ItemRefs {
		ids = append(ids, ref.ID)
	}
	return ids
}

// A hidden feed is in no list and no stream but its own; its entries say
// that they are hidden.
func TestHiddenFeed(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		shown := w.feed(w.alice, &store.Feed{Name: "Shown", Priority: priorityMain})
		hidden := w.feed(w.alice, &store.Feed{Name: "Hidden", Priority: priorityHidden})
		w.entries(w.alice,
			&store.Entry{ID: 1 * second, FeedID: shown.ID, Title: "shown"},
			&store.Entry{ID: 2 * second, FeedID: hidden.ID, Title: "hidden", IsFavorite: true})

		var list struct {
			Subscriptions []struct{ ID string }
		}
		w.json("/reader/api/0/subscription/list?output=json", &list)
		if len(list.Subscriptions) != 1 || list.Subscriptions[0].ID != "feed/1" {
			t.Errorf("subscriptions = %+v, want only the feed that is shown", list.Subscriptions)
		}
		var counts struct {
			Max          int
			Unreadcounts []struct {
				ID    string
				Count int
			}
		}
		w.json("/reader/api/0/unread-count?output=json", &counts)
		if counts.Max != 1 || len(counts.Unreadcounts) != 3 {
			t.Errorf("unread counts = %+v, want the shown feed, its category and the total", counts)
		}
		for s, want := range map[string][]string{
			stateReadingList:                        {"1000000"},
			stateStarred:                            nil,
			labelPrefix + store.DefaultCategoryName: {"1000000"},
		} {
			if got := w.ids("n=10&s=" + s); !reflect.DeepEqual(got, want) {
				t.Errorf("ids of %s = %v, want %v", s, got, want)
			}
		}
		if got := w.ids("n=10&s=feed/2"); !reflect.DeepEqual(got, []string{"2000000"}) {
			t.Errorf("ids of the hidden feed itself = %v, want its entry", got)
		}
		items := w.items(2 * second)
		want := []string{stateReadingList, labelPrefix + store.DefaultCategoryName, stateHidden, stateStarred}
		if len(items) != 1 || !reflect.DeepEqual(items[0].Categories, want) {
			t.Errorf("entry of the hidden feed = %+v, want the categories %v", items, want)
		}
		// Marking everything read leaves the hidden feed alone.
		w.ok("/reader/api/0/mark-all-as-read", "s="+stateReadingList)
		if got := w.ids("n=10&xt=" + stateRead + "&s=feed/2"); !reflect.DeepEqual(got, []string{"2000000"}) {
			t.Errorf("unread of the hidden feed after marking the reading list = %v, want it unread", got)
		}
	})
}

// A15: a listing without a limit answers everything, in pages read one after
// another, and the answer goes out as the pages are read.
func TestUnlimitedListing(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{Name: "Feed", Priority: priorityMain})
		const total = 250 // more than one chunk of a listing
		entries := make([]*store.Entry, total)
		for i := range entries {
			entries[i] = &store.Entry{ID: int64(i+1) * second, FeedID: f.ID, Title: fmt.Sprintf("entry %d", i), Content: "text"}
		}
		w.entries(w.alice, entries...)

		id := func(n int) string { return itemPrefix + fmt.Sprintf("%016x", int64(n)*second) }
		listing := "/reader/api/0/stream/contents/user/-/state/com.google/reading-list"

		var answer struct {
			Items        []shownItem
			Continuation string
		}
		w.json(listing+"?n=0", &answer)
		if len(answer.Items) != total {
			t.Fatalf("n=0 answered %d items, want %d", len(answer.Items), total)
		}
		for i, it := range answer.Items {
			if want := id(total - i); it.ID != want {
				t.Fatalf("item %d of n=0 = %s, want %s", i, it.ID, want)
			}
		}
		if want := strconv.FormatInt(1*second, 10); answer.Continuation != want {
			t.Errorf("continuation of n=0 = %q, want %q", answer.Continuation, want)
		}

		// The oldest first reads the chunks in the other direction.
		answer.Items, answer.Continuation = nil, ""
		w.json(listing+"?n=0&r=o", &answer)
		if len(answer.Items) != total || answer.Items[0].ID != id(1) || answer.Items[total-1].ID != id(total) {
			t.Fatalf("n=0 with r=o answered %d items, first %v", len(answer.Items), answer.Items)
		}
		if want := strconv.FormatInt(total*second, 10); answer.Continuation != want {
			t.Errorf("continuation of n=0 with r=o = %q, want %q", answer.Continuation, want)
		}

		// A bound of time keeps the entries it selects, across chunks too.
		answer.Items, answer.Continuation = nil, ""
		w.json(listing+"?n=0&ot=100", &answer)
		if selected := total - 99; len(answer.Items) != selected ||
			answer.Items[0].ID != id(total) || answer.Items[len(answer.Items)-1].ID != id(100) {
			t.Errorf("n=0 with ot answered %d items, from %v", len(answer.Items), answer.Items)
		}

		// A page ends inside a chunk and the next one starts at its last item.
		var first, next struct {
			Items        []shownItem
			Continuation string
		}
		w.json(listing+"?n=100", &first)
		if len(first.Items) != 100 || first.Items[0].ID != id(total) || first.Items[99].ID != id(total-99) {
			t.Fatalf("n=100 answered %d items", len(first.Items))
		}
		if want := strconv.FormatInt(int64(total-99)*second, 10); first.Continuation != want {
			t.Fatalf("continuation of n=100 = %q, want %q", first.Continuation, want)
		}
		w.json(listing+"?n=100&c="+first.Continuation, &next)
		if len(next.Items) != 100 || next.Items[0].ID != id(total-100) || next.Items[99].ID != id(total-199) {
			t.Fatalf("the page after %q answered %d items", first.Continuation, len(next.Items))
		}

		// The layout is the one FreshRSS writes: one item per line, the
		// opening and the closing of the list lines of their own.
		status, body := w.get(w.auth, listing+"?n=0")
		if status != http.StatusOK {
			t.Fatalf("n=0: status %d, body %q", status, body)
		}
		lines := strings.Split(body, "\n")
		if len(lines) != total+8 {
			t.Fatalf("n=0 answered %d lines, want %d:\n%s", len(lines), total+8, body)
		}
		if lines[0] != "{" || lines[1] != "\t\"id\": \""+stateReadingList+"\"," ||
			!strings.HasPrefix(lines[2], "\t\"updated\": ") || lines[3] != "\t\"items\": [" {
			t.Errorf("the opening of the answer:\n%s", strings.Join(lines[:4], "\n"))
		}
		for i, line := range lines[4 : 4+total] {
			// The comma that separates the items belongs to the line of the
			// item before the next one.
			if !json.Valid([]byte(strings.TrimSuffix(line, ","))) {
				t.Fatalf("item %d is not one line of JSON: %q", i, line)
			}
		}
		if lines[4+total] != "\t]," || !strings.HasPrefix(lines[5+total], "\t\"continuation\": \"") || lines[6+total] != "}" {
			t.Errorf("the closing of the answer:\n%s", strings.Join(lines[4+total:], "\n"))
		}
	})
}

// How an entry is shown when it lacks a title or a link, and how a feed
// without a name is called.
func TestItemFallbacks(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{URL: "https://www.example.org/feed?a=1", Priority: priorityMain})
		long := strings.Repeat("ж", 80)
		w.entries(w.alice,
			&store.Entry{ID: 1 * second, FeedID: f.ID, GUID: "https://example.org/?a=1&amp;b=2",
				Content: "<p>Short &amp; <b>sweet</b></p>", Authors: []string{"A & B", "C"}},
			&store.Entry{ID: 2 * second, FeedID: f.ID, GUID: "urn:x&lt;y", Content: " <p>" + long + "</p>", Link: "https://example.org/2"},
			&store.Entry{ID: 3 * second, FeedID: f.ID, GUID: "opaque&amp;id", Content: "<img src=\"x.png\">"})

		items := w.items(1*second, 2*second, 3*second)
		if len(items) != 3 {
			t.Fatalf("%d items, want 3", len(items))
		}
		third, second, first := items[0], items[1], items[2]
		// The text stands in for the title; the link falls back to an
		// identifier that is an address.
		if first.Title != "Short ＆ sweet" || first.Canonical[0].Href != "https://example.org/?a=1&b=2" || first.Author != "A ＆ B; C" {
			t.Errorf("first = title %q, link %q, author %q", first.Title, first.Canonical[0].Href, first.Author)
		}
		if want := strings.Repeat("ж", 75) + "…"; second.Title != want || second.Canonical[0].Href != "https://example.org/2" {
			t.Errorf("second = title %q, link %q; want the first 75 characters of the text and its own link", second.Title, second.Canonical[0].Href)
		}
		// No text either: the identifier; and no address to link to.
		if third.Title != "opaque＆id" || third.Canonical[0].Href != "" {
			t.Errorf("third = title %q, link %q; want the identifier and no link", third.Title, third.Canonical[0].Href)
		}
		if first.Origin.Title != "example.org／feed？a=1" {
			t.Errorf("name of a feed without one = %q, want its address without the scheme", first.Origin.Title)
		}
	})
}

// Attachments of an entry are listed and, unless the feed says otherwise,
// written out after its text.
func TestEnclosures(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{Priority: priorityMain})
		plain := w.feed(w.alice, &store.Feed{Priority: priorityMain, Attributes: []byte(`{"display_enclosures":false}`)})
		const attributes = `{"thumbnail":{"url":"https://example.org/thumb.jpg"},"enclosures":[
			{"url":"https://example.org/pic","medium":"image","title":"A picture","thumbnails":["https://example.org/small.jpg","ftp://x"]},
			{"url":"https://example.org/clip.mp4","type":"video/mp4","length":"1000","credit":["Ann","Bob"],"description":"one\ntwo"},
			{"url":"https://example.org/doc.pdf","type":"application/pdf","medium":"document","credit":"Carl"},
			{"url":"https://example.org/inline.png"},
			{"url":"/relative.png"},
			{"url":"https://example.org/bare.png","length":0}]}`
		const text = `<p><img src="https://example.org/inline.png"></p>`
		const legacyText = `<p>text</p><div class="enclosure"><p class="enclosure-content">` +
			`<audio src="https://example.org/a.mp3" data-type="audio/mpeg" data-length="5"></audio></p></div>` +
			`<div class="enclosure"><p class="enclosure-content"><img src="https://example.org/b.png"></p></div>`
		w.entries(w.alice,
			&store.Entry{ID: 1 * second, FeedID: f.ID, Title: "with", Content: text, Attributes: []byte(attributes)},
			&store.Entry{ID: 2 * second, FeedID: plain.ID, Title: "without", Content: text, Attributes: []byte(attributes)},
			// As FreshRSS before 1.20.1 stored attachments: in the text only.
			&store.Entry{ID: 3 * second, FeedID: f.ID, Title: "legacy", Content: legacyText})
		// The same after it was cleaned, as an import and the migration of
		// the texts leave it.
		cleaned := sanitize.HTML(legacyText, "", nil)
		if !strings.Contains(cleaned, `data-sanitized-class="enclosure-content"`) {
			t.Fatalf("cleaning left the text as %s", cleaned)
		}
		w.entries(w.alice, &store.Entry{ID: 4 * second, FeedID: f.ID, Title: "legacy, cleaned", Content: cleaned})

		items := w.items(1*second, 2*second, 3*second, 4*second)
		legacyCleaned, legacy, without, with := items[0], items[1], items[2], items[3]

		wantContent := text +
			"<figure class=\"enclosure\">\n\t<p class=\"enclosure-content\">\n\t\t<img class=\"enclosure-thumbnail\" src=\"https://example.org/thumb.jpg\" alt=\"\" />\n\t</p>\n</figure>" +
			"\n<figure class=\"enclosure\"><p><img class=\"enclosure-thumbnail\" src=\"https://example.org/small.jpg\" alt=\"\" title=\"A picture\" /></p>" +
			"<p class=\"enclosure-content\"><img src=\"https://example.org/pic\" alt=\"\" title=\"A picture\" /></p></figure>\n" +
			"\n<figure class=\"enclosure\"><p class=\"enclosure-content\"><video preload=\"none\" src=\"https://example.org/clip.mp4\" data-length=\"1000\" data-type=\"video/mp4\" controls=\"controls\" title=\"\"></video>" +
			" <a download=\"\" href=\"https://example.org/clip.mp4\">💾</a></p><p class=\"enclosure-credits\">© Ann</p><p class=\"enclosure-credits\">© Bob</p>" +
			"<figcaption class=\"enclosure-description\">one<br />\ntwo</figcaption></figure>\n" +
			"\n<figure class=\"enclosure\"><p class=\"enclosure-content\"><a download=\"\" href=\"https://example.org/doc.pdf\" data-type=\"application/pdf\" data-medium=\"document\" title=\"\">💾</a></p>" +
			"<p class=\"enclosure-credits\">© Carl</p></figure>\n" +
			"\n<figure class=\"enclosure\"><p class=\"enclosure-content\"><img src=\"https://example.org/bare.png\" alt=\"\" title=\"\" /></p></figure>\n"
		if with.Summary.Content != wantContent {
			t.Errorf("text with attachments =\n%q\nwant\n%q", with.Summary.Content, wantContent)
		}
		if without.Summary.Content != text {
			t.Errorf("text of a feed that hides attachments = %q, want the text alone", without.Summary.Content)
		}
		wantList := []map[string]any{
			{"href": "https://example.org/pic", "type": "image"},
			{"href": "https://example.org/clip.mp4", "type": "video/mp4", "length": 1000.0},
			{"href": "https://example.org/doc.pdf", "type": "application/pdf"},
			{"href": "https://example.org/inline.png", "type": "image"},
			{"href": "/relative.png", "type": "image"},
			{"href": "https://example.org/bare.png", "type": "image"},
		}
		if !reflect.DeepEqual(with.Enclosure, wantList) || !reflect.DeepEqual(without.Enclosure, wantList) {
			t.Errorf("attachments = %v and %v, want %v", with.Enclosure, without.Enclosure, wantList)
		}
		wantLegacy := []map[string]any{
			{"href": "https://example.org/a.mp3", "type": "audio/mpeg", "length": 5.0},
			{"href": "https://example.org/b.png", "type": ""},
		}
		if !reflect.DeepEqual(legacy.Enclosure, wantLegacy) {
			t.Errorf("attachments written in the text = %v, want %v", legacy.Enclosure, wantLegacy)
		}
		if !reflect.DeepEqual(legacyCleaned.Enclosure, wantLegacy) {
			t.Errorf("attachments written in a text that was cleaned = %v, want %v", legacyCleaned.Enclosure, wantLegacy)
		}
	})
}

// A text too long for some clients is cut without splitting a character.
func TestLongContentIsCut(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{Priority: priorityMain})
		w.entries(w.alice, &store.Entry{ID: 1 * second, FeedID: f.ID, Title: "long", Content: "a" + strings.Repeat("ж", maxContent/2)})
		got := w.items(1 * second)[0].Summary.Content
		if len(got) != maxContent-1 || !utf8.ValidString(got) {
			t.Errorf("text is %d bytes (valid UTF-8: %v), want %d whole characters", len(got), utf8.ValidString(got), maxContent-1)
		}
	})
}

// R8: extensions see entries on their way out and are told what the user
// has read and starred.
func TestHooks(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{Priority: priorityMain})
		w.entries(w.alice,
			&store.Entry{ID: 1 * second, FeedID: f.ID, Title: "kept", IsRead: true},
			&store.Entry{ID: 2 * second, FeedID: f.ID, Title: "secret"},
			&store.Entry{ID: 3 * second, FeedID: f.ID, Title: "third"})
		var read []hooks.EntriesRead
		var starred []hooks.EntriesFavorite
		w.registry.EntryBeforeDisplay.Add(0, func(_ context.Context, e *store.Entry) (*store.Entry, bool) {
			shown := *e
			shown.Title = strings.ToUpper(e.Title)
			return &shown, e.Title != "secret"
		})
		w.registry.EntriesRead.Add(0, func(_ context.Context, e hooks.EntriesRead) bool { read = append(read, e); return false })
		w.registry.EntriesFavorite.Add(0, func(_ context.Context, e hooks.EntriesFavorite) bool { starred = append(starred, e); return false })

		var titles []string
		for _, it := range w.items(1*second, 2*second, 3*second) {
			titles = append(titles, it.Title)
		}
		if !reflect.DeepEqual(titles, []string{"THIRD", "KEPT"}) {
			t.Errorf("titles = %v, want the changed ones without the entry held back", titles)
		}
		// The page is cut after the entries are held back: the second page
		// starts with the last entry of the first.
		var page struct {
			Items        []shownItem
			Continuation string
		}
		w.json("/reader/api/0/stream/contents/"+stateReadingList+"?n=1", &page)
		if len(page.Items) != 1 || page.Items[0].Title != "THIRD" || page.Continuation != "3000000" {
			t.Errorf("first page = %+v", page)
		}

		// Entry 1 is read already: nothing changes, nobody is told.
		w.ok("/reader/api/0/edit-tag", "a="+stateRead+"&i=1000000")
		if len(read) != 0 {
			t.Errorf("EntriesRead after reading a read entry = %+v, want no call", read)
		}
		w.ok("/reader/api/0/edit-tag", "a="+stateRead+"&a="+stateStarred+"&i=1000000&i=3000000")
		w.ok("/reader/api/0/edit-tag", "r="+stateStarred+"&i=3000000")
		wantRead := []hooks.EntriesRead{{UserID: w.alice.ID, IDs: []int64{1 * second, 3 * second}, IsRead: true}}
		wantStarred := []hooks.EntriesFavorite{
			{UserID: w.alice.ID, IDs: []int64{1 * second, 3 * second}, IsFavorite: true},
			{UserID: w.alice.ID, IDs: []int64{3 * second}, IsFavorite: false},
		}
		if !reflect.DeepEqual(read, wantRead) || !reflect.DeepEqual(starred, wantStarred) {
			t.Errorf("EntriesRead = %+v, EntriesFavorite = %+v; want %+v and %+v", read, starred, wantRead, wantStarred)
		}
	})
}

// One user reaches nothing of another through identifiers they share.
func TestUsersAreApart(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		bob := w.user("bob", "")
		bobAuth := w.login("bob")
		mine := w.feed(w.alice, &store.Feed{Name: "Mine", Priority: priorityMain})
		theirs := w.feed(bob, &store.Feed{Name: "Theirs", Priority: priorityMain})
		w.entries(w.alice, &store.Entry{ID: 1 * second, FeedID: mine.ID, Title: "mine"})
		w.entries(bob, &store.Entry{ID: 1 * second, FeedID: theirs.ID, Title: "theirs"}, &store.Entry{ID: 2 * second, FeedID: theirs.ID, Title: "more"})

		if items := w.items(1*second, 2*second); len(items) != 1 || items[0].Title != "mine" {
			t.Errorf("items of alice = %+v, want her entry only", items)
		}
		w.ok("/reader/api/0/edit-tag", "a="+stateRead+"&a="+stateStarred+"&a=user/-/label/x&i=1000000&i=2000000")
		w.ok("/reader/api/0/mark-all-as-read", "s=feed/1")
		w.ok("/reader/api/0/subscription/edit", "ac=edit&s=feed/1&t=Renamed")
		for _, id := range []int64{1 * second, 2 * second} {
			e, err := w.db.EntryByID(context.Background(), bob.ID, id)
			if err != nil || e.IsRead || e.IsFavorite {
				t.Errorf("entry %d of bob = %+v, %v; want it untouched", id, e, err)
			}
		}
		if status, body := w.get(bobAuth, "/reader/api/0/tag/list?output=json"); status != http.StatusOK || strings.Contains(body, "label/x") {
			t.Errorf("tags of bob = %d %s, want none of alice's labels", status, body)
		}
		if f, err := w.db.FeedByID(context.Background(), bob.ID, theirs.ID); err != nil || f.Name != "Theirs" {
			t.Errorf("feed of bob = %+v, %v; want it untouched", f, err)
		}
		// A token is good for its user only.
		if status, _ := w.get("GoogleLogin auth=alice/"+strings.SplitN(bobAuth, "/", 2)[1], "/reader/api/0/token"); status != http.StatusUnauthorized {
			t.Errorf("token of bob under the name of alice: status %d, want 401", status)
		}
	})
}

func TestAccess(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		// A user FreshRSS has disabled, and one without an API password.
		w.user("carol", `{"enabled":false}`)
		carol := w.login("carol")
		if status, _ := w.get(carol, "/reader/api/0/token"); status != http.StatusUnauthorized {
			t.Errorf("token of a disabled user: status %d, want 401", status)
		}
		if err := w.db.CreateUser(ctx, &store.User{Name: "dave"}); err != nil {
			t.Fatal(err)
		}
		if status, _ := w.post("", "/accounts/ClientLogin", "Email=dave&Passwd="); status != http.StatusUnauthorized {
			t.Errorf("login without an API password: status %d, want 401", status)
		}
		// The token such a user would have depends on nothing secret but
		// the salt; it opens nothing, while the one ClientLogin hands out
		// to a user with a password does.
		salt, err := w.db.Salt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha1.Sum([]byte(salt + "dave"))
		if status, _ := w.get("GoogleLogin auth=dave/"+hex.EncodeToString(sum[:]), "/reader/api/0/token"); status != http.StatusUnauthorized {
			t.Errorf("token of a user without an API password: status %d, want 401", status)
		}
		if status, _ := w.get(w.auth, "/reader/api/0/token"); status != http.StatusOK {
			t.Errorf("token of a user with an API password: status %d, want 200", status)
		}

		// Every answer lets a web client of another origin read it and
		// keeps a browser from running it.
		req, err := http.NewRequest(http.MethodGet, w.server.URL+"/reader/api/0/token", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		for name, want := range map[string]string{
			"Access-Control-Allow-Origin":  "*",
			"Access-Control-Allow-Headers": "Authorization",
			"X-Content-Type-Options":       "nosniff",
			"Google-Bad-Token":             "true",
		} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
	})
}

func TestUnsubscribeBatchValidatesBeforeDeleting(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		other := w.user("bob", "")
		tests := []struct {
			name    string
			streams func(valid, foreign *store.Feed) []string
		}{
			{"unknown first", func(valid, _ *store.Feed) []string {
				return []string{"feed/999999", "feed/" + strconv.FormatInt(valid.ID, 10)}
			}},
			{"unknown last", func(valid, _ *store.Feed) []string {
				return []string{"feed/" + strconv.FormatInt(valid.ID, 10), "feed/999999"}
			}},
			{"non-feed first", func(valid, _ *store.Feed) []string {
				return []string{"user/-/label/missing", "feed/" + strconv.FormatInt(valid.ID, 10)}
			}},
			{"non-feed last", func(valid, _ *store.Feed) []string {
				return []string{"feed/" + strconv.FormatInt(valid.ID, 10), "user/-/label/missing"}
			}},
			{"foreign feed first", func(valid, foreign *store.Feed) []string {
				return []string{"feed/" + strconv.FormatInt(foreign.ID, 10), "feed/" + strconv.FormatInt(valid.ID, 10)}
			}},
			{"duplicate by id and URL", func(valid, _ *store.Feed) []string {
				return []string{"feed/" + strconv.FormatInt(valid.ID, 10), "feed/" + valid.URL}
			}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				feed := w.feed(w.alice, &store.Feed{Name: "Valid", Priority: priorityMain})
				foreign := w.feed(other, &store.Feed{Name: "Foreign", Priority: priorityMain})
				form := url.Values{"ac": {"unsubscribe"}}
				form["s"] = tt.streams(feed, foreign)
				status, body := w.post(w.auth, "/reader/api/0/subscription/edit", form.Encode())
				if status != http.StatusBadRequest {
					t.Fatalf("unsubscribe status = %d, body %q, want 400", status, body)
				}
				assertSubscriptionListed(t, w, feed.ID, true)
				if tt.name == "foreign feed first" {
					assertSubscriptionListedAs(t, w, w.login("bob"), foreign.ID, true)
				}
			})
		}

		t.Run("empty body stream does not fall back to query", func(t *testing.T) {
			feed := w.feed(w.alice, &store.Feed{Name: "Valid", Priority: priorityMain})
			id := strconv.FormatInt(feed.ID, 10)
			status, body := w.post(w.auth, "/reader/api/0/subscription/edit?s=feed/"+id, "ac=unsubscribe&s=feed/"+id+"&s=")
			if status != http.StatusBadRequest {
				t.Fatalf("unsubscribe status = %d, body %q, want 400", status, body)
			}
			assertSubscriptionListed(t, w, feed.ID, true)
		})

		t.Run("successful batch by ID and URL", func(t *testing.T) {
			byID := w.feed(w.alice, &store.Feed{Name: "ID", Priority: priorityMain})
			byURL := w.feed(w.alice, &store.Feed{Name: "URL", URL: "https://example.org/by-url", Priority: priorityMain})
			form := url.Values{"ac": {"unsubscribe"}, "s": {"feed/" + strconv.FormatInt(byID.ID, 10), "feed/" + byURL.URL}}
			if status, body := w.post(w.auth, "/reader/api/0/subscription/edit", form.Encode()); status != http.StatusOK {
				t.Fatalf("unsubscribe status = %d, body %q, want 200", status, body)
			}
			assertSubscriptionListed(t, w, byID.ID, false)
			assertSubscriptionListed(t, w, byURL.ID, false)
		})
	})
}

func assertSubscriptionListed(t *testing.T, w *world, feedID int64, want bool) {
	t.Helper()
	assertSubscriptionListedAs(t, w, w.auth, feedID, want)
}

func assertSubscriptionListedAs(t *testing.T, w *world, auth string, feedID int64, want bool) {
	t.Helper()
	var response struct {
		Subscriptions []struct {
			ID string `json:"id"`
		} `json:"subscriptions"`
	}
	status, body := w.get(auth, "/reader/api/0/subscription/list?output=json")
	if status != http.StatusOK {
		t.Fatalf("subscription list status = %d, body %q", status, body)
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatalf("subscription list: %v in %s", err, body)
	}
	wantID := "feed/" + strconv.FormatInt(feedID, 10)
	found := false
	for _, subscription := range response.Subscriptions {
		if subscription.ID == wantID {
			found = true
			break
		}
	}
	if found != want {
		if want {
			t.Errorf("subscription list does not contain %s", wantID)
		} else {
			t.Errorf("subscription list still contains %s", wantID)
		}
	}
}

// R13: the list of subscriptions names the icon of every feed at the public
// address of the server, or at the address of the request without one.
func TestIconAddresses(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		site := w.feed(w.alice, &store.Feed{Name: "A", URL: "https://example.org/feed", Website: "https://example.org/", Priority: priorityMain})
		custom := w.feed(w.alice, &store.Feed{Name: "B", Priority: priorityMain, Attributes: []byte(`{"customFavicon":true}`)})
		salt, err := w.db.Salt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var list struct {
			Subscriptions []struct{ IconURL string }
		}
		w.json("/reader/api/0/subscription/list?output=json", &list)
		want := []string{
			w.server.URL + "/favicon/" + favicon.Hash(salt, "https://example.org/"),
			w.server.URL + "/favicon/" + favicon.CustomHash(salt, w.alice.ID, custom.ID),
		}
		if len(list.Subscriptions) != 2 || list.Subscriptions[0].IconURL != want[0] || list.Subscriptions[1].IconURL != want[1] {
			t.Errorf("icons = %+v, want %v", list.Subscriptions, want)
		}
		if got := favicon.HashOf(salt, site); !strings.HasSuffix(want[0], got) {
			t.Errorf("HashOf = %q, not what the list names", got)
		}

		configured := New(Options{DB: w.db, Hooks: w.registry, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), BaseURL: "https://rss.example.net/sub"})
		req := httptest.NewRequest(http.MethodGet, "/reader/api/0/subscription/list?output=json", nil)
		req.Header.Set("Authorization", w.auth)
		rec := httptest.NewRecorder()
		configured.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), `"iconUrl":"https://rss.example.net/sub/favicon/`) {
			t.Errorf("with a public address configured: %s", rec.Body.String())
		}
	})
}

// A39: where the server hands out images, the text of an entry names them
// at the public address of the server.
func TestImagesThroughTheServer(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		f := w.feed(w.alice, &store.Feed{Name: "Feed", Priority: priorityMain})
		const text = `<p><img src="http://images.example/a.png" alt="a"/><img src="https://secure.example/b.png" alt="b"/></p>`
		w.entries(w.alice, &store.Entry{ID: 1 * second, FeedID: f.ID, Title: "entry", Content: text})
		salt, err := w.db.Salt(ctx)
		if err != nil {
			t.Fatal(err)
		}
		key := mediaproxy.Key(salt)

		contents := func(h http.Handler) string {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, "/reader/api/0/stream/contents/reading-list?output=json", nil)
			req.Header.Set("Authorization", w.auth)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			var list struct {
				Items []struct {
					Summary struct {
						Content string `json:"content"`
					} `json:"summary"`
				} `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Items) != 1 {
				t.Fatalf("stream contents: status %d, %v\n%s", rec.Code, err, rec.Body.String())
			}
			return list.Items[0].Summary.Content
		}
		log := slog.New(slog.NewTextHandler(io.Discard, nil))
		handing := New(Options{DB: w.db, Hooks: w.registry, Log: log, BaseURL: "https://rss.example.net/sub", MediaProxy: true})
		behind := func(target string) string { return mediaproxy.Address(key, "https://rss.example.net/sub", target) }

		// Out of the box: the images served over http.
		if got, want := contents(handing), `<p><img src="`+behind("http://images.example/a.png")+`" alt="a"/><img src="https://secure.example/b.png" alt="b"/></p>`; got != want {
			t.Errorf("the text by default:\n got %s\nwant %s", got, want)
		}
		system, _ := w.db.System(ctx)
		system.MediaProxy = mediaproxy.ModeAll
		if err := w.db.SetSystem(ctx, system); err != nil {
			t.Fatal(err)
		}
		if got := contents(handing); !strings.Contains(got, behind("https://secure.example/b.png")) || strings.Contains(got, "images.example") {
			t.Errorf("the text with every image behind the server: %s", got)
		}
		// A server that hands out no images leaves the text as it is stored.
		if got := contents(New(Options{DB: w.db, Hooks: w.registry, Log: log})); got != text {
			t.Errorf("the text from a server that hands out no images: %s", got)
		}
		system.MediaProxy = mediaproxy.ModeNone
		if err := w.db.SetSystem(ctx, system); err != nil {
			t.Fatal(err)
		}
		if got := contents(handing); got != text {
			t.Errorf("the text with the setting off: %s", got)
		}
	})
}

// Where freshgo does not follow FreshRSS 1.30.1, on purpose; see Decisions
// in docs/specs/greader-api.md. What FreshRSS does was observed on the
// reference installation.
func TestDepartures(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		f := w.feed(w.alice, &store.Feed{Name: "Feed", Priority: priorityMain})
		w.entries(w.alice, &store.Entry{ID: 1 * second, FeedID: f.ID, Title: "entry"})
		if err := w.db.CreateTag(ctx, &store.Tag{UserID: w.alice.ID, Name: "taken"}); err != nil {
			t.Fatal(err)
		}

		// FreshRSS creates the label "padded" and leaves the entry without it.
		w.ok("/reader/api/0/edit-tag", "a=user/-/label/%20padded%20&i=1000000")
		if got := w.items(1 * second)[0].Categories; !reflect.DeepEqual(got[len(got)-1:], []string{"user/-/label/padded"}) {
			t.Errorf("categories after adding a padded label = %v, want the label on the entry", got)
		}

		// FreshRSS keeps showing the default category under its own name.
		w.ok("/reader/api/0/rename-tag", "s=user/-/label/"+store.DefaultCategoryName+"&dest=user/-/label/Inbox")
		if status, body := w.get(w.auth, "/reader/api/0/tag/list?output=json"); status != http.StatusOK || !strings.Contains(body, `"user/-/label/Inbox"`) {
			t.Errorf("tags after renaming the default category = %s", body)
		}
		// It cannot be deleted, renamed or not.
		w.ok("/reader/api/0/disable-tag", "s=user/-/label/Inbox")
		if got := w.ids("n=10&s=user/-/label/Inbox"); !reflect.DeepEqual(got, []string{"1000000"}) {
			t.Errorf("default category after deleting it = %v, want it and its feed in place", got)
		}

		// FreshRSS answers 500 and moves nothing; the name belongs to a label.
		other := &store.Category{UserID: w.alice.ID, Name: "Other"}
		if err := w.db.CreateCategory(ctx, other); err != nil {
			t.Fatal(err)
		}
		w.ok("/reader/api/0/subscription/edit", "ac=edit&s=feed/1&a=user/-/label/Other")
		w.ok("/reader/api/0/subscription/edit", "ac=edit&s=feed/1&a=user/-/label/taken")
		if got, err := w.db.FeedByID(ctx, w.alice.ID, f.ID); err != nil || got.CategoryID != store.DefaultCategoryID {
			t.Errorf("feed moved to a category named like a label = %+v, %v; want it in the default category", got, err)
		}
	})
}

// clientLogin tries a password and returns the answer with its headers.
func (w *world) clientLogin(name, password string) (*http.Response, string) {
	w.t.Helper()
	resp, err := http.PostForm(w.server.URL+"/accounts/ClientLogin", url.Values{"Email": {name}, "Passwd": {password}})
	if err != nil {
		w.t.Fatalf("ClientLogin of %s: %v", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		w.t.Fatalf("ClientLogin of %s: %v", name, err)
	}
	return resp, string(body)
}

// fastest is the least of what a request takes, which the noise of the
// machine hardly touches.
func fastest(attempt func()) time.Duration {
	var best time.Duration
	for range 3 {
		start := time.Now()
		attempt()
		if took := time.Since(start); best == 0 || took < best {
			best = took
		}
	}
	return best
}

// A name nobody has is refused as slowly as a wrong password, so that the
// time of the answer does not tell which names exist.
func TestClientLoginRefusesAlike(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		unknown := fastest(func() {
			if resp, _ := w.clientLogin("nobody", "guess"); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("login with a name nobody has: status %d", resp.StatusCode)
			}
		})
		wrong := fastest(func() {
			if resp, _ := w.clientLogin("alice", "wrong"); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("login with a wrong password: status %d", resp.StatusCode)
			}
		})
		// The fixture hashes with the cheapest cost, as an installation
		// imported from FreshRSS may; a comparison against a hash of the
		// default cost is what a refusal that ignores the installation's
		// hashes would take.
		hash, err := bcrypt.GenerateFromPassword([]byte("some password"), bcrypt.DefaultCost)
		if err != nil {
			t.Fatal(err)
		}
		reference := fastest(func() { _ = bcrypt.CompareHashAndPassword(hash, []byte("guess")) })
		for name, took := range map[string]time.Duration{"a name nobody has": unknown, "a wrong password": wrong} {
			if took > reference/3 {
				t.Errorf("a refusal for %s took %s, where a hash of the default cost takes %s: the work of the installation's hashes was not done", name, took, reference)
			}
		}
	})
}

// A run of failures pauses the login for a name from an address, the right
// password included, and names nobody has are counted too.
func TestClientLoginIsGuarded(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		w.user("bob", "")
		for i := range authguard.FreeFailures {
			if resp, body := w.clientLogin("alice", "wrong"); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("failure %d: status %d, body %q", i+1, resp.StatusCode, body)
			}
		}
		resp, body := w.clientLogin("alice", "alice-password")
		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "31" || body != "Too Many Requests!" {
			t.Fatalf("login after %d failures: status %d, Retry-After %q, body %q; want 429, 31, %q",
				authguard.FreeFailures, resp.StatusCode, resp.Header.Get("Retry-After"), body, "Too Many Requests!")
		}
		// Another name is not held back.
		if resp, body := w.clientLogin("bob", "bob-password"); resp.StatusCode != http.StatusOK {
			t.Errorf("login of another user meanwhile: status %d, body %q", resp.StatusCode, body)
		}
		// A name nobody has is refused and counted like one that exists.
		for range authguard.FreeFailures {
			if resp, _ := w.clientLogin("nobody", "guess"); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("login with a name nobody has: status %d", resp.StatusCode)
			}
		}
		if resp, _ := w.clientLogin("nobody", "guess"); resp.StatusCode != http.StatusTooManyRequests {
			t.Errorf("guesses at a name nobody has were not counted: status %d", resp.StatusCode)
		}
		// Once the pause is over, the right password is let in.
		w.now.Add(int64(authguard.FirstPause + time.Second))
		if resp, body := w.clientLogin("alice", "alice-password"); resp.StatusCode != http.StatusOK {
			t.Errorf("login after the pause: status %d, body %q", resp.StatusCode, body)
		}
	})
}

// R15: an administrator turns the API off, and the limits of the
// installation hold for what clients add.
func TestSwitchAndLimits(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		ctx := context.Background()
		system := func(change func(*store.System)) {
			t.Helper()
			s, err := w.db.System(ctx)
			if err != nil {
				t.Fatal(err)
			}
			change(&s)
			if err := w.db.SetSystem(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
		system(func(s *store.System) { s.APIEnabled = false })
		for _, path := range []string{"/reader/api/0/tag/list?output=json", "/accounts/ClientLogin?Email=alice&Passwd=alice-password", "/api/greader.php/reader/api/0/token"} {
			if status, body := w.get(w.auth, path); status != http.StatusServiceUnavailable || body != "Service Unavailable!" {
				t.Errorf("GET %s with the API off: status %d, body %q", path, status, body)
			}
		}
		// Where addresses have to be confirmed, a user who has yet to
		// confirm theirs is let in nowhere, with the token they hold or a
		// new one; alice, the default user, and an administrator are.
		w.user("carol", `{"email_validation_token":"secret"}`)
		w.user("dave", `{"email_validation_token":"secret","is_admin":true}`)
		system(func(s *store.System) { s.APIEnabled = true })
		carol, dave := w.login("carol"), w.login("dave")
		err := w.db.UpdateUserSettings(ctx, w.alice.ID, func(settings map[string]json.RawMessage) error {
			settings["email_validation_token"] = json.RawMessage(`"secret"`)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		system(func(s *store.System) { s.ForceEmailValidation = true })
		for auth, want := range map[string]int{carol: http.StatusUnauthorized, dave: http.StatusOK, w.auth: http.StatusOK} {
			if status, _ := w.get(auth, "/reader/api/0/tag/list?output=json"); status != want {
				t.Errorf("a request of %s where addresses are confirmed: status %d, want %d", auth, status, want)
			}
		}
		if status, _ := w.post("", "/accounts/ClientLogin", "Email=carol&Passwd=carol-password"); status != http.StatusUnauthorized {
			t.Errorf("a login before confirming the address: status %d", status)
		}
		if status, _ := w.post("", "/accounts/ClientLogin", "Email=dave&Passwd=dave-password"); status != http.StatusOK {
			t.Errorf("a login of an administrator: status %d", status)
		}
		system(func(s *store.System) { s.ForceEmailValidation = false })
		if status, _ := w.get(carol, "/reader/api/0/tag/list?output=json"); status != http.StatusOK {
			t.Errorf("a request where addresses are not confirmed: status %d", status)
		}

		system(func(s *store.System) { s.APIEnabled, s.Limits.MaxCategories = true, 2 })
		if status, _ := w.get(w.auth, "/reader/api/0/tag/list?output=json"); status != http.StatusOK {
			t.Fatalf("the API switched on again: status %d", status)
		}

		// One category beside the default one is all alice may have: a feed
		// moved to one more goes to the default category.
		one := w.feed(w.alice, &store.Feed{URL: "http://one.example/feed", Name: "One"})
		two := w.feed(w.alice, &store.Feed{URL: "http://two.example/feed", Name: "Two"})
		_, token := w.get(w.auth, "/reader/api/0/token")
		move := func(f *store.Feed, category string) {
			t.Helper()
			form := url.Values{"ac": {"edit"}, "s": {"feed/" + strconv.FormatInt(f.ID, 10)}, "a": {"user/-/label/" + category}, "T": {strings.TrimSpace(token)}}
			if status, body := w.post(w.auth, "/reader/api/0/subscription/edit", form.Encode()); status != http.StatusOK {
				t.Fatalf("moving a feed: status %d, body %q", status, body)
			}
		}
		move(one, "First")
		move(two, "Second")
		categories, err := w.db.Categories(ctx, w.alice.ID)
		if err != nil {
			t.Fatal(err)
		}
		moved, _ := w.db.FeedByID(ctx, w.alice.ID, one.ID)
		kept, _ := w.db.FeedByID(ctx, w.alice.ID, two.ID)
		if len(categories) != 2 || moved.CategoryID == store.DefaultCategoryID || kept.CategoryID != store.DefaultCategoryID {
			t.Errorf("%d categories; the first feed is in %d, the second in %d", len(categories), moved.CategoryID, kept.CategoryID)
		}
	})
}

// The two listings a client synchronises with, on the library the comparison
// with FreshRSS was measured on: 84 feeds and 6023 entries of about 6 KB,
// one in 107 unread. Run by `make bench`.
func BenchmarkListings(b *testing.B) {
	ctx := context.Background()
	e := storetest.Engines()[0]
	driver, dsn := e.New(b)
	db, err := store.Open(ctx, driver, dsn)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	hash, err := bcrypt.GenerateFromPassword([]byte("alice-password"), bcrypt.MinCost)
	if err != nil {
		b.Fatal(err)
	}
	u := &store.User{Name: "alice", APIPasswordHash: string(hash)}
	if err := db.CreateUser(ctx, u); err != nil {
		b.Fatal(err)
	}
	feeds := make([]*store.Feed, 84)
	for i := range feeds {
		feeds[i] = &store.Feed{UserID: u.ID, URL: fmt.Sprintf("https://example.org/%d", i), Name: fmt.Sprintf("Feed %d", i), Priority: priorityMain}
		if err := db.CreateFeed(ctx, feeds[i]); err != nil {
			b.Fatal(err)
		}
	}
	text := strings.Repeat(`<p>Сегодня вышла новая версия, <a href="https://example.org/a?x=1&amp;y=2">подробности</a> — "в статье".</p>`+
		`<p>The quick brown fox jumps over the lazy dog; <img src="https://example.org/i.png" alt=""/> and more text here.</p>`+"\n", 22)
	entries := make([]*store.Entry, 6023)
	for i := range entries {
		address := fmt.Sprintf("https://example.org/e/%d", i)
		entries[i] = &store.Entry{
			FeedID: feeds[i%len(feeds)].ID, GUID: address, Title: fmt.Sprintf("Entry %d", i), Authors: []string{"Somebody"},
			Content: text, Link: address, Published: 1_760_000_000 + int64(i), IsRead: i%107 != 0, Tags: []string{"news", "go"},
		}
	}
	if err := db.InsertEntries(ctx, u.ID, entries); err != nil {
		b.Fatal(err)
	}
	client, err := fetch.New(fetch.Options{Allowlist: []string{"*"}})
	if err != nil {
		b.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	registry := &hooks.Registry{}
	h := New(Options{DB: db, Refresher: refresh.New(db, client, registry, log), Hooks: registry, Log: log})
	secret, err := h.authToken(ctx, u)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct{ name, path string }{
		{"contents of 50 entries", "/reader/api/0/stream/contents/user/-/state/com.google/reading-list?output=json&n=50"},
		{"unread identifiers", "/reader/api/0/stream/items/ids?output=json&s=user/-/state/com.google/reading-list&xt=user/-/state/com.google/read&n=1000"},
		// What a client asks to learn what is new since it last asked: nothing here.
		{"contents since a moment ago", "/reader/api/0/stream/contents/user/-/state/com.google/reading-list?output=json&n=50&ot=" + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)},
		{"contents since long ago", "/reader/api/0/stream/contents/user/-/state/com.google/reading-list?output=json&n=50&ot=1"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				req := httptest.NewRequest(http.MethodGet, tc.path, nil)
				req.Header.Set("Authorization", "GoogleLogin auth=alice/"+secret)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
			}
		})
	}
}
