package refresh

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/juev/freshgo/internal/store"
)

func TestRefreshKeepsLegacyEntryWhenPublicationDateBecomesParseable(t *testing.T) {
	eachEngine(t, func(t *testing.T, w *world) {
		u := w.user("alice", `{"timezone":"UTC"}`)
		f := w.feed(u, "/dates", func(f *store.Feed) {
			f.Attributes = json.RawMessage(`{"unicityCriteria":"sha1:link_published","unicityCriteriaForced":true}`)
		})
		w.serveBody("/dates", rssType, rss("Blog", item{
			guid: "source-guid", title: "Same", link: "https://example.org/same", body: "Same content",
		}))
		if st := w.runOne(); st.Failed != 0 || st.NewEntries != 1 {
			t.Fatalf("initial refresh stats %+v", st)
		}
		entries := w.entries(f)
		if len(entries) != 1 || entries[0].ID == 0 {
			t.Fatalf("initial entries %+v, want one stored entry with an ID", entries)
		}
		legacy := entries[0]
		if _, err := w.db.SetEntriesRead(context.Background(), u.ID, []int64{legacy.ID}, true, 1); err != nil {
			t.Fatal(err)
		}

		w.serveBody("/dates", rssType, rss("Blog",
			item{guid: "source-guid", title: "Same", link: "https://example.org/same", date: "Jan. 4, 2016, 1:37 p.m.", body: "Same content"},
			item{guid: "new-guid", title: "New", link: "https://example.org/new", date: "Jan. 4, 2016, 1:37 p.m.", body: "New content"},
		))
		w.clock = w.clock.Add(2 * time.Hour)
		if st := w.runOne(); st.Failed != 0 || st.NewEntries != 1 {
			t.Fatalf("dated refresh stats %+v, want one new entry", st)
		}

		entries = w.entries(f)
		if len(entries) != 2 {
			t.Fatalf("dated refresh stored %d entries, want 2: %+v", len(entries), entries)
		}
		var kept, added *store.Entry
		for _, e := range entries {
			switch e.Link {
			case "https://example.org/same":
				kept = e
			case "https://example.org/new":
				added = e
			}
		}
		if kept == nil || kept.ID != legacy.ID || kept.GUID != legacy.GUID || !kept.IsRead {
			t.Fatalf("updated legacy entry = %+v, want ID %d, GUID %q, read", kept, legacy.ID, legacy.GUID)
		}
		if added == nil || added.Published != 1451914620 {
			t.Fatalf("new dated entry = %+v, want published 1451914620", added)
		}

		w.serveBody("/dates", rssType, rss("Blog",
			item{title: "Same", link: "https://example.org/same", body: "Same content"},
			item{title: "Same", link: "https://example.org/same", date: "Jan. 4, 2016, 1:37 p.m.", body: "Same content"},
		))
		w.clock = w.clock.Add(2 * time.Hour)
		if st := w.runOne(); st.Failed != 0 || st.NewEntries != 1 {
			t.Fatalf("refresh with two distinct GUIDs stats %+v, want one new entry", st)
		}
	})
}
