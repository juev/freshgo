package greader

import (
	"fmt"
	"math"
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"github.com/juev/freshgo/internal/store"
)

func TestListingContinuationSkipsOnlyTheCursor(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{Name: "Feed", Priority: priorityMain})
		w.entries(w.alice,
			&store.Entry{ID: second, FeedID: f.ID, Title: "one"},
			&store.Entry{ID: 2 * second, FeedID: f.ID, Title: "two"},
			&store.Entry{ID: 3 * second, FeedID: f.ID, Title: "three"})

		for _, tc := range []struct {
			name       string
			ascending  bool
			endpoint   string
			cursor     string
			wantNextID string
		}{
			{"contents newest first", false, "/reader/api/0/stream/contents/" + stateReadingList, "3000000", itemPrefix + fmt.Sprintf("%016x", 2*second)},
			{"contents oldest first", true, "/reader/api/0/stream/contents/" + stateReadingList, "1000000", itemPrefix + fmt.Sprintf("%016x", 2*second)},
			{"ids newest first", false, "/reader/api/0/stream/items/ids", "3000000", "2000000"},
			{"ids oldest first", true, "/reader/api/0/stream/items/ids", "1000000", "2000000"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := ""
				if tc.ascending {
					r = "&r=o"
				}
				if tc.endpoint == "/reader/api/0/stream/items/ids" {
					first := w.ids("s=" + stateReadingList + "&n=1&xt=" + stateRead + r)
					if len(first) != 1 || first[0] != tc.cursor {
						t.Fatalf("first page = %v, want [%s]", first, tc.cursor)
					}
					w.ok("/reader/api/0/edit-tag", "a="+stateRead+"&i="+tc.cursor)
					got := w.ids("s=" + stateReadingList + "&n=1&xt=" + stateRead + "&c=" + tc.cursor + r)
					if !reflect.DeepEqual(got, []string{tc.wantNextID}) {
						t.Fatalf("continued ids = %v, want [%s]", got, tc.wantNextID)
					}
					w.ok("/reader/api/0/edit-tag", "r="+stateRead+"&i="+tc.cursor)
					return
				}

				var first struct {
					Items []shownItem
				}
				w.json(tc.endpoint+"?n=1&xt="+stateRead+r, &first)
				wantCursor := itemPrefix + fmt.Sprintf("%016x", 3*second)
				if tc.ascending {
					wantCursor = itemPrefix + fmt.Sprintf("%016x", second)
				}
				if len(first.Items) != 1 || first.Items[0].ID != wantCursor {
					t.Fatalf("first page = %+v, want item %s", first.Items, wantCursor)
				}
				cursor := tc.cursor
				w.ok("/reader/api/0/edit-tag", "a="+stateRead+"&i="+cursor)
				var next struct {
					Items []shownItem
				}
				w.json(tc.endpoint+"?n=1&xt="+stateRead+"&c="+cursor+r, &next)
				if len(next.Items) != 1 {
					t.Fatalf("continued contents = %+v", next.Items)
				}
				want := itemPrefix + fmt.Sprintf("%016x", 2*second)
				if next.Items[0].ID != want {
					t.Fatalf("continued contents ID = %s, want %s", next.Items[0].ID, want)
				}
				w.ok("/reader/api/0/edit-tag", "r="+stateRead+"&i="+cursor)
			})
		}
	})
}

func TestListingContinuationBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		query     url.Values
		ascending bool
		from      int64
		empty     bool
	}{
		{"oldest cursor descending", url.Values{"c": {"1"}}, false, 1, true},
		{"maximum cursor ascending", url.Values{"c": {strconv.FormatInt(math.MaxInt64, 10)}, "r": {"o"}}, true, math.MaxInt64, true},
		{"oldest cursor ascending", url.Values{"c": {"1"}, "r": {"o"}}, true, 2, false},
		{"maximum cursor descending", url.Values{"c": {strconv.FormatInt(math.MaxInt64, 10)}}, false, math.MaxInt64 - 1, false},
		{"overflowing cursor is ignored", url.Values{"c": {"9223372036854775808"}, "r": {"o"}}, true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &request{query: tc.query}
			p := q.page(streamReadingList, "")
			if p.query.From != tc.from || p.empty != tc.empty || p.query.Ascending != tc.ascending {
				t.Fatalf("page = %+v, want from %d, empty %v, ascending %v", p, tc.from, tc.empty, tc.ascending)
			}
		})
	}
}

func TestListingContinuationWithUnlimitedPage(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{Name: "Feed", Priority: priorityMain})
		w.entries(w.alice,
			&store.Entry{ID: second, FeedID: f.ID, Title: "one"},
			&store.Entry{ID: 2 * second, FeedID: f.ID, Title: "two"},
			&store.Entry{ID: 3 * second, FeedID: f.ID, Title: "three"})
		got := w.ids("s=" + stateReadingList + "&n=0&c=2000000")
		if !reflect.DeepEqual(got, []string{"1000000"}) {
			t.Fatalf("unlimited page after cursor = %v, want [1000000]", got)
		}
		var answer struct {
			Items []shownItem
		}
		w.json("/reader/api/0/stream/contents/"+stateReadingList+"?n=0&c=2000000", &answer)
		if len(answer.Items) != 1 || answer.Items[0].ID != itemPrefix+fmt.Sprintf("%016x", second) {
			t.Fatalf("unlimited contents after cursor = %+v", answer.Items)
		}
	})
}

func TestStatesCombineReadAndFavorite(t *testing.T) {
	read, favorite := states(stateStarred, stateRead)
	if read == nil || *read || favorite == nil || !*favorite {
		t.Fatalf("states(starred, read) = (%v, %v), want unread and favorite", read, favorite)
	}
	read, favorite = states(stateRead, stateRead)
	if read != nil || favorite != nil {
		t.Fatalf("contradictory read filters = (%v, %v), want no filters", read, favorite)
	}
	read, favorite = states("", stateStarred)
	if read != nil || favorite == nil || *favorite {
		t.Fatalf("exclude starred = (%v, %v), want only unstarred", read, favorite)
	}
}

func TestFavoriteFiltersCombineWithReadFilters(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		f := w.feed(w.alice, &store.Feed{Name: "Feed", Priority: priorityMain})
		w.entries(w.alice,
			&store.Entry{ID: second, FeedID: f.ID, Title: "unread", IsRead: false},
			&store.Entry{ID: 2 * second, FeedID: f.ID, Title: "read", IsRead: true},
			&store.Entry{ID: 3 * second, FeedID: f.ID, Title: "read and starred", IsRead: true, IsFavorite: true},
			&store.Entry{ID: 4 * second, FeedID: f.ID, Title: "unread and starred", IsRead: false, IsFavorite: true})

		for _, tc := range []struct {
			query string
			want  []string
		}{
			{"xt=" + stateStarred, []string{"2000000", "1000000"}},
			{"it=" + stateUnread + "&xt=" + stateStarred, []string{"1000000"}},
			{"it=" + stateStarred + "&xt=" + stateRead, []string{"4000000"}},
		} {
			got := w.ids("s=" + stateReadingList + "&" + tc.query)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ids for %q = %v, want %v", tc.query, got, tc.want)
			}
		}
	})
}
