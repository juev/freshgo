package refresh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juev/freshgo/internal/feed"
	"github.com/juev/freshgo/internal/fetch"
	"github.com/juev/freshgo/internal/hooks"
	"github.com/juev/freshgo/internal/scrape"
	"github.com/juev/freshgo/internal/store"
	"github.com/juev/freshgo/internal/websub"
)

// forceFeedSuffix on a feed address tells FreshRSS to read the document as a
// feed whatever it looks like. It is not part of the address to request.
const forceFeedSuffix = "#force_feed"

// result is what the refresh of one feed stored.
type result struct {
	added, updated int
	// inserted are the new entries, as stored.
	inserted []*store.Entry
	// unchanged says the server answered that the feed is as it was.
	unchanged bool
}

// update is a stored entry the feed has changed, together with the state it
// was in when the change was noticed.
type update struct {
	entry  *store.Entry
	before store.EntryState
}

// refreshFeed fetches one feed and stores what it brought. An error means
// the feed is now marked as failing, unless the context was cancelled.
func (r *Refresher) refreshFeed(ctx context.Context, j *job, f *store.Feed) (result, error) {
	now := r.now().Unix()

	params, err := fetch.FeedParams(f.HTTPAuth, f.Attributes)
	if err != nil {
		return result{}, r.fail(ctx, j, f, now, err)
	}
	req := fetch.Request{
		URL:          strings.TrimSuffix(f.URL, forceFeedSuffix),
		Accept:       accept(f.Kind),
		ETag:         f.HTTPETag,
		LastModified: f.HTTPLastModified,
		Params:       params,
	}
	r.hooks.FetchBefore.Call(ctx, hooks.Fetch{Feed: f, Request: &req})
	resp, err := r.client.Fetch(ctx, req)
	if err != nil {
		return result{}, r.fail(ctx, j, f, now, err)
	}

	if resp.NotModified {
		err := r.storeUnchanged(ctx, j, f, resp, now)
		r.refreshIcon(ctx, f, err)
		return result{unchanged: err == nil}, err
	}
	res, err := r.storeFetched(ctx, j, f, params, resp, now, false)
	r.refreshIcon(ctx, f, err)
	return res, err
}

// refreshIcon looks after the icon of a feed whose refresh ended with err.
func (r *Refresher) refreshIcon(ctx context.Context, f *store.Feed, err error) {
	if r.Icons == nil || err != nil {
		return
	}
	// The refresh may have learnt the site of the feed, where the icon is.
	if fresh, err := r.db.FeedByID(ctx, f.UserID, f.ID); err == nil {
		r.Icons.Refresh(ctx, fresh)
	}
}

// storeFetched reads the document a feed answered with and stores what it
// brought. An error means the feed is now marked as failing, unless the
// context was cancelled.
//
// pushed says the document came from a WebSub hub instead: it lists only
// what is new, so nothing is concluded about the entries it leaves out, the
// feed does not count as polled, and a document that cannot be read is an
// error of the push, not of the feed.
func (r *Refresher) storeFetched(ctx context.Context, j *job, f *store.Feed, params fetch.Params, resp *fetch.Response, now int64, pushed bool) (result, error) {
	doc, err := parse(j, f, resp)
	if err != nil {
		if pushed {
			return result{}, err
		}
		return result{}, r.fail(ctx, j, f, now, err)
	}
	// The topic to be pushed about and the hub that pushes, when the feed
	// names a hub and itself.
	topic, hub := "", ""
	if !pushed {
		topic, hub = announced(doc, resp)
	}
	attrs := readAttributes(f.Attributes)
	criteria, _ := get[string](attrs, "unicityCriteria")
	if legacy, _ := get[bool](attrs, "hasBadGuids"); legacy {
		criteria = "link"
	}
	forced, _ := get[bool](attrs, "unicityCriteriaForced")
	used, invalid := doc.AssignGUIDs(criteria, forced)
	if invalid > 0 {
		r.log.Warn("feed has entries without a usable identifier", "user", j.user.Name, "feed", f.ID,
			"url", fetch.DiagnosticURL(f.URL), "entries", invalid, "criteria", used)
	}
	r.hooks.ParseAfter.Call(ctx, hooks.Parsed{Feed: f, Document: doc})

	// Entries that repeat a GUID within the document are dropped: the first
	// one, which is the last in the document, stands.
	var (
		guids         = make([]string, 0, len(doc.Items))
		entries       = make([]*store.Entry, 0, len(doc.Items))
		listed        = map[string]bool{}
		previousGUIDs map[int]string
		previousCount map[string]int
	)
	for _, it := range doc.Items {
		if listed[it.GUID] {
			continue
		}
		listed[it.GUID] = true
		guids = append(guids, it.GUID)
		entries = append(entries, entryFromItem(it, f, now))
		if previous := it.PreviousDateGUID(used); previous != "" && previous != it.GUID {
			if previousGUIDs == nil {
				previousGUIDs = map[int]string{}
				previousCount = map[string]int{}
			}
			previousGUIDs[len(entries)-1] = previous
			previousCount[previous]++
		}
	}

	// What is new and what has changed is decided, and the handlers run,
	// before the transaction: a handler may take its time.
	lookups := guids
	if len(previousGUIDs) != 0 {
		lookups = slices.Clone(guids)
		for i, previous := range previousGUIDs {
			if previousCount[previous] != 1 || listed[previous] {
				delete(previousGUIDs, i)
				continue
			}
			lookups = append(lookups, previous)
		}
	}
	states, err := r.db.EntryStates(ctx, f.UserID, f.ID, lookups)
	if err != nil {
		return result{}, err
	}
	// Reuse the prior GUID only for an unambiguous match of the feed content.
	// Two items can share a prior GUID when both dates used to be missing.
	for i, previous := range previousGUIDs {
		e := entries[i]
		if _, exists := states[e.GUID]; exists {
			continue
		}
		if st, exists := states[previous]; exists && bytes.Equal(st.Hash, e.Hash) {
			e.GUID, guids[i] = previous, previous
		}
	}
	for _, e := range entries {
		if e.Published <= 1 {
			// Only new entries without a date use the time of the refresh.
			if st, exists := states[e.GUID]; exists {
				e.Published = st.Published
			} else {
				e.Published = now
			}
		}
	}
	markUnread, ok := get[bool](attrs, "mark_updated_article_unread")
	if !ok {
		markUnread = j.conf.markUpdatedUnread
	}
	// The text of new and changed entries is completed first: it may take a
	// request per entry, and what follows looks at the completed text.
	if completion := r.completion(j, f, attrs, params); !completion.off() {
		for _, e := range entries {
			if st, exists := states[e.GUID]; !exists || entryChanged(e, st) {
				r.complete(ctx, j, f, completion, e, now)
			}
		}
		if ctx.Err() != nil {
			return result{}, ctx.Err()
		}
	}
	uponReception, ok := get[bool](attrs, "read_upon_reception")
	if !ok {
		uponReception = j.conf.readUponReception
	}
	// The titles and identifiers that make a new entry read are looked up
	// only when there is a new entry to compare.
	var known repeats
	if slices.ContainsFunc(guids, func(guid string) bool { _, exists := states[guid]; return !exists }) {
		var lock *sync.Mutex
		if known, lock, err = r.loadRepeats(ctx, j, f, attrs); err != nil {
			return result{}, err
		}
		if lock != nil {
			defer lock.Unlock()
		}
	}
	feedRules := r.rules(j, attrs["filters"], "feed", f.ID)
	var (
		added   []*store.Entry
		updates []update
		// hashes are for the entries that have none yet, by entry id.
		hashes = map[int64][]byte{}
		// labels are the labels the rules give to new entries.
		labels = map[*store.Entry][]int64{}
	)
	for _, e := range entries {
		st, exists := states[e.GUID]
		switch {
		case !exists:
			if e, ok = r.hooks.EntryBeforeInsert.Call(ctx, e); !ok {
				continue
			}
			actions := filterActions(j, f, e)
			if actions.drop {
				continue
			}
			r.autoRead(ctx, e, uponReception, known)
			if actions.read && !e.IsRead {
				e.IsRead = true
				r.hooks.EntryAutoRead.Call(ctx, hooks.EntryAuto{Entry: e, Why: hooks.WhyFilter})
			}
			if actions.star {
				e.IsFavorite = true
			}
			r.applyRules(ctx, j, f, feedRules, e, false, now)
			known.add(e)
			if e, ok = r.hooks.EntryBeforeAdd.Call(ctx, e); !ok {
				continue
			}
			// Labels look at the entry as it is stored.
			if tagIDs := append(labelsFor(j, f, e, now), actions.labels...); len(tagIDs) > 0 {
				labels[e] = tagIDs
			}
			added = append(added, e)
		case st.Hash == nil:
			// Imported: there is nothing to compare with, so the entry is
			// taken as unchanged and gets its hash.
			hashes[st.ID] = e.Hash
		case entryChanged(e, st):
			e.ID, e.IsRead, e.IsFavorite, e.LastUserModified = st.ID, st.IsRead, st.IsFavorite, st.LastUserModified
			e.LastModified = now
			if markUnread && !filterActions(j, f, e).read {
				e.IsRead = false
				r.hooks.EntryAutoUnread.Call(ctx, hooks.EntryAuto{Entry: e, Why: hooks.WhyUpdatedArticle})
			}
			if e, ok = r.hooks.EntryBeforeInsert.Call(ctx, e); !ok {
				continue
			}
			// A changed entry is not compared by title: the repeat may be
			// the entry itself.
			r.autoRead(ctx, e, uponReception, repeats{})
			r.applyRules(ctx, j, f, feedRules, e, true, now)
			known.add(e)
			if e, ok = r.hooks.EntryBeforeUpdate.Call(ctx, e); !ok {
				continue
			}
			updates = append(updates, update{entry: e, before: st})
		}
	}
	// New entries get identifiers in the order of their dates; entries of
	// one date keep the order of the feed.
	sort.SliceStable(added, func(a, b int) bool { return added[a].Published < added[b].Published })

	var res result
	err = r.db.InTx(ctx, func(tx *store.Store) error {
		res = result{}
		fresh, err := tx.LockFeed(ctx, f.UserID, f.ID)
		if errors.Is(err, store.ErrNotFound) {
			// Unsubscribed while the feed was being fetched.
			return nil
		}
		if err != nil {
			return err
		}
		// Read again under the lock: another refresh of this feed, or the
		// user, may have been here since the first look.
		states, err := tx.EntryStates(ctx, f.UserID, f.ID, guids)
		if err != nil {
			return err
		}
		insert := make([]*store.Entry, 0, len(added))
		for _, e := range added {
			if _, exists := states[e.GUID]; !exists {
				insert = append(insert, e)
			}
		}
		if err := tx.InsertEntries(ctx, f.UserID, insert); err != nil {
			return err
		}
		res.added, res.inserted = len(insert), insert
		for _, e := range insert {
			for _, tagID := range labels[e] {
				if err := tx.TagEntry(ctx, f.UserID, tagID, e.ID); err != nil {
					return err
				}
			}
		}
		for _, u := range updates {
			st, exists := states[u.entry.GUID]
			if !exists {
				continue
			}
			// What the user changed meanwhile stands, unless this refresh
			// decided the state itself.
			e := *u.entry
			if e.IsRead == u.before.IsRead {
				e.IsRead = st.IsRead
			}
			if e.IsFavorite == u.before.IsFavorite {
				e.IsFavorite = st.IsFavorite
			}
			if e.LastUserModified == u.before.LastUserModified {
				e.LastUserModified = st.LastUserModified
			}
			if e.Published == u.before.Published {
				e.Published = st.Published
			}
			if err := tx.UpdateEntry(ctx, &e); err != nil {
				return err
			}
			res.updated++
		}
		for id, hash := range hashes {
			if err := tx.SetEntryHash(ctx, f.UserID, id, hash); err != nil {
				return err
			}
		}
		if err := tx.MarkEntriesSeen(ctx, f.UserID, f.ID, guids, now); err != nil {
			return err
		}
		if err := r.tidy(ctx, tx, j, fresh, now, res.added+res.updated > 0, pushed); err != nil {
			return err
		}

		if pushed {
			fresh.Error, fresh.ErrorMessage, fresh.Failures = 0, "", 0
		} else {
			succeeded(fresh, f, resp, now, longestPeriod(j.user, fresh))
			fresh.WebSubTopic, fresh.WebSubHub = topic, hub
		}
		if used != criteria {
			freshAttrs := readAttributes(fresh.Attributes)
			delete(freshAttrs, "hasBadGuids")
			freshAttrs.set("unicityCriteria", used)
			fresh.Attributes = freshAttrs.raw()
			r.log.Warn("entry identifiers of the feed are not unique, switched to a weaker key", "user", j.user.Name,
				"feed", f.ID, "url", fetch.DiagnosticURL(f.URL), "from", criteria, "to", used)
		}
		if fresh.Name == "" {
			fresh.Name = doc.Title
		}
		if (fresh.Website == "" || fresh.Website == f.URL) && doc.Link != fresh.Website {
			fresh.Website = doc.Link
		}
		if strings.TrimSpace(fresh.Description) == "" && doc.Description != "" {
			fresh.Description = doc.Description
		}
		return tx.UpdateFeed(ctx, fresh)
	})
	if err == nil {
		r.summarise(j, attrs, res.inserted)
		r.suggest(j, f, feedRules, res.inserted, now)
	}
	if err == nil && r.WebSub != nil && topic != "" {
		// A hub that is trusted pushes every entry before a poll finds it.
		if res.added > 0 && j.pushing[f.ID] {
			r.WebSub.Distrust(ctx, f.UserID, f.ID)
		}
		r.WebSub.Ensure(ctx, f.UserID, f.ID, topic, hub)
	}
	return res, err
}

// announced returns the address a fetched feed gives as its own and the
// WebSub hub it names, or nothing unless it names both. The Link headers of
// the answer overrule the document, as the recommendation has it.
func announced(doc *feed.Feed, resp *fetch.Response) (topic, hub string) {
	topic, hub = doc.SelfURL, doc.HubURL
	if base, err := url.Parse(resp.URL); err == nil {
		links := resp.Header.Values("Link")
		topic = resolved(base, websub.Link(links, "self"), topic)
		hub = resolved(base, websub.Link(links, "hub"), hub)
	}
	if topic == "" || hub == "" {
		return "", ""
	}
	// A relative address takes the password of the address the feed is
	// read by, which is not for the hub, nor for the log.
	return withoutCredentials(topic), withoutCredentials(hub)
}

// resolved returns the http(s) address a link of a header stands for, which
// may be relative to base; otherwise when there is no such link.
func resolved(base *url.URL, link, otherwise string) string {
	if link == "" {
		return otherwise
	}
	u, err := base.Parse(link)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" {
		return otherwise
	}
	return u.String()
}

// storeUnchanged records a refresh that found the feed as it was: the
// entries listed last time are still listed.
func (r *Refresher) storeUnchanged(ctx context.Context, j *job, f *store.Feed, resp *fetch.Response, now int64) error {
	return r.db.InTx(ctx, func(tx *store.Store) error {
		fresh, err := tx.LockFeed(ctx, f.UserID, f.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.MarkEntriesSeenSince(ctx, f.UserID, f.ID, fresh.LastUpdate, now); err != nil {
			return err
		}
		if err := r.tidy(ctx, tx, j, fresh, now, false, false); err != nil {
			return err
		}
		succeeded(fresh, f, resp, now, longestPeriod(j.user, fresh))
		return tx.UpdateFeed(ctx, fresh)
	})
}

// succeeded writes into the feed what every successful fetch changes.
// fetched is the feed as it was when it was fetched, longest the longest its
// server may put the next request off, in seconds.
func succeeded(fresh, fetched *store.Feed, resp *fetch.Response, now, longest int64) {
	fresh.LastUpdate = now
	fresh.Error, fresh.ErrorMessage, fresh.Failures = 0, "", 0
	fresh.NotBefore = freshUntil(resp.Header, now, longest)
	// A 304 need not repeat the validators.
	if !resp.NotModified || resp.Header.Get("ETag") != "" {
		fresh.HTTPETag = resp.Header.Get("ETag")
	}
	if !resp.NotModified || resp.Header.Get("Last-Modified") != "" {
		fresh.HTTPLastModified = resp.Header.Get("Last-Modified")
	}
	// The settings of the feed were changed while it was being fetched: the
	// answer was read by the old ones, and its validators must not keep the
	// next refresh from reading the document by the new ones.
	if fresh.Kind != fetched.Kind || fresh.HTTPAuth != fetched.HTTPAuth || fresh.PathEntries != fetched.PathEntries ||
		fresh.URL != fetched.URL || !bytes.Equal(fresh.Attributes, fetched.Attributes) {
		fresh.HTTPETag, fresh.HTTPLastModified = "", ""
		fresh.NotBefore = 0
	}
	// The address follows a permanent redirect, unless the user has changed
	// it meanwhile.
	if resp.PermanentURL != "" && fresh.URL == fetched.URL {
		fresh.URL = withoutCredentials(resp.PermanentURL)
	}
}

// maxServerWait is the longest a server is believed when it asks for a
// pause, in seconds.
const maxServerWait = 24 * 3600

// freshUntil is the time up to which an answer received at now calls itself
// fresh, by max-age of Cache-Control or else by Expires, longest seconds
// from now at most. Of max-age the time a cache on the way has held the answer already
// (Age) is spent. It is zero for an answer that says nothing of it, or says
// that it is not to be kept.
func freshUntil(h http.Header, now, longest int64) int64 {
	age := int64(-1)
	for _, value := range h.Values("Cache-Control") {
		for directive := range strings.SplitSeq(value, ",") {
			name, argument, _ := strings.Cut(strings.TrimSpace(directive), "=")
			switch strings.ToLower(name) {
			case "no-cache", "no-store":
				return 0
			case "max-age":
				if n, err := strconv.ParseInt(strings.Trim(argument, `"`), 10, 64); err == nil && n >= 0 {
					age = n
				}
			}
		}
	}
	until := int64(0)
	if age >= 0 {
		if held, err := strconv.ParseInt(strings.TrimSpace(h.Get("Age")), 10, 64); err == nil && held > 0 {
			age = max(0, age-held)
		}
		until = now + min(age, longest)
	} else if expires, err := http.ParseTime(h.Get("Expires")); err == nil {
		until = min(expires.Unix(), now+longest)
	}
	if until <= now {
		return 0
	}
	return until
}

// retryAt is the time before which the server asked not to be requested
// again when a fetch at now failed with cause, maxServerWait from now at most;
// zero when it asked nothing.
func retryAt(cause error, now int64) int64 {
	var (
		status *fetch.StatusError
		paused *fetch.RetryAfterError
		wait   time.Duration
	)
	switch {
	case errors.As(cause, &status):
		wait = status.RetryAfter
	case errors.As(cause, &paused):
		wait = paused.Left
	}
	if wait <= 0 {
		return 0
	}
	return now + min(int64(wait/time.Second), maxServerWait)
}

// fail marks the feed as failing and returns the cause. A feed that is gone
// for good (HTTP 410) is muted as well.
func (r *Refresher) fail(ctx context.Context, j *job, f *store.Feed, now int64, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	r.hooks.ParseAfter.Call(ctx, hooks.Parsed{Feed: f, Error: cause.Error()})
	var status *fetch.StatusError
	gone := errors.As(cause, &status) && status.Code == 410
	err := r.db.InTx(ctx, func(tx *store.Store) error {
		fresh, err := tx.LockFeed(ctx, f.UserID, f.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		fresh.Error, fresh.ErrorMessage = now, errorMessage(cause)
		fresh.Failures++
		fresh.NotBefore = retryAt(cause, now)
		if gone && fresh.TTL >= 0 {
			fresh.TTL = muted(fresh.TTL)
		}
		return tx.UpdateFeed(ctx, fresh)
	})
	if gone {
		cause = fmt.Errorf("%w; the feed is muted", cause)
	}
	return errors.Join(cause, err)
}

// maxErrorMessage bounds, in characters, what a feed keeps of the cause of
// its last failure.
const maxErrorMessage = 500

// errorMessage is what a feed keeps of the cause of its failed refresh:
// text a database takes, which has no NUL for PostgreSQL.
func errorMessage(cause error) string {
	message := strings.ReplaceAll(strings.ToValidUTF8(cause.Error(), "\uFFFD"), "\x00", "")
	if runes := []rune(message); len(runes) > maxErrorMessage {
		return string(runes[:maxErrorMessage-1]) + "…"
	}
	return message
}

// muted is the TTL of a muted feed whose TTL was ttl, which is not negative.
func muted(ttl int) int {
	if ttl == 0 {
		return store.MutedTTL
	}
	return -ttl
}

// accept is the Accept header for the kind of document behind a feed.
func accept(kind int) string {
	switch kind {
	case scrape.KindHTMLXPath, scrape.KindHTMLXPathJSON:
		return fetch.AcceptHTML
	case scrape.KindXMLXPath:
		return fetch.AcceptXML
	case scrape.KindJSONFeed, scrape.KindJSONDotNotation:
		return fetch.AcceptJSON
	default:
		return fetch.AcceptFeed
	}
}

// parse reads the fetched document as a feed. Kinds without a reader of
// their own are read as RSS or Atom, as FreshRSS does.
func parse(j *job, f *store.Feed, resp *fetch.Response) (*feed.Feed, error) {
	contentType := resp.Header.Get("Content-Type")
	// What relative links are resolved against: with the password of the
	// feed in it, every such link would be stored and shown with it.
	base := withoutCredentials(resp.URL)
	switch f.Kind {
	case scrape.KindHTMLXPath, scrape.KindXMLXPath, scrape.KindJSONFeed, scrape.KindJSONDotNotation, scrape.KindHTMLXPathJSON:
		rss, err := scrape.RSS(resp.Body, scrape.Source{
			Kind: f.Kind, URL: base, Name: f.Name, Attributes: f.Attributes,
			ContentType: contentType, Location: j.conf.location,
		})
		if err != nil {
			return nil, err
		}
		return feed.Parse(rss, feed.Options{HTTPS: j.https, Location: j.conf.location})
	default:
		return feed.Parse(resp.Body, feed.Options{
			ContentType: contentType, URL: base, HTTPS: j.https, Location: j.conf.location,
		})
	}
}

// entryFromItem turns a feed item into the entry to store at the time now.
func entryFromItem(it *feed.Item, f *store.Feed, now int64) *store.Entry {
	e := &store.Entry{
		UserID: f.UserID, FeedID: f.ID, GUID: it.GUID, Title: it.Title, Authors: it.Authors, Content: it.Content,
		Link: it.Link, Published: it.Published, LastSeen: now, Tags: it.Tags, Attributes: it.Attributes(),
	}
	e.Hash = entryHash(e)
	return e
}

// The date is compared separately so an absent date can keep its stored value.
func entryChanged(e *store.Entry, st store.EntryState) bool {
	return st.Hash != nil && (e.Published != st.Published || !bytes.Equal(st.Hash, e.Hash))
}

// entryHash covers an entry's content, independently of its publication date.
func entryHash(e *store.Entry) []byte {
	data, err := json.Marshal(struct {
		Link, Title string
		Authors     []string
		Content     string
		Tags        []string
		Attributes  json.RawMessage
	}{e.Link, e.Title, e.Authors, e.Content, e.Tags, e.Attributes})
	if err != nil {
		// Attributes come from json.Marshal; nothing else can fail.
		panic(err)
	}
	sum := sha256.Sum256(data)
	return sum[:]
}

// withoutCredentials returns the URL without its user and password.
func withoutCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}
