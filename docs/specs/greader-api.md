# Google Reader API

Status: implemented.
Sources: user request of 2026-10-06 and the decisions recorded in `plan.md`; `p/api/greader.php`, `FreshRSS_Entry::toGReader`, `FreshRSS_EntryDAO`, `FreshRSS_Import_Service`, `app/views/helpers/export/opml.phtml`, `lib/favicons.php` and `p/f.php` of FreshRSS at commit `219eaf58`; the answers of FreshRSS 1.30.1 recorded in `testdata/reference/api/`.

## Purpose and scope

`internal/greader` serves the Google Reader API the way FreshRSS does, so that a client set up for a FreshRSS server keeps working after the installation has been imported. `internal/opml` reads and writes subscriptions, `internal/favicon` finds and serves the icons of feeds. Covers plan requirements R2, R7 and R13.

Out of scope: the Fever API (`fever-api.md`), the web interface, uploading a custom icon (imported ones are served), dynamic OPML categories (their address is kept and exported, nothing fetches it).

## Requirements

### Addresses and access

- A1. The API answers at the root of the server (`/accounts/ClientLogin`, `/reader/api/0/…`) and, with the same answers, under `/api/greader.php`, where FreshRSS serves it. `/api/greader.php` alone, without a query, answers `OK`.
- A2. `ClientLogin` takes `Email` and `Passwd` from the body or the query and answers `SID=`, `LSID=null` and `Auth=` lines with `<user>/<sha1(salt . user . apiPasswordHash)>`. The salt and the hash are the imported ones, so a token FreshRSS issued stays valid. A wrong password, an unknown user or a user without an API password is 401; a user name FreshRSS would not accept, or a missing parameter, is 400. How long an attempt may be made, and what a refusal costs, is A40.
- A3. Every other request carries `Authorization: GoogleLogin auth=<user>/<token>`. No header or a wrong token is 401 with `Google-Bad-Token: true`; a disabled user (`enabled: false` in the settings) and a user without an API password, whose token would depend on the salt alone, are 401; a malformed user name is 400.
- A4. `token` answers the same sha1 padded with `Z` to 57 characters. `edit-tag`, `rename-tag`, `disable-tag` and `mark-all-as-read` check the form field `T` against it and answer 401 for another value; an empty `T` (FeedMe) and `x` (Reeder) pass. `subscription/edit`, `subscription/quickadd` and `subscription/import` check no token, as in FreshRSS.
- A5. Answers carry the CORS headers of FreshRSS (`Access-Control-Allow-Origin: *`, `-Headers: Authorization`, `-Methods: GET, POST`, `-Max-Age: 600`), `X-Content-Type-Options: nosniff` and a `Content-Security-Policy` that forbids everything. `OPTIONS` is answered with 204.
- A6. An endpoint that is not known, or is called without what it needs, answers 400 `Bad Request!`. `tag/list`, `subscription/list` and `unread-count` without `output=json` answer 501. At most 1 MiB of a request body is read.
- A7. One user never reaches the data of another: identifiers are looked up within the user who asks.

### Lists

- A8. `tag/list`: the states `starred`, `reading-list`, `org.freshrss/main` and `org.freshrss/important`, then the categories as `type: folder`, then the labels as `type: tag` with `unread_count`.
- A9. `subscription/list`: every feed that is not hidden with `id` (`feed/<id>`), `title`, its one category, `url`, `htmlUrl`, `iconUrl` and `frss:priority` (`important`, `main`, `category`, `feed`).
- A10. `unread-count`: per category its feeds and then the category itself, then the labels, then `reading-list` with the total; `max` is the total. `newestItemTimestampUsec` is the greatest entry identifier: `"0"` for a feed or category without entries, `""` for a label without entries.
- A11. Order: categories by the bytes of their names; feeds within a category and labels by name as the language of the user orders names, numbers by value. A feed without a name is called by its address without the scheme.
- A12. Titles of entries and authors have `&`, `<`, `>` replaced by their fullwidth forms; names of feeds also `?`, `\`, `/`, `,` and `;`.

### Streams

- A13. Streams: `user/-/state/com.google/reading-list` (feeds of priority `category` and up), `…/starred` (starred entries of feeds that are not hidden), `user/-/state/org.freshrss/main`, `…/important`, `feed/<id>` or `feed/<address>` (any priority), `user/-/label/<name>`: the category of that name (its feeds of priority `category` and up) or, if there is none, the label. A feed, category or label the user does not have is an empty stream.
- A14. `stream/contents/<stream>` lists items; the stream may also be given in the parameter `s` (BazQux), and without any stream the reading list is meant (EasyRSS, FeedMe). The address of a feed and the name of a label are taken from the path as sent, so a slash in them has to be encoded. `stream/items/ids?s=<stream>` lists identifiers and takes `…/read` and `…/unread` as streams too. `stream/items/contents` returns the items of the posted `i` values.
- A15. Parameters of both listings: `n` (20 by default; 0 or less is no limit), `r=o` for oldest first, `c` for the continuation, `it` and `xt` to include and exclude `read`, `unread` or `starred`, `ot` and `nt` in seconds. A continuation is an exclusive boundary: if its entry no longer matches the stream, the first matching entry after it is still returned.
- A16. The continuation is the decimal identifier of the last item of a full page. A request with `c` continues strictly after that identifier in the requested order, leaving it out whether or not it still matches the stream.
- A17. Read state and starred state are filtered independently. For read state, `it=unread` with `xt=read` gives unread entries, `it=read` with `xt=unread` gives read ones, and contradictory read filters leave read state unconstrained. `it=starred` keeps starred entries and `xt=starred` keeps unstarred entries; these combine with any read-state filter, so `it=starred&xt=read` gives unread starred entries.
- A18. `ot` keeps entries added, or changed by their feed, at that second or later. `nt` alone keeps those added and last changed at that second or earlier. Given together they widen the result: an entry passes when either accepts it.
- A19. An item identifier is accepted as decimal, as 16 hexadecimal digits, and with the `tag:google.com,2005:reader/item/` prefix; a string of digits not starting with zero is decimal. What cannot be read matches no entry. Lists of identifiers answer in decimal, items with the prefixed hexadecimal form.
- A20. An item has `id`, `crawlTimeMsec`, `timestampUsec`, `published`, `title`, `canonical`, `alternate`, `categories`, `origin` (`streamId`, `htmlUrl`, `title`), `summary.content`, and, when there are any, `enclosure` and `author`. `categories` are the reading list, the category of the feed, `org.freshrss/main` and `/important` or `/hidden` by priority, `read`, `starred`, the labels of the user and the tags the feed gave the entry.
- A21. The text is followed by the thumbnail and the enclosures written out as markup, unless the feed sets `display_enclosures` to false or the text already mentions their address; it is cut to 500 000 bytes on a character boundary. An entry without a title is called by the first 75 characters of its text, or by its identifier; one without a link links to its identifier if that is an address.
- A22. `stream/items/ids` for the client `newsplus` answers one identifier `0` instead of an empty list.

### Changes

- A23. `edit-tag` applies every `a` (add) and then every `r` (remove) to the entries of `i`: `…/read`, `…/starred`, `user/-/label/<name>`, or `user/<user>/label/<name>` when `<user>` is the authenticated user. Another user's qualified label has no effect. Adding a label creates it when the user has none of that name, ignoring case (`storage.md`, S44); a name a category has, in any case, is left alone. Removing a label detaches it from the entries and keeps the label. Entries that do not exist are passed over. Marking read stamps only the entries whose state changes, starring all of them.
- A24. `mark-all-as-read` marks the entries of `s` up to the identifier `ts` (everything without it): a feed by number, a category (leaving out its feeds of priority `important`) or label, the reading list and `…/unread` (feeds that are not hidden), `…/starred`, `org.freshrss/main`, `org.freshrss/important`; `…/read` changes nothing. Anything else, a `ts` that is not a number, or a feed given by address is 400.
- A25. `rename-tag` renames the category, or else the label, of `s` to `dest`; `disable-tag` deletes every `s`: a category gives its feeds to the default one, which itself stays; a label comes off its entries. Every target is validated before any is deleted, and repeating a target has no further effect. A new name that is taken changes nothing and still answers `OK`. An unknown name is 400.
- A26. `subscription/edit` with `ac=subscribe`, `unsubscribe` or `edit` works on every `s` (`feed/<id>` or `feed/<address>`). For subscribing and editing, `t` are the titles, `a` the category to put the feeds into (created if missing), and `r` alone moves them to the default category. Subscribing to an address the user has, or to one that does not answer with a feed, is 400. Unsubscribe validates every stream before deleting any feed. A non-feed stream, a feed the user does not own, or a repeated feed returns 400 and leaves all subscriptions in place. Editing an unknown number changes nothing.
- A27. `subscription/quickadd` subscribes to the address in `quickadd` and answers `numResults`, `query`, `streamId`, `streamName`, or `numResults: 0` with `error`.
- A28. A new feed is JSON Feed when its address has `json` as a word, otherwise RSS or Atom. An RSS or Atom feed has to answer with a feed before it is added; when the address answers with a web page, the feed the page announces with `<link rel="alternate">` is added in its place. The entries are fetched before the answer.
- A29. `EntryBeforeDisplay` sees every entry before it is shown and may hold it back; `EntriesRead` and `EntriesFavorite` are told what `edit-tag` changed; `CheckURLBeforeAdd` and `FeedBeforeInsert` see a feed that is being added.

### OPML

- A30. `subscription/export` answers the subscriptions as OPML 2.0 with the `frss:` attributes of FreshRSS: one outline per category, in the order of their `position` and then by name, with the feeds inside by name. Attributes of a feed: `text`, `type`, `xmlUrl`, `htmlUrl`, `description`, `frss:priority`, `frss:unicityCriteria`, `frss:unicityCriteriaForced`, `frss:ttl`, the scraping settings (`frss:xPath…`, `frss:json…`, `frss:xPathToJson`), `frss:filtersActionRead`, `frss:cssFullContent`, `frss:cssFullContentConditions`, `frss:cssContentFilter` and the request settings (`frss:CURLOPT_…`); empty ones are left out.
- A31. `subscription/import` adds the categories and feeds of the posted document and fetches the entries of the new feeds that are not muted. Feeds outside a category go to the default one; a category inside a category stands on its own; the `category` attribute of a top-level feed names its category. A feed the user already has, by address, stays in its category and takes name, site, description, kind and settings from the document, and is unmuted. A document that is not OPML, or of which a feed could not be added, is 400; the feeds that could be added stay.

### Icons

- A32. `iconUrl` is `<base>/favicon/<hash>`, where `<base>` is the configured public address or, without one, the address the request came to. The hash is 16 hexadecimal digits of an HMAC of the place the icon is looked for, keyed with the salt: the same for every feed that looks at the same place. For a feed with a proxy of its own the address of that proxy is hashed too (A34). A feed with a custom icon has a hash of its own.
- A33. The icon of a feed is looked for at the image the feed names (`feedIconUrl`), else at its site, else at the root of the host of the feed: the address itself if it is an image, then the first image among the `<link rel="icon">` and `rel="shortcut icon"` of the page, then the same at the root of the site, then `/favicon.ico`. Of the links of a page, only the first four distinct addresses are tried, so one search makes at most eleven requests, and the whole search stops after 30 seconds. Images up to 1 MiB count.
- A34. A refresh that succeeds looks after the icon: it is fetched when missing and again after 7 days. An icon that was found stays when the site stops answering, and counts as found. A place that had no icon is asked again after a day: it may have failed to answer once, or be reached by another way since (F37). The requests for it take the way of the feed whose refresh asks for it: the proxy of the feed, the proxy of the installation the feed chose, or none (`refresh.md`, F37). Nothing else of the settings of the feed goes with them: the icon may be at another host than the feed, which is not to see the credentials, the cookies or the headers of the feed. An icon several feeds share is requested the way of the feed that comes for it first. An icon that came through a proxy of a feed's own is not shared with the feeds that look at the same place by another way: its hash (A32) covers the address of the proxy, for that proxy is the choice of one user and could answer with anything.
- A35. `GET /favicon/<hash>` answers the stored image with its media type, `Last-Modified` and a cache lifetime of 7 days, and 304 to a conditional request. An unknown hash, or a feed without an icon, gets a built-in icon with a lifetime of 30 minutes. No request to a site is made while answering. An imported custom icon is served as stored.
- A36. Extensions answer under `/api/misc.php/<name>` (or `?ext=<name>`): 400 without a name, 404 for a name no extension registered.
- A37. While `api_enabled` of the system settings is off, every request of the API, `ClientLogin` included, is answered with 503 and `Service Unavailable!`, as in FreshRSS. A category a client names beyond `limits.max_categories` is not created: the feed goes to the default one. `limits.max_feeds` bounds subscriptions (`refresh.md`, F32) and both limits bound an OPML import. Verified by `TestSwitchAndLimits`.
- A38. Where `force_email_validation` of the system settings is on, a user who has yet to confirm their e-mail address (`email_validation_token` of their settings) is answered with 401, at `ClientLogin` and with a token issued before; the default user and users with `is_admin` are not held up. See `web.md`, U80. Verified by `TestSwitchAndLimits`.
- A39. Where the server hands out the images of entries (`web.md`, U88), the text of an item names the images the setting `media_proxy` takes at the public address of the server (`-base-url`, else the address the request came to), under `/proxy/`: an app loads them from the server without logging in. A text none of whose images is taken is sent as it is stored, byte for byte; in one that has such an image the tag of that image is written anew, and the rest of the text is as it is stored. With `media_proxy` `none` nothing changes.
- A40. A login is counted and paused like one at the web interface (`web.md`, U11), and the two share one count: after five failures in a row for a name from an address, further logins of that name from there are answered 429 with `Retry-After` without the password being looked at — for 30 seconds, then twice as long with every further failure, up to 15 minutes; a login that works, or 15 quiet minutes, clears the count. The name is counted lower-cased; the address is that of the connection or, behind a trusted proxy, the rightmost address of `X-Forwarded-For` that is not itself a trusted proxy (`web.md`, U11). A name that has no account, or an account without an API password, is refused after the work of a comparison against a hash of the cost of the default user's API password — bcrypt's default cost when that is none — so that neither the answer nor the time it takes tells which names exist. A name FreshRSS would not accept is 400 and is not counted. Verified by `TestClientLoginRefusesAlike`, `TestClientLoginIsGuarded` and `TestLoginGuardIsShared`.
- A41. `user/-/label/<name>` is found ignoring case, Cyrillic included, in streams, `edit-tag`, `rename-tag`, `disable-tag` and `subscription/edit` (`storage.md`, S44): a row of exactly that name, category or label, wins; else the category, then the label, of several that differ only in case the oldest (`store.NamedCategoryOrTag`). A feed moved to a category by another case goes to the category there is, and a category or label whose name another has in another case is not made. Verified by `TestLabelNamesIgnoreCase` and `TestExactLabelNameWinsOverCategory`.

## Invariants and compatibility

- Tokens are compatible with FreshRSS by construction (A2); nothing about a user's session is stored.
- Identifiers of feeds, entries and labels are the imported ones; `feed/<id>` and item identifiers a client remembers keep their meaning.
- The default category is stored under the name FreshRSS shows it by, in the language of the user, see `storage.md`, I11.
- Icons live in the database (`icons`, `custom_icons`), not in files. Their addresses differ from those of FreshRSS; clients read them from `subscription/list`.

## Decisions

Where FreshRSS 1.30.1 does something else, on purpose:

- **A label with spaces around its name is put on the entries.** FreshRSS creates the trimmed label and then looks it up untrimmed, so the entries stay without it.
- **The default category can be renamed** like any other. FreshRSS stores the new name and keeps showing the translated default one; a stream asked by the shown name is then empty for any user whose language is not English.
- **Moving a feed into a category named like a label puts it into the default category** and answers `OK`. FreshRSS answers 500 and moves nothing.
- **`quickadd` answers the name of the feed as text.** FreshRSS answers it HTML-encoded, and for a JSON Feed answers the address, the name not being known before the first refresh.
- **Labels of an item come in the order the labels were created.** FreshRSS leaves the order to the database.
- **`description` of a scraped feed stays empty.** FreshRSS fills it with "RSS feed of <name>" in the language of the user.
- **OPML: `frss:unicityCriteria` with digits is read back**, and **`frss:CURLOPT_FOLLOWLOCATION="false"` is read as false.** FreshRSS writes both and reads neither: its pattern has no digits, and it takes any text for true.
- **`frss:filtersActionRead` carries the filters as they were written**, not in the canonical form FreshRSS prints them in.
- **Content types**: text answers are `text/plain`, JSON answers `application/json`; FreshRSS sends some of both as `text/html`.
- **A page that announces a feed is searched only through `<link>` elements**; SimplePie also guesses from the links of the page.
- **Icons are fetched by the refresh only.** FreshRSS also fetches them while answering a request for one; here an icon that is not known yet gets the built-in one until the next refresh.
- **The hash of an icon is an HMAC-SHA256 cut to 64 bits** instead of CRC32: icons are served without authentication, and the hash is all that keeps one user from asking for the custom icon of another.
- **A guess at a password through `ClientLogin` is slowed down and answered in the time of a comparison**, and the count of failures is that of the web login. FreshRSS answers a name it does not know at once and sets no pause, which tells which names exist and lets a known one be guessed at the speed of bcrypt, the API password of a user created here being the web password. There is no separate count per address: five failures would hold up everybody behind one address that translates its users, and a client of the API may share one; a reverse proxy can bound a whole address.

Not reproduced from FreshRSS, and why:

- The limits `max_feeds` and `max_categories` and the switch `api_enabled`: freshgo has no such settings.
- Removing saved queries that refer to a deleted feed: saved queries are not interpreted beyond filters yet.

## Verification scenarios

- R2, R7, and A1–A28, A30, A31 as far as the reference installation shows them: `TestReferenceAPI` replays the 292 requests of `testdata/reference/api/cases.json` against freshgo over the imported reference installation, at the root and under `/api/greader.php`, on both engines, and compares status and body with what FreshRSS 1.30.1 answered (`responses.json`). JSON is compared as data, OPML by its outlines. Left out of the comparison: `updated`, `iconUrl`, the order of an item's `categories`, and, for feeds added during the run, identifiers and times of their entries. The departures listed above are not among the cases.
- A7: `TestUsersAreApart`; the last cases of the reference show the second user untouched by the changes of the first.
- A3, A5: `TestAccess`. A13, A20, A24 for a hidden feed: `TestHiddenFeed`. A21: `TestItemFallbacks`, `TestEnclosures`, `TestLongContentIsCut`. A29: `TestHooks`, and `TestAddFeedRefusals` in `internal/refresh`.
- A28: `TestAddFeed`, `TestAddFeedFollowsThePage`, `TestAddFeedOfAnotherKind`, `TestAddFeedRefusals` in `internal/refresh`.
- A30, A31 for the settings the reference feeds do not have: `TestExportAndImportKeepSettings`, `TestImport`, `TestImportRefusesWhatIsNotOPML` in `internal/opml`.
- R13, A32: `TestIconAddresses`, `TestHashes`. A33: `TestIconSearch`. A34: `TestIconIsKept`, `TestIconIsLookedForAgain`, `TestIconFollowsProxyOfFeed`, `TestRefreshKeepsIcons` in `internal/refresh`. A35: `TestIconOfSite`, `TestCustomIcon`.
- A39: `TestImagesThroughTheServer`. `TestReferenceAPI` runs on a server that hands out no images, so its answers stay those of FreshRSS.
- A41: `TestLabelNamesIgnoreCase`, `TestExactLabelNameWinsOverCategory` in `internal/greader`.
- A40: `TestClientLoginRefusesAlike`, `TestClientLoginIsGuarded` in `internal/greader`; the shared count, `TestLoginGuardIsShared` in `cmd/freshgo`.
- A1, A36: `TestRoutes` and `TestServe` in `cmd/freshgo`.
- The departures: `TestDepartures`.

The tests named `TestHiddenFeed`, `TestItemFallbacks`, `TestEnclosures` and the OPML tests expect what reading the code of FreshRSS says; the reference installation has no hidden feed, no entry without a title and only one kind of enclosure.
