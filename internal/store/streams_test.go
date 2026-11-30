package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/juev/freshgo/internal/config"
)

// library is two users with feeds of every priority, entries in every state
// and labels, the same for both users except for the titles.
type library struct {
	alice, bob *User
}

// Entry identifiers of the library: seconds 1000 to 1006 in microseconds.
const (
	e1 int64 = 1000_000_000 + iota*1_000_000
	e2
	e3
	e4
	e5
	e6
	e7
)

func newLibrary(t *testing.T, s *Store) library {
	t.Helper()
	ctx := context.Background()
	lib := library{alice: mustUser(t, s, "alice"), bob: mustUser(t, s, "bob")}
	for _, u := range []*User{lib.alice, lib.bob} {
		news := &Category{UserID: u.ID, ID: 2, Name: "News"}
		if err := s.CreateCategory(ctx, news); err != nil {
			t.Fatal(err)
		}
		// Feeds 1 to 4: important and main in News, shown in its category
		// only and hidden in the default category.
		for i, f := range []*Feed{
			{CategoryID: 2, Priority: 20}, {CategoryID: 2, Priority: 10}, {Priority: 0}, {Priority: -10},
		} {
			f.UserID, f.URL = u.ID, "https://example.org/"+string(rune('a'+i))
			if err := s.CreateFeed(ctx, f); err != nil {
				t.Fatal(err)
			}
		}
		entries := []*Entry{
			{ID: e1, FeedID: 1, GUID: "1", IsRead: true},
			{ID: e2, FeedID: 1, GUID: "2", IsFavorite: true},
			{ID: e3, FeedID: 2, GUID: "3", IsRead: true, IsFavorite: true, LastModified: 2000},
			{ID: e4, FeedID: 2, GUID: "4"},
			{ID: e5, FeedID: 3, GUID: "5"},
			{ID: e6, FeedID: 4, GUID: "6", IsFavorite: true},
			{ID: e7, FeedID: 3, GUID: "7", IsRead: true},
		}
		if err := s.InsertEntries(ctx, u.ID, entries); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"later", "work"} {
			if err := s.CreateTag(ctx, &Tag{UserID: u.ID, Name: name}); err != nil {
				t.Fatal(err)
			}
		}
		// Label 1 on entries 2 and 3, label 2 on entry 3; in this order.
		for _, pair := range [][2]int64{{2, e3}, {1, e3}, {1, e2}} {
			if err := s.TagEntry(ctx, u.ID, pair[0], pair[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	return lib
}

func intPtr(v int) *int    { return &v }
func boolPtr(v bool) *bool { return &v }

func TestListEntries(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		for name, tc := range map[string]struct {
			q    EntryQuery
			want []int64
		}{
			"everything, newest first": {EntryQuery{}, []int64{e7, e6, e5, e4, e3, e2, e1}},
			"oldest first":             {EntryQuery{Ascending: true}, []int64{e1, e2, e3, e4, e5, e6, e7}},
			"a feed":                   {EntryQuery{Set: EntrySet{FeedID: 2}}, []int64{e4, e3}},
			"a category":               {EntryQuery{Set: EntrySet{CategoryID: 2}}, []int64{e4, e3, e2, e1}},
			"a category without its important feeds": {
				EntryQuery{Set: EntrySet{CategoryID: 2, BelowPriority: intPtr(20)}}, []int64{e4, e3}},
			"a label":                    {EntryQuery{Set: EntrySet{LabelID: 1}}, []int64{e3, e2}},
			"feeds shown somewhere":      {EntryQuery{Set: EntrySet{MinPriority: intPtr(0)}}, []int64{e7, e5, e4, e3, e2, e1}},
			"the main stream":            {EntryQuery{Set: EntrySet{MinPriority: intPtr(10)}}, []int64{e4, e3, e2, e1}},
			"starred outside the hidden": {EntryQuery{Set: EntrySet{MinPriority: intPtr(-9), OnlyFavorite: true}}, []int64{e3, e2}},
			"starred":                    {EntryQuery{Favorite: boolPtr(true)}, []int64{e6, e3, e2}},
			"not starred":                {EntryQuery{Favorite: boolPtr(false)}, []int64{e7, e5, e4, e1}},
			"read":                       {EntryQuery{Read: boolPtr(true)}, []int64{e7, e3, e1}},
			"unread of a feed":           {EntryQuery{Set: EntrySet{FeedID: 1}, Read: boolPtr(false)}, []int64{e2}},
			"a page":                     {EntryQuery{Limit: 2}, []int64{e7, e6}},
			"the next page":              {EntryQuery{From: e6, Limit: 3}, []int64{e6, e5, e4}},
			"the next page, oldest first": {
				EntryQuery{Ascending: true, From: e6, Limit: 3}, []int64{e6, e7}},
			// Added at second 1004 or later, or changed by the feed since.
			"since":           {EntryQuery{Since: 1004}, []int64{e7, e6, e5, e3}},
			"until":           {EntryQuery{Until: 1002}, []int64{e2, e1}},
			"since and until": {EntryQuery{Since: 1006, Until: 1001}, []int64{e7, e3, e2, e1}},
			"a page since":    {EntryQuery{Since: 1004, Limit: 2}, []int64{e7, e6}},
			"the next page since, oldest first": {
				EntryQuery{Since: 1004, Ascending: true, From: e5, Limit: 2}, []int64{e5, e6}},
			"unread of a label until": {EntryQuery{Set: EntrySet{LabelID: 1}, Read: boolPtr(false), Until: 1002}, []int64{e2}},
			"an unknown feed":         {EntryQuery{Set: EntrySet{FeedID: 99}}, nil},
		} {
			entries, err := s.ListEntries(ctx, lib.alice.ID, tc.q)
			if err != nil {
				t.Fatalf("%s: ListEntries: %v", name, err)
			}
			var got []int64
			for _, e := range entries {
				got = append(got, e.ID)
				if e.UserID != lib.alice.ID || e.GUID == "" {
					t.Errorf("%s: entry %+v is not a whole entry of the user", name, e)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s: ListEntries = %v, want %v", name, got, tc.want)
			}
			ids, err := s.ListEntryIDs(ctx, lib.alice.ID, tc.q)
			if err != nil || !reflect.DeepEqual(ids, tc.want) {
				t.Errorf("%s: ListEntryIDs = %v, %v; want %v", name, ids, err, tc.want)
			}
		}
	})
}

func TestEntriesByIDs(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		ids := func(entries []*Entry) []int64 {
			var out []int64
			for _, e := range entries {
				out = append(out, e.ID)
			}
			return out
		}
		got, err := s.EntriesByIDs(ctx, lib.alice.ID, []int64{e2, 12345, e5, e2, e1}, false)
		if err != nil || !reflect.DeepEqual(ids(got), []int64{e5, e2, e1}) {
			t.Errorf("EntriesByIDs = %v, %v; want the known ones once, newest first", ids(got), err)
		}
		got, err = s.EntriesByIDs(ctx, lib.alice.ID, []int64{e5, e1}, true)
		if err != nil || !reflect.DeepEqual(ids(got), []int64{e1, e5}) {
			t.Errorf("EntriesByIDs ascending = %v, %v", ids(got), err)
		}
		// More identifiers than one statement takes.
		many := make([]int64, 0, 1200)
		for i := range 1199 {
			many = append(many, int64(i+1))
		}
		many = append(many, e4)
		got, err = s.EntriesByIDs(ctx, lib.alice.ID, many, false)
		if err != nil || !reflect.DeepEqual(ids(got), []int64{e4}) {
			t.Errorf("EntriesByIDs of 1200 identifiers = %v, %v; want the one that exists", ids(got), err)
		}
		if got, err := s.EntriesByIDs(ctx, lib.alice.ID, nil, false); err != nil || got != nil {
			t.Errorf("EntriesByIDs of nothing = %v, %v", got, err)
		}

		labels, err := s.EntryLabels(ctx, lib.alice.ID, []int64{e1, e2, e3, 12345})
		want := map[int64][]string{e2: {"later"}, e3: {"later", "work"}}
		if err != nil || !reflect.DeepEqual(labels, want) {
			t.Errorf("EntryLabels = %v, %v; want %v", labels, err, want)
		}
	})
}

func TestMarkEntries(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		entry := func(u *User, id int64) *Entry {
			t.Helper()
			e, err := s.EntryByID(ctx, u.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			return e
		}

		// Entry 1 is read already: only entry 2 changes and is stamped.
		changed, err := s.SetEntriesRead(ctx, lib.alice.ID, []int64{e1, e2, 12345}, true, 77)
		if slices.Sort(changed); err != nil || !reflect.DeepEqual(changed, []int64{e2}) {
			t.Errorf("SetEntriesRead = %v, %v; want entry 2 changed", changed, err)
		}
		if got := entry(lib.alice, e1); !got.IsRead || got.LastUserModified != 0 {
			t.Errorf("entry 1 = read %v, changed by the user at %d; want read and untouched", got.IsRead, got.LastUserModified)
		}
		if got := entry(lib.alice, e2); !got.IsRead || got.LastUserModified != 77 {
			t.Errorf("entry 2 = read %v, changed by the user at %d; want read at 77", got.IsRead, got.LastUserModified)
		}
		if changed, err := s.SetEntriesRead(ctx, lib.alice.ID, []int64{e1, e2}, false, 78); err != nil || len(changed) != 2 {
			t.Errorf("SetEntriesRead(unread) = %v, %v; want 2", changed, err)
		}

		// Starring stamps every entry, changed or not.
		if err := s.SetEntriesFavorite(ctx, lib.alice.ID, []int64{e1, e2}, true, 80); err != nil {
			t.Fatal(err)
		}
		for _, id := range []int64{e1, e2} {
			if got := entry(lib.alice, id); !got.IsFavorite || got.LastUserModified != 80 {
				t.Errorf("entry %d = starred %v at %d; want starred at 80", id, got.IsFavorite, got.LastUserModified)
			}
		}
		if err := s.SetEntriesFavorite(ctx, lib.alice.ID, []int64{e2}, false, 81); err != nil {
			t.Fatal(err)
		}
		if got := entry(lib.alice, e2); got.IsFavorite {
			t.Error("entry 2 is still starred")
		}
		// The other user has entries with the same identifiers.
		if got := entry(lib.bob, e2); got.IsRead || !got.IsFavorite || got.LastUserModified != 0 {
			t.Errorf("entry 2 of the other user changed: %+v", got)
		}
	})
}

func TestMarkSetRead(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		unread := func(u *User) []int64 {
			t.Helper()
			ids, err := s.ListEntryIDs(ctx, u.ID, EntryQuery{Read: boolPtr(false), Ascending: true})
			if err != nil {
				t.Fatal(err)
			}
			return ids
		}
		// Unread at the start: entries 2, 4, 5 and 6.
		for _, step := range []struct {
			name    string
			set     EntrySet
			maxID   int64
			changed []int64
			left    []int64
		}{
			{"a feed up to an entry", EntrySet{FeedID: 2}, e3, nil, []int64{e2, e4, e5, e6}},
			{"a category without its important feeds", EntrySet{CategoryID: 2, MinPriority: intPtr(0), BelowPriority: intPtr(20)}, e7, []int64{e4}, []int64{e2, e5, e6}},
			{"a label", EntrySet{LabelID: 1}, e7, []int64{e2}, []int64{e5, e6}},
			{"everything shown up to an entry", EntrySet{MinPriority: intPtr(-9)}, e4, nil, []int64{e5, e6}},
			{"everything shown", EntrySet{MinPriority: intPtr(-9)}, e7, []int64{e5}, []int64{e6}},
			{"everything", EntrySet{}, e7, []int64{e6}, nil},
		} {
			changed, err := s.MarkSetRead(ctx, lib.alice.ID, step.set, step.maxID, 90)
			if slices.Sort(changed); err != nil || !reflect.DeepEqual(changed, step.changed) {
				t.Errorf("%s: MarkSetRead = %v, %v; want %v", step.name, changed, err, step.changed)
			}
			if got := unread(lib.alice); !reflect.DeepEqual(got, step.left) {
				t.Errorf("%s: unread = %v, want %v", step.name, got, step.left)
			}
		}
		if e, err := s.EntryByID(ctx, lib.alice.ID, e4); err != nil || e.LastUserModified != 90 {
			t.Errorf("entry 4: changed by the user at %d, %v; want 90", e.LastUserModified, err)
		}
		if got := unread(lib.bob); !reflect.DeepEqual(got, []int64{e2, e4, e5, e6}) {
			t.Errorf("unread of the other user = %v, want it untouched", got)
		}
	})
}

func TestCounts(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		feeds, err := s.FeedCounts(ctx, lib.alice.ID)
		wantFeeds := map[int64]Counts{1: {1, e2}, 2: {1, e4}, 3: {1, e7}, 4: {1, e6}}
		if err != nil || !reflect.DeepEqual(feeds, wantFeeds) {
			t.Errorf("FeedCounts = %v, %v; want %v", feeds, err, wantFeeds)
		}
		// A label on no entry has no counts.
		if err := s.CreateTag(ctx, &Tag{UserID: lib.alice.ID, Name: "empty"}); err != nil {
			t.Fatal(err)
		}
		labels, err := s.LabelCounts(ctx, lib.alice.ID)
		wantLabels := map[int64]Counts{1: {1, e3}, 2: {0, e3}}
		if err != nil || !reflect.DeepEqual(labels, wantLabels) {
			t.Errorf("LabelCounts = %v, %v; want %v", labels, err, wantLabels)
		}
		// The numbers of unread entries alone: the same, and a feed without an
		// unread entry is not named.
		want := map[int64]int{1: 1, 2: 1, 3: 1, 4: 1}
		if unread, err := s.UnreadByFeed(ctx, lib.alice.ID); err != nil || !reflect.DeepEqual(unread, want) {
			t.Errorf("UnreadByFeed = %v, %v; want %v", unread, err, want)
		}
		if _, err := s.SetEntriesRead(ctx, lib.alice.ID, []int64{e2, e5}, true, 5000); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetEntriesRead(ctx, lib.alice.ID, []int64{e1}, false, 5000); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SetEntriesRead(ctx, lib.alice.ID, []int64{e3}, false, 5000); err != nil {
			t.Fatal(err)
		}
		want = map[int64]int{1: 1, 2: 2, 4: 1}
		if unread, err := s.UnreadByFeed(ctx, lib.alice.ID); err != nil || !reflect.DeepEqual(unread, want) {
			t.Errorf("UnreadByFeed after reading = %v, %v; want %v", unread, err, want)
		}
		if unread, err := s.UnreadByFeed(ctx, lib.bob.ID); err != nil || !reflect.DeepEqual(unread, map[int64]int{1: 1, 2: 1, 3: 1, 4: 1}) {
			t.Errorf("UnreadByFeed of another user = %v, %v; want it as it was", unread, err)
		}
		if s.driver == config.DriverSQLite {
			rows, err := s.query(ctx, `EXPLAIN QUERY PLAN `+unreadByFeed, lib.alice.ID)
			if err != nil {
				t.Fatal(err)
			}
			steps, err := collect(rows, func(sc scanner) (string, error) {
				var (
					id, parent, unused int
					detail             string
				)
				return detail, sc.Scan(&id, &parent, &unused, &detail)
			})
			if err != nil {
				t.Fatal(err)
			}
			if plan := strings.Join(steps, "\n"); !strings.Contains(plan, "entries_feed_read_index (user_id=? AND feed_id=? AND is_read=?)") {
				t.Errorf("the unread entries are not looked up feed by feed:\n%s", plan)
			}
		}
	})
}

func TestLabels(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		alice := lib.alice.ID
		labelled := func(u *User, tagID int64) []int64 {
			t.Helper()
			ids, err := s.ListEntryIDs(ctx, u.ID, EntryQuery{Set: EntrySet{LabelID: tagID}, Ascending: true})
			if err != nil {
				t.Fatal(err)
			}
			return ids
		}

		// An entry that does not exist gets no label; one that has it keeps it.
		if err := s.TagEntries(ctx, alice, 2, []int64{e1, e3, 12345}); err != nil {
			t.Fatalf("TagEntries: %v", err)
		}
		if got := labelled(lib.alice, 2); !reflect.DeepEqual(got, []int64{e1, e3}) {
			t.Errorf("label 2 after TagEntries = %v, want entries 1 and 3", got)
		}
		if err := s.UntagEntries(ctx, alice, 2, []int64{e3, e5, 12345}); err != nil {
			t.Fatalf("UntagEntries: %v", err)
		}
		if got := labelled(lib.alice, 2); !reflect.DeepEqual(got, []int64{e1}) {
			t.Errorf("label 2 after UntagEntries = %v, want entry 1", got)
		}

		if err := s.RenameTag(ctx, alice, 2, "later"); !errors.Is(err, ErrConflict) {
			t.Errorf("RenameTag to the name of a label: error = %v, want ErrConflict", err)
		}
		if err := s.RenameTag(ctx, alice, 2, "News"); !errors.Is(err, ErrConflict) {
			t.Errorf("RenameTag to the name of a category: error = %v, want ErrConflict", err)
		}
		if err := s.RenameTag(ctx, alice, 99, "other"); !errors.Is(err, ErrNotFound) {
			t.Errorf("RenameTag of a missing label: error = %v, want ErrNotFound", err)
		}
		if err := s.RenameTag(ctx, alice, 2, "play"); err != nil {
			t.Fatalf("RenameTag: %v", err)
		}
		if err := s.DeleteTag(ctx, alice, 1); err != nil {
			t.Fatalf("DeleteTag: %v", err)
		}
		tags, err := s.Tags(ctx, alice)
		if err != nil || len(tags) != 1 || tags[0].ID != 2 || tags[0].Name != "play" {
			t.Errorf("Tags = %+v, %v; want only label 2 called play", tags, err)
		}
		if labels, err := s.EntryLabels(ctx, alice, []int64{e1, e2, e3}); err != nil || !reflect.DeepEqual(labels, map[int64][]string{e1: {"play"}}) {
			t.Errorf("EntryLabels after the deletion = %v, %v", labels, err)
		}
		if got := labelled(lib.bob, 1); !reflect.DeepEqual(got, []int64{e2, e3}) {
			t.Errorf("label 1 of the other user = %v, want it untouched", got)
		}
	})
}

func TestCategoriesAndLabelsShareNames(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		alice := lib.alice.ID
		if err := s.CreateCategory(ctx, &Category{UserID: alice, Name: "later"}); !errors.Is(err, ErrConflict) {
			t.Errorf("CreateCategory with the name of a label: error = %v, want ErrConflict", err)
		}
		if err := s.UpdateCategory(ctx, &Category{UserID: alice, ID: 2, Name: "work"}); !errors.Is(err, ErrConflict) {
			t.Errorf("UpdateCategory to the name of a label: error = %v, want ErrConflict", err)
		}
		if err := s.UpdateCategory(ctx, &Category{UserID: alice, ID: 2, Name: DefaultCategoryName}); !errors.Is(err, ErrConflict) {
			t.Errorf("UpdateCategory to the name of a category: error = %v, want ErrConflict", err)
		}
		if err := s.UpdateCategory(ctx, &Category{UserID: alice, ID: 2, Name: "News"}); err != nil {
			t.Errorf("UpdateCategory keeping the name: %v", err)
		}
	})
}

// A category and a label given one name at once: one of them gets it, the
// other ErrConflict, however the two transactions interleave.
func TestCategoriesAndLabelsShareNamesAtOnce(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		alice := mustUser(t, s, "alice").ID
		ways := []struct {
			name          string
			category, tag func(name string) error
		}{
			{"create both", func(name string) error {
				return s.CreateCategory(ctx, &Category{UserID: alice, Name: name})
			}, func(name string) error {
				return s.CreateTag(ctx, &Tag{UserID: alice, Name: name})
			}},
			{"rename the category", nil, func(name string) error {
				return s.CreateTag(ctx, &Tag{UserID: alice, Name: name})
			}},
			{"rename the label", func(name string) error {
				return s.CreateCategory(ctx, &Category{UserID: alice, Name: name})
			}, nil},
		}
		const rounds = 30
		for _, way := range ways {
			t.Run(way.name, func(t *testing.T) {
				for i := range rounds {
					name := fmt.Sprintf("%s %d", way.name, i)
					category, tag := way.category, way.tag
					if category == nil {
						c := &Category{UserID: alice, Name: name + " before"}
						if err := s.CreateCategory(ctx, c); err != nil {
							t.Fatal(err)
						}
						category = func(name string) error {
							c.Name = name
							return s.UpdateCategory(ctx, c)
						}
					}
					if tag == nil {
						l := &Tag{UserID: alice, Name: name + " before"}
						if err := s.CreateTag(ctx, l); err != nil {
							t.Fatal(err)
						}
						tag = func(name string) error { return s.RenameTag(ctx, alice, l.ID, name) }
					}
					var (
						start = make(chan struct{})
						errs  [2]error
						wg    sync.WaitGroup
					)
					for j, give := range []func(string) error{category, tag} {
						wg.Go(func() {
							<-start
							errs[j] = give(name)
						})
					}
					close(start)
					wg.Wait()
					conflicts := 0
					for _, err := range errs {
						switch {
						case errors.Is(err, ErrConflict):
							conflicts++
						case err != nil:
							t.Fatalf("round %d: %v", i, err)
						}
					}
					if conflicts != 1 {
						t.Fatalf("round %d: category: %v, label: %v; want exactly one ErrConflict", i, errs[0], errs[1])
					}
				}
			})
		}
	})
}

func TestDeleteCategoryAndFeed(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		alice := lib.alice.ID

		if err := s.DeleteCategory(ctx, alice, 2); err != nil {
			t.Fatalf("DeleteCategory: %v", err)
		}
		if err := s.DeleteCategory(ctx, alice, DefaultCategoryID); err != nil {
			t.Fatalf("DeleteCategory of the default category: %v", err)
		}
		categories, err := s.Categories(ctx, alice)
		if err != nil || len(categories) != 1 || categories[0].ID != DefaultCategoryID {
			t.Errorf("Categories = %+v, %v; want only the default one", categories, err)
		}
		feeds, err := s.Feeds(ctx, alice)
		if err != nil || len(feeds) != 4 {
			t.Fatalf("Feeds = %d, %v; want all 4 kept", len(feeds), err)
		}
		for _, f := range feeds {
			if f.CategoryID != DefaultCategoryID {
				t.Errorf("feed %d is in category %d, want the default one", f.ID, f.CategoryID)
			}
		}

		if err := s.DeleteFeed(ctx, alice, 2); err != nil {
			t.Fatalf("DeleteFeed: %v", err)
		}
		if err := s.DeleteFeed(ctx, alice, 2); !errors.Is(err, ErrNotFound) {
			t.Errorf("DeleteFeed twice: error = %v, want ErrNotFound", err)
		}
		ids, err := s.ListEntryIDs(ctx, alice, EntryQuery{Ascending: true})
		if err != nil || !reflect.DeepEqual(ids, []int64{e1, e2, e5, e6, e7}) {
			t.Errorf("entries after DeleteFeed = %v, %v; want those of the other feeds", ids, err)
		}
		if labels, err := s.EntryLabels(ctx, alice, []int64{e2, e3}); err != nil || !reflect.DeepEqual(labels, map[int64][]string{e2: {"later"}}) {
			t.Errorf("labels after DeleteFeed = %v, %v; want those of entry 3 gone", labels, err)
		}
		if n, err := s.CountEntries(ctx, lib.bob.ID); err != nil || n != 7 {
			t.Errorf("entries of the other user = %d, %v; want 7", n, err)
		}
	})
}

func TestSalt(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		first, err := s.Salt(ctx)
		if err != nil || len(first) != 64 {
			t.Fatalf("Salt = %q, %v; want 64 hexadecimal digits", first, err)
		}
		if again, err := s.Salt(ctx); err != nil || again != first {
			t.Errorf("Salt again = %q, %v; want the same %q", again, err, first)
		}
		if err := s.SetSetting(ctx, SettingSalt, "imported"); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Salt(ctx); err != nil || got != "imported" {
			t.Errorf("Salt after an import = %q, %v; want the imported one", got, err)
		}
	})
}

func TestWebSubSubscriptions(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		alice, bob := mustUser(t, s, "alice"), mustUser(t, s, "bob")
		first := &Feed{UserID: alice.ID, URL: "https://example.org/1", WebSubTopic: "https://example.org/feed", WebSubHub: "https://hub.example/"}
		second := &Feed{UserID: alice.ID, URL: "https://example.org/2", WebSubTopic: "https://example.org/other", WebSubHub: "https://hub.example/"}
		third := &Feed{UserID: bob.ID, URL: "https://example.org/3", WebSubTopic: "https://example.org/feed", WebSubHub: "https://hub.example/"}
		for _, f := range []*Feed{first, second, third} {
			if err := s.CreateFeed(ctx, f); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.WebSubByFeed(ctx, alice.ID, first.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("WebSubByFeed(unset) error = %v, want ErrNotFound", err)
		}
		if _, err := s.WebSubByKey(ctx, "k1"); !errors.Is(err, ErrNotFound) {
			t.Errorf("WebSubByKey(unset) error = %v, want ErrNotFound", err)
		}

		want := &WebSub{UserID: alice.ID, FeedID: first.ID, Topic: "https://example.org/feed",
			Hub: "https://hub.example/", Key: "k1", Secret: "s1", LeaseStart: 5, Error: true}
		if err := s.PutWebSub(ctx, want); err != nil {
			t.Fatalf("PutWebSub: %v", err)
		}
		for name, get := range map[string]func() (*WebSub, error){
			"feed": func() (*WebSub, error) { return s.WebSubByFeed(ctx, want.UserID, want.FeedID) },
			"key":  func() (*WebSub, error) { return s.WebSubByKey(ctx, want.Key) },
		} {
			if got, err := get(); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("by %s = %+v, %v; want %+v", name, got, err, want)
			}
		}

		// Another hub and key replace the subscription of the same feed.
		moved := *want
		moved.Hub, moved.Key, moved.Secret = "https://hub2.example/", "k2", "s2"
		moved.LeaseStart, moved.LeaseEnd, moved.Error = 6, 99, false
		if err := s.PutWebSub(ctx, &moved); err != nil {
			t.Fatal(err)
		}
		if got, err := s.WebSubByFeed(ctx, moved.UserID, moved.FeedID); err != nil || !reflect.DeepEqual(got, &moved) {
			t.Errorf("the replaced subscription = %+v, %v; want %+v", got, err, &moved)
		}
		if _, err := s.WebSubByKey(ctx, "k1"); !errors.Is(err, ErrNotFound) {
			t.Errorf("the old key still leads to a subscription: %v", err)
		}

		// A second feed gets a subscription of its own; the first is untouched.
		other := &WebSub{UserID: alice.ID, FeedID: second.ID, Topic: second.WebSubTopic,
			Hub: "https://hub.example/", Key: "k3", Secret: "s3"}
		if err := s.PutWebSub(ctx, other); err != nil {
			t.Fatal(err)
		}
		// A key leads to one subscription, whoever asks for it.
		if err := s.PutWebSub(ctx, &WebSub{UserID: bob.ID, FeedID: third.ID, Topic: third.WebSubTopic,
			Hub: "https://hub.example/", Key: "k3", Secret: "s"}); !errors.Is(err, ErrConflict) {
			t.Errorf("PutWebSub with a taken key: error = %v, want ErrConflict", err)
		}
		all, err := s.WebSubsOfUser(ctx, alice.ID)
		if err != nil || len(all) != 2 || all[0].FeedID != first.ID || all[1].FeedID != second.ID {
			t.Errorf("WebSubsOfUser = %+v, %v; want the two by feed", all, err)
		}
		if all, err := s.WebSubsOfUser(ctx, bob.ID); err != nil || len(all) != 0 {
			t.Errorf("WebSubsOfUser of a user without subscriptions = %+v, %v; want none", all, err)
		}

		if err := s.DeleteWebSub(ctx, other.UserID, other.FeedID); err != nil {
			t.Fatal(err)
		}
		if all, err := s.WebSubsOfUser(ctx, alice.ID); err != nil || len(all) != 1 {
			t.Errorf("WebSubsOfUser after a deletion = %+v, %v; want one", all, err)
		}
		// Deleting a feed takes its subscription with it.
		if err := s.DeleteFeed(ctx, first.UserID, first.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WebSubByFeed(ctx, first.UserID, first.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("the subscription of a deleted feed: error = %v, want ErrNotFound", err)
		}
		if all, err := s.WebSubsOfUser(ctx, alice.ID); err != nil || len(all) != 0 {
			t.Errorf("WebSubsOfUser after the feed was deleted = %+v, %v; want none", all, err)
		}
	})
}

func TestDeleteUser(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		alice, bob := lib.alice.ID, lib.bob.ID
		if err := s.SetCustomIcon(ctx, alice, 1, CustomIcon{Hash: "a1", Content: []byte("icon")}); err != nil {
			t.Fatal(err)
		}

		if err := s.DeleteUser(ctx, alice); err != nil {
			t.Fatalf("DeleteUser: %v", err)
		}
		if err := s.DeleteUser(ctx, alice); !errors.Is(err, ErrNotFound) {
			t.Errorf("DeleteUser twice: error = %v, want ErrNotFound", err)
		}
		if _, err := s.UserByName(ctx, "alice"); !errors.Is(err, ErrNotFound) {
			t.Errorf("UserByName after DeleteUser: error = %v, want ErrNotFound", err)
		}
		if icon, err := s.CustomIconByHash(ctx, "a1"); !errors.Is(err, ErrNotFound) {
			t.Errorf("custom icon after DeleteUser = %+v, %v; want ErrNotFound", icon, err)
		}
		// Nothing of the user is left for a namesake to inherit.
		again := mustUser(t, s, "alice")
		if n, err := s.CountEntries(ctx, again.ID); err != nil || n != 0 {
			t.Errorf("entries of a new user with the name = %d, %v; want 0", n, err)
		}
		if feeds, err := s.Feeds(ctx, again.ID); err != nil || len(feeds) != 0 {
			t.Errorf("feeds of a new user with the name = %d, %v; want 0", len(feeds), err)
		}
		if tags, err := s.Tags(ctx, again.ID); err != nil || len(tags) != 0 {
			t.Errorf("labels of a new user with the name = %d, %v; want 0", len(tags), err)
		}

		if n, err := s.CountEntries(ctx, bob); err != nil || n != 7 {
			t.Errorf("entries of the other user = %d, %v; want 7", n, err)
		}
		if feeds, err := s.Feeds(ctx, bob); err != nil || len(feeds) != 4 {
			t.Errorf("feeds of the other user = %d, %v; want 4", len(feeds), err)
		}
		if labels, err := s.EntryLabels(ctx, bob, []int64{e2, e3}); err != nil || len(labels) != 2 {
			t.Errorf("labels of the other user = %v, %v; want those of two entries", labels, err)
		}
	})
}

func TestSetAPIPasswordHash(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		alice, bob := mustUser(t, s, "alice"), mustUser(t, s, "bob")
		if err := s.SetAPIPasswordHash(ctx, alice.ID, "$2a$10$hash", FeverKeyDigest("alice", "secret")); err != nil {
			t.Fatalf("SetAPIPasswordHash: %v", err)
		}
		if got, err := s.UserByName(ctx, "alice"); err != nil || got.APIPasswordHash != "$2a$10$hash" || got.FeverKeyDigest != FeverKeyDigest("alice", "secret") {
			t.Errorf("alice = %+v, %v; want the new hash", got, err)
		}
		if got, err := s.UserByName(ctx, "bob"); err != nil || got.APIPasswordHash != "" {
			t.Errorf("bob = %+v, %v; want no hash", got, err)
		}
		if got, err := s.UserByFeverKey(ctx, FeverKey("alice", "secret")); err != nil || got.Name != "alice" {
			t.Errorf("UserByFeverKey = %+v, %v; want alice", got, err)
		}
		if err := s.SetAPIPasswordHash(ctx, alice.ID, "$2a$10$other", FeverKeyDigest("alice", "other")); err != nil {
			t.Fatal(err)
		}
		// Bob has no key, and an empty key is nobody's.
		for _, key := range []string{FeverKey("alice", "secret"), "", FeverKey("bob", "")} {
			if got, err := s.UserByFeverKey(ctx, key); !errors.Is(err, ErrNotFound) {
				t.Errorf("UserByFeverKey(%q) = %+v, %v; want ErrNotFound", key, got, err)
			}
		}
		if err := s.SetAPIPasswordHash(ctx, bob.ID+100, "x", ""); !errors.Is(err, ErrNotFound) {
			t.Errorf("SetAPIPasswordHash(unknown user) error = %v, want ErrNotFound", err)
		}
	})
}

func TestValidUserName(t *testing.T) {
	for name, want := range map[string]bool{
		"alice": true, "a": true, "_x": true, "a.b@c-d": true, strings.Repeat("a", 39): true,
		"": false, "_": false, ".a": false, "a/b": false, "a b": false, "алиса": false, strings.Repeat("a", 40): false,
	} {
		if got := ValidUserName(name); got != want {
			t.Errorf("ValidUserName(%q) = %v, want %v", name, got, want)
		}
	}
}

// The listings by state are answered from the indexes on the state: SQLite
// walked the primary key and opened every row of the user for the flag,
// which is stored behind the text of the entry.
func TestStateListingsUseTheirIndex(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		if s.driver != config.DriverSQLite {
			t.Skip("the plan is read as SQLite words it")
		}
		lib := newLibrary(t, s)
		unread, shown := false, 0
		for _, tc := range []struct {
			name  string
			query EntryQuery
			index string
			// whole asks for the entries instead of their identifiers.
			whole bool
		}{
			{"unread", EntryQuery{Set: EntrySet{MinPriority: &shown}, Read: &unread, Limit: 1000}, "entries_read_index", false},
			{"unread since", EntryQuery{Read: &unread, Since: 1, Limit: 1000}, "entries_state_index", false},
			{"starred", EntryQuery{Set: EntrySet{MinPriority: &shown, OnlyFavorite: true}, Limit: 1000}, "entries_favorite_index", false},
			{"since", EntryQuery{Set: EntrySet{MinPriority: &shown}, Since: 1, Limit: 1000}, "entries_state_index", false},
			{"until", EntryQuery{Set: EntrySet{MinPriority: &shown}, Until: 1, Limit: 1000}, "entries_state_index", false},
			// Whole entries within bounds of time: found in the index, and
			// no row is opened that is not listed.
			{"entries since", EntryQuery{Set: EntrySet{MinPriority: &shown}, Since: 1, Limit: 50}, "entries_state_index", true},
			{"entries until", EntryQuery{Until: 1, Limit: 50}, "entries_state_index", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				query, args := tc.query.sql(lib.alice.ID, `id`)
				if tc.whole {
					query, args = tc.query.entries(lib.alice.ID)
				}
				rows, err := s.query(context.Background(), `EXPLAIN QUERY PLAN `+query, args...)
				if err != nil {
					t.Fatal(err)
				}
				steps, err := collect(rows, func(sc scanner) (string, error) {
					var (
						id, parent, unused int
						detail             string
					)
					return detail, sc.Scan(&id, &parent, &unused, &detail)
				})
				if err != nil {
					t.Fatal(err)
				}
				plan := strings.Join(steps, "\n")
				if !strings.Contains(plan, "SEARCH entries USING INDEX "+tc.index) && !strings.Contains(plan, "SEARCH entries USING COVERING INDEX "+tc.index) {
					t.Errorf("the plan does not search %s:\n%s", tc.index, plan)
				}
				// The bounds are read from the index alone: a search that goes
				// on to the rows reads the text of every entry of the user.
				if tc.whole && !strings.Contains(plan, "SEARCH entries USING COVERING INDEX "+tc.index) {
					t.Errorf("the plan opens the rows to look at the bounds:\n%s", plan)
				}
				if strings.Contains(plan, "TEMP B-TREE") {
					t.Errorf("the plan sorts:\n%s", plan)
				}
			})
		}
	})
}

// The texts of entries are rewritten for every user, batch after batch,
// and nothing else of an entry changes.
func TestRewriteEntryTexts(t *testing.T) {
	eachEngine(t, func(t *testing.T, s *Store) {
		ctx := context.Background()
		lib := newLibrary(t, s)
		// More than one batch for alice, so that the pages have to follow on.
		many := make([]*Entry, 2*textBatch+7)
		for i := range many {
			many[i] = &Entry{FeedID: 1, GUID: "many" + strconv.Itoa(i), Content: "old", LastModified: 77, Hash: []byte{1, 2}, IsRead: i%2 == 0}
		}
		if err := s.InsertEntries(ctx, lib.alice.ID, many); err != nil {
			t.Fatal(err)
		}
		before, err := s.EntryByID(ctx, lib.bob.ID, e3)
		if err != nil {
			t.Fatal(err)
		}

		seen := 0
		rewrite := func(content string, attributes []byte, link string) (string, []byte, bool) {
			seen++
			if content != "old" {
				return content, attributes, false
			}
			return "new", []byte(`{"was":"old"}`), true
		}
		changed, err := s.RewriteEntryTexts(ctx, rewrite)
		if err != nil {
			t.Fatal(err)
		}
		if changed != len(many) || seen != len(many)+14 {
			t.Errorf("changed %d of %d entries seen; want %d of %d", changed, seen, len(many), len(many)+14)
		}
		for _, id := range []int64{many[0].ID, many[textBatch].ID, many[len(many)-1].ID} {
			e, err := s.EntryByID(ctx, lib.alice.ID, id)
			if err != nil {
				t.Fatal(err)
			}
			var attrs map[string]string
			_ = json.Unmarshal(e.Attributes, &attrs)
			if e.Content != "new" || attrs["was"] != "old" {
				t.Errorf("entry %d: content %q, attributes %s", id, e.Content, e.Attributes)
			}
			if e.LastModified != 77 || !bytes.Equal(e.Hash, []byte{1, 2}) || e.GUID == "" {
				t.Errorf("entry %d lost what was not to change: %+v", id, e)
			}
		}
		after, err := s.EntryByID(ctx, lib.bob.ID, e3)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("an entry that was not to change did:\n got %+v\nwant %+v", after, before)
		}
		if again, err := s.RewriteEntryTexts(ctx, rewrite); err != nil || again != 0 {
			t.Errorf("a second pass changed %d entries (%v)", again, err)
		}
	})
}
