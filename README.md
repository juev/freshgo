# freshgo

A feed aggregator server in one binary that takes over an existing [FreshRSS](https://freshrss.org) installation. It imports the FreshRSS data, keeps refreshing the same feeds and answers the same Google Reader API, so mobile and desktop clients keep working with the tokens and article identifiers they already have. Users log in to its web interface with the web passwords they had in FreshRSS.

## Features

- stores data in SQLite or PostgreSQL;
- imports a FreshRSS installation that ran on SQLite or PostgreSQL (not MySQL/MariaDB), and one account from a Miniflux or Tiny Tiny RSS server;
- refreshes every feed kind of FreshRSS: RSS, Atom, JSON Feed, HTML and XML with XPath, JSON with dot notation, JSON embedded in HTML;
- applies the retention settings, the auto-read rules and the filter actions of FreshRSS, with its search language;
- fetches the full text of articles, by CSS selector or found on the page automatically, for a whole feed or for one article on request;
- translates an article on request with a language model of your choice, part by part as you read, writes a short summary of it and suggests labels for it;
- sends a daily e-mail digest of the unread entries to users who ask for it, where the server has an SMTP server;
- sends Web Push notifications of new entries to the browsers and apps of users who ask for them, and tells apps to sync when entries are read or starred, where the server has VAPID keys;
- serves the Google Reader API and, when an administrator switches it on, the Fever API; OPML import and export, and feed icons;
- has a web interface of its own, in English and Russian, in which everything can be done from the keyboard and without JavaScript;
- subscribes to WebSub hubs;
- has extension points modelled on the FreshRSS hooks, for handlers compiled into the binary, which can also add links to the menu and a block to the login page. PHP extensions of FreshRSS do not run;
- runs as one static binary or from a container image of about 25 MB, for amd64 and arm64.

## Running on your own server

### With Docker

Every release is published as `ghcr.io/juev/freshgo`, tagged with its version (`1.2.3`), with the minor version (`1.2`) and with `latest`. The image holds the binary and the root certificates, nothing else: there is no shell in it. The server runs as user 65532, listens on port 8080 and keeps a SQLite database in the volume `/data`.

```sh
docker volume create freshgo
docker run --rm -it -v freshgo:/data ghcr.io/juev/freshgo user create alice    # asks for the password
docker run -d --name freshgo --restart unless-stopped \
  -v freshgo:/data -p 127.0.0.1:8080:8080 ghcr.io/juev/freshgo
```

The first user is the administrator. The interface is now at `http://127.0.0.1:8080`; the settings are the variables of the table below, given with `-e`. If you mount a directory of the host instead of a volume, give it to user 65532 first: `chown 65532:65532 /srv/freshgo`.

The other commands run in the same container:

```sh
docker exec freshgo /freshgo user list
docker exec -i freshgo /freshgo opml import -user alice < subscriptions.opml
```

### Behind a reverse proxy

Serve it over HTTPS from a reverse proxy and tell the server its public address. This `compose.yaml` puts [Caddy](https://caddyserver.com) in front, which gets the certificate for the name by itself:

```yaml
services:
  freshgo:
    image: ghcr.io/juev/freshgo
    restart: unless-stopped
    environment:
      FRESHGO_BASE_URL: https://rss.example.org
      FRESHGO_TRUSTED_PROXIES: 172.30.0.0/24
    volumes:
      - freshgo:/data

  caddy:
    image: caddy:2
    restart: unless-stopped
    command: caddy reverse-proxy --from rss.example.org --to freshgo:8080
    ports:
      - "80:80"
      - "443:443"
    volumes:
      - caddy:/data

volumes:
  freshgo:
  caddy:

networks:
  default:
    ipam:
      config:
        - subnet: 172.30.0.0/24
```

`FRESHGO_TRUSTED_PROXIES` names the network of the two containers. The proxy connects from an address of that network, not from the loopback address the default expects, and without the setting the server would count the failed logins of all visitors against the proxy. With more than one proxy in a chain, such as a CDN in front of the reverse proxy, every proxy of the chain has to be in `FRESHGO_TRUSTED_PROXIES`: the server reads `X-Forwarded-For` from the right, skips the addresses of trusted proxies and takes the first other one as the visitor, so a proxy left out of the setting would be counted as the visitor.

An open page hears from the server at `/events` when entries change (server-sent events), and the proxy must let that answer through as it comes. Caddy does: it sends an answer of type `text/event-stream` on at once. nginx needs, for that location, `proxy_buffering off` (the server also says `X-Accel-Buffering: no`) and a `proxy_read_timeout` longer than the 30 seconds between the comments the server sends when there is nothing to tell; the default 60 seconds will do. A proxy that holds the answer back holds back what the page shows; one that closes the stream makes the page look for changes every two minutes until the browser has opened it again.

```sh
docker compose run --rm freshgo user create alice
docker compose up -d
```

### With PostgreSQL

Set `FRESHGO_DATABASE_URL` to `postgres://user:password@host:5432/freshgo`. The server creates its tables at the first start; the volume `/data` is then not used.

The search needs the extension `pg_trgm`, which comes with PostgreSQL. The server creates it at the first start, which takes the right to create in the database; a user without that right fails to start until an administrator runs `CREATE EXTENSION pg_trgm;` in the database.

### Updates and backups

To update, pull the new image and start the container again: `docker compose pull && docker compose up -d`. The server brings the database to its version when it starts.

The first start of a version that indexes the texts of the articles for the search builds the index for those already stored, which takes under a second per thousand articles, and then indexes each new one as it arrives. On SQLite the file grows by about 40 % of what the texts take; on PostgreSQL the folded copy of the texts with its indexes takes about as much as the articles do.

The first start of a version after 0.2.5 also cleans the texts of the articles that are stored: until then the pages cleaned a text each time they showed it, and now they show what is stored. It takes a few seconds for some thousands of articles, and the log says how many texts changed. What the cleaning takes out of a text is gone from the database, so back it up before this update.

To back up, run `freshgo backup` next to the running server; it does not need a stop. With SQLite it writes the whole database, with what the `-wal` file holds, to one file; it refuses to write over a file that exists. With PostgreSQL it runs `pg_dump` and fails with the command to run when `pg_dump` is not on `PATH`; the image has no `pg_dump`, so run it from a machine that has one.

```sh
docker exec freshgo /freshgo backup -to /data/freshgo-2026-10-17.sqlite
```

A daily copy from the crontab of the host (`%` must be escaped there):

```
0 3 * * * docker exec freshgo /freshgo backup -to /data/freshgo-$(date +\%F).sqlite
```

Before a copy is put in place, check it: `freshgo restore -check <file>` opens it read-only, checks that it is whole and that its schema is not newer than the binary, and prints the numbers of users, feeds and articles. It does not touch the database of the server. To restore, stop the server, replace `freshgo.sqlite` with the copy, remove the `-wal` and `-shm` files next to it, and start the server again.

Without the command, stop the container and copy the volume: next to `freshgo.sqlite` lie the files `-wal` and `-shm`, and a copy taken from a running server may miss what they hold.

### Without Docker

The binary needs nothing beside it. Every [release](https://github.com/juev/freshgo/releases) has archives for Linux and macOS, amd64 and arm64, with a file of checksums. Or build it with Go 1.27:

```sh
make build        # bin/freshgo
```

Run `freshgo serve` under the service manager of the system, with the settings in its environment; "Starting without FreshRSS" below shows the commands.

## Moving from FreshRSS

The move is one-way: a freshgo database cannot be taken back to FreshRSS. Keep the FreshRSS data directory until you are satisfied.

1. Stop FreshRSS, or at least its cron, so that the data does not change during the import.

2. Import the data directory, the one with `config.php` and `users/`, into an empty database:

   ```sh
   freshgo import -database-url sqlite:///var/lib/freshgo/freshgo.sqlite -data /path/to/FreshRSS/data
   ```

   For a FreshRSS on PostgreSQL the connection is read from its `config.php`; `-source-database-url` overrides it when the database is reached at another address from where you run the import. The command prints what it carried over for every user and, as warnings, what will behave differently. It is all or nothing: on an error the database stays empty.

3. Start the server:

   ```sh
   freshgo serve -database-url sqlite:///var/lib/freshgo/freshgo.sqlite -listen 0.0.0.0:8080
   ```

   With the image, mount the data directory, which user 65532 must be able to read, and import into the volume the server will use:

   ```sh
   docker run --rm -v freshgo:/data -v /path/to/FreshRSS/data:/import:ro ghcr.io/juev/freshgo import -data /import
   ```

4. Put it where FreshRSS was. Clients configured with `https://rss.example.org/api/greader.php` keep working without changes: that path is served as an alias, and the API passwords, the tokens already issued and the identifiers of articles, feeds and labels are the imported ones.

What the import carries over: users with their settings, web and API passwords, the settings of the installation (its title when it has one of its own, how users log in, the default user, anonymous reading, limits, the terms of use, the proxy all feeds went through), categories, feeds with their settings, articles with read and starred states, labels, custom feed icons, the installation's own `force-https.txt`.

What it does not: the theme and the other settings of the FreshRSS pages that the interface of freshgo has no counterpart for, icons fetched from sites (fetched again after the first refresh of a feed), WebSub subscriptions (made again at the first refresh, see below), articles left half-stored by an interrupted refresh.

### What behaves differently

- **Dates without a time zone** in feeds are read in the time zone of the user, and an empty `timezone` setting means the zone of the server. Moving to a server in another zone shifts such dates, and, for feeds whose articles are told apart by link and date, may bring current articles in once more.
- **Feeds whose uniqueness criteria include the content** may get each current article once more at the first refresh; the import names these feeds.
- **XPath runs over an HTML5 tree**, not the one libxml builds. An expression such as `//table/tr` stops matching, because HTML5 puts rows inside `tbody`; write `//table//tr`.
- **Filter actions ignore case for all letters**, as FreshRSS does on PostgreSQL. On a FreshRSS that ran on SQLite, only ASCII letters were compared without case, so rules with other letters now match more.
- **Regular expressions in filters are RE2.** Rules with backreferences or lookaround are skipped with a warning in the log; the import lists them.
- **The texts of articles are cleaned again by the import**, by the rules of freshgo. A text with markup may be written differently than FreshRSS has it, with the same meaning; a text without markup is taken as it is.
- **A feed without a refresh period of its own is asked as often as it publishes**: the time since the oldest of its articles of the last week divided by their number, no more often than `-refresh-interval` or once in 5 minutes, and at least once in the period the user has chosen for such feeds (`ttl_default`, an hour by default; under archiving in the settings). So a feed that publishes rarely is asked as FreshRSS asks it, and a busy one more often. A feed keeps the period set in its own settings. A server that calls its answer fresh for some time (`Cache-Control: max-age`, `Expires`) puts the next request off by that time, and no further than the period of the feed or, for a feed without one, of the user.
- **Old articles are cleaned up at every refresh of a feed**, not at a random one in thirty. The rules are the same.
- **Full text and content filters apply to new, changed and unread articles.** Changing how a feed gets its text brings its unread articles in line when the form is saved; articles already read keep the text they had.

The full lists are in the Decisions sections of `docs/specs/`.

## Moving from Miniflux

One account of a Miniflux server moves into an existing freshgo user, through the REST API of the server. Make an API key in Miniflux (Settings, API Keys), then either run the command:

```sh
freshgo import -from miniflux -source-url https://miniflux.example.org -source-token <token> -user alice
```

or, as the user, use "Import from another server" on the page of import and export (Subscriptions, Import and export), which asks for the same address and token. The token is used for the one import and is not kept. Instead of `-source-token` the command reads `FRESHGO_SOURCE_TOKEN`, which keeps the token out of the list of processes.

What it carries over: categories, feeds with their name, site and category, the credentials, user agent and cookie of the feed, full text by CSS selector (the scraper rules) or found on the page (the crawler without scraper rules), a disabled feed as a muted one, a feed hidden from the global lists as one shown in its category only; entries with title, author, link, text and date, their read and starred states, and their tags as labels. The command prints the numbers of feeds and entries added and updated, and the page shows them too.

What it does not, and says so in a list of warnings with the feeds concerned: rewrite and URL rewrite rules, block and keep rules, fetching through the proxy of Miniflux, self-signed certificates. Not looked at: feed icons (fetched at the first refresh), the integrations of the account, and entries deleted in Miniflux. Entries over the limits of the installation (feeds, categories) are left out and named in the warnings.

Things to know:

- The whole account is read before anything is written, and written in one transaction: if the server fails, or the write does, the account of the user is as it was.
- Run it again to catch up: nothing is added twice, and the read states follow Miniflux, stars and labels are added. A star set in freshgo is never taken off.
- Imported feeds tell their entries by their links, because Miniflux does not give the identifiers the feeds themselves use; the next refresh finds the imported entries instead of adding them again. A feed the user already had keeps its settings and takes the entries, and when it tells entries by something other than links, a warning says a refresh may add some of them once more.
- On the page, freshgo reads the server like it reads a feed: **addresses of the internal network are refused unless `-fetch-allowlist` names them**. A Miniflux on a private address (`miniflux.lan:8080`, `10.0.0.5:8080`) needs an entry there. The command is the operator's own and does not apply that protection.
- The texts of the warnings are in English in both languages of the interface.

## Moving from Tiny Tiny RSS

One account of a Tiny Tiny RSS server moves into an existing freshgo user, through the JSON API of the server. The API has to be on for the user (Preferences, Enable API). Then either run the command, with the address of the installation (the one that serves the web interface, not `/api/`):

```sh
freshgo import -from ttrss -source-url https://rss.example.org/tt-rss -source-user alice -source-password <password> -user alice
```

or, as the user, use "Import from another server" on the page of import and export, choose Tiny Tiny RSS and fill the address, the login and the password. The password is used for the one import and is not kept; the session on the server is closed at the end. Instead of `-source-password` the command reads `FRESHGO_SOURCE_PASSWORD`, which keeps the password out of the list of processes.

What it carries over: categories, feeds with their name, site, category and address, a feed with updates disabled as a muted one; articles with title, author, link, text and date, their read and starred states, and their labels as labels. Categories inside other categories become top-level ones, and a warning names them. The command prints the numbers of feeds and entries added and updated, then the warnings on the error output.

The import downloads filters automatically. If the download fails, export OPML with **Include tt-rss settings** enabled and attach it in the import form or pass `-source-opml <file>`. Edit imported filters under **Settings → Filtering**.

What it does not, and says so in warnings: the refresh period of a feed (freshgo asks a feed as often as it publishes), published articles, notes, and the tags of articles. Feed logins and attachments are omitted. The first refresh fetches feed icons. Articles over the limits of the installation (feeds, categories) are left out and named in the warnings.

Things to know:

- It works like the import from Miniflux: the whole account is read before anything is written, and written in one transaction; run it again to catch up, nothing is added twice, the read states follow Tiny Tiny RSS, stars and labels are added.
- Imported feeds tell their entries by their links: the identifier Tiny Tiny RSS gives is a hash with the id of the user inside, not the one a refresh of freshgo computes, so the next refresh would not recognise it. A feed the user already had keeps its settings and takes the articles, with a warning when it tells entries by something other than links.
- A Tiny Tiny RSS behind HTTP authentication of its web server is not supported: the API takes only its own login.
- On the page, **addresses of the internal network are refused unless `-fetch-allowlist` names them**; the command does not apply that protection.
- The texts of the warnings are in English in both languages of the interface.

## Starting without FreshRSS

```sh
export FRESHGO_DATABASE_URL=sqlite:///var/lib/freshgo/freshgo.sqlite

freshgo user create alice                      # asks for the password
freshgo feed add -user alice -category News https://example.org/
freshgo opml import -user alice subscriptions.opml
freshgo serve
```

`feed add` takes the address of a feed or of a site that announces one. `user create` and `user passwd` ask for the password at a terminal and otherwise read it from the first line of standard input; it must be at least 7 characters long. The password is for the web interface and for API clients alike. The first user of an installation is its administrator; `user create -admin` makes further ones. Changing the password invalidates the tokens clients hold and ends the user's logins. With `-smtp-url` set, a user who forgot the web password can also reset it from the login page: a letter with a link valid once, for an hour, goes to the confirmed address of their profile, and the new password ends their logins. Every new user gets a random token for the public RSS and OPML feeds of their entries; the page of the profile shows those addresses and can replace the token, which ends the old ones. On the page of the profile a user can also turn on the code of an authenticator app: a login by password then asks for it too. A passkey needs no code. `user totp-off <name>` turns it off for a user who lost the app; an administrator can do the same on the page of the user.

## Web interface

Open the address of the server in a browser and sign in. Pages are rendered by the server: every action is a link or a form and works without JavaScript; the script adds keys and actions that do not reload the page. The actions of an open entry (read or unread, the original, full text, translation, summary, label suggestions, sharing, folding) stand between its title and its text and stay at the top of the screen while the text is read. On a phone the menu and the controls of a stream (search, state, order) fold behind buttons, a tap on a row opens its entry and closes the one that was open, and a bar at the foot of the screen opens the next and the previous entry, marks read and stars. The browser of a phone or a desktop can install freshgo as an application ("Add to Home Screen", "Install"); that takes HTTPS, and nothing is read offline.

The reading screen has the tree of categories, feeds, saved queries and labels on the left and the entries on the right, laid out after Google Reader: an entry is one row with its star, feed, title and the beginning of its text, and opens in place as a card. "List" and "Expanded" above the entries switch between rows and open entries. The pages come in two looks, "Reader classic" and "Reader 2011", each with light and dark colours; the choice is on the page "Display" of the settings. The search field takes the search language of FreshRSS. The other sections are subscriptions (feeds with all their settings, categories, labels, import and export), statistics, settings, and administration for administrators (users, the installation, how users log in, the log). Marking a page read and deleting a feed, a category or a label can be undone from the notice that follows, for 10 minutes and until the next such action; a restart of the server forgets it. The page of feeds that need a look says of each one when it was last refreshed, what its last refresh failed with, and when and why it is refreshed next.

### Keys

| Key | Action |
|---|---|
| `j`, `k` | open the next, the previous entry |
| `h` | open the next unread entry |
| `n`, `p` | move to the next, the previous entry without opening it |
| `o` or `Enter` | open or close the entry |
| `Space` | page through the entry, then go to the next one |
| `v` | open the original in a new tab |
| `f` | take the text of the entry from its page, or put the text of the feed back |
| `T` | translate the entry, or show its original |
| `Y` | summarise the entry |
| `m` | mark read or unread |
| `s` | star |
| `l` | labels |
| `S` | share |
| `b` | save the entry to Linkding |
| `A` | mark everything shown as read |
| `r` | refresh the feeds |
| `/` | search |
| `J`, `K`, `U` | next, previous, next unread stream of the tree |
| `t` | show or hide the tree |
| `g u`, `g a`, `g s` | everything: unread, all, starred entries |
| `g f`, `g k` | go to subscriptions, keys |
| `+` | add a feed |
| `:` or `Ctrl+K` | palette of commands: finds any stream, feed, category, label, saved query, page and action by a few letters |
| `?` | help with the keys in force |
| `Esc` | close a dialog |

Entries are shared with the services set on the page "Integrations" of the settings: each opens the service in a new tab with the address of the entry. A Linkding that is given the API token from its own settings there is saved to at once instead, by the server and without the form of Linkding, from the menu "Share" or with `b`; the server has to reach Linkding at the address given.

Keys are changed on the page "Keys" of the settings, where one checkbox switches off all keys pressed alone. A user imported from FreshRSS keeps the keys they changed there; the keys FreshRSS gave by default make way for those above. Keys do nothing while the focus is in a field.

### Full text of articles

A feed that carries summaries can have the text of its articles taken from their pages. The settings of a feed have two ways under "Full text of entries": "Find the article on its page without a selector", which finds the article the way the reader view of a browser does, and a CSS selector of the article for the sites where that takes too much or too little. A second selector names what to leave out, searches limit the reading of pages to the articles that match, and "Try it on the newest entry" shows the result before anything is stored. When the form is saved with a change of these settings, the unread articles of the feed get their text the new way at once; articles already read keep theirs.

For one article, the action "Full text" (key `f`) takes its text from its page whatever the feed says, and "Text of the feed" puts the text of the feed back.

Pages are requested with the request settings of the feed and under the address rules of every request. A page that needs JavaScript to show its text gives none, unless a browser reads it: see "Pages only a browser gets".

### How users log in

An administrator chooses on the page "Signing in":

- **by password** (the default), with the form of the server;
- **by the reverse proxy**, which names the user in the header `Remote-User` or `X-WebAuth-User`. The header counts only on requests from the addresses of `-trusted-proxies`, so the proxy must remove a header of that name sent by the browser. With automatic registration on, a name nobody has yet becomes a user;
- **without a login**: everybody is the default user.

Anonymous reading, a separate switch, lets visitors who are not logged in read what the default user reads and change nothing.

Behind a reverse proxy set `-base-url` to the public address. If the address has a path, such as `https://example.org/rss`, the proxy has to strip that path from requests; links are written with it. The server counts failed logins per address and takes the address of the browser from `X-Forwarded-For` only when the connection comes from a trusted proxy. Over HTTPS the session cookie is `Secure` and every answer carries `Strict-Transport-Security`; the server knows the browser came over HTTPS from `-base-url` with `https://`, or from `X-Forwarded-Proto: https` sent by a trusted proxy.

A saved query can be handed out without a login at `/shared/<token>.rss`, `.atom`, `.html`, `.opml` or `.json`; the addresses FreshRSS gave for shared queries and for the feed of a user (`/api/query.php`, `/i/?a=rss`) keep answering.

## Clients

Give a client the address of the server itself, `https://rss.example.org`, or the path FreshRSS uses, `https://rss.example.org/api/greader.php`, together with the user name and the API password. Both addresses answer alike.

Newsboat, for example:

```
urls-source "freshrss"
freshrss-url "https://rss.example.org/api/greader.php"
freshrss-login "alice"
freshrss-password "…"
```

### Fever

Readers that speak the Fever API, such as Reeder and Fiery Feeds, use the address `https://rss.example.org/api/fever.php`. An administrator switches it on with "Apps may connect through the Fever API" on the administration page "Signing in", beside the general switch for apps; it is off by default, and it answers only while both are on. The client asks for an e-mail and a password: give it the user name and the API password. The Fever key is the md5 hash of `name:password` and cannot be worked out from the bcrypt hash of the API password, so freshgo stores it whenever the API password is set (in the profile, on the page of a user in the administration, with `user create` and `user passwd`). A user whose API password was set earlier, or came with an import, sets it again once to use Fever. The key is md5 of the name and the password, so it is no stronger than the password: use a password of its own for apps, and an HTTPS address.

The API gives groups (the categories), feeds, items (fifty at a time), unread and saved identifiers, and marks items, feeds and groups; saved is starred. Favicons and links are empty lists, and the answer is JSON only.

## Commands

| Command | What it does |
|---|---|
| `serve` | Serves the web interface, answers API clients and refreshes the feeds that are due, at start and every `-refresh-interval`. |
| `refresh [-force]` | Refreshes the feeds that are due once, for cron; `-force` takes all of them. |
| `purge` | Deletes old articles by the retention settings without waiting for a refresh. |
| `import -data <dir>` | Imports a FreshRSS installation into an empty database. |
| `import -from miniflux -source-url <url> -source-token <token> -user <name>` | Imports one account of a Miniflux server into an existing user; see "Moving from Miniflux". |
| `import -from ttrss -source-url <url> -source-user <login> -source-password <password> -user <name> [-source-opml <file>]` | Imports a Tiny Tiny RSS account into an existing user. |
| `backup -to <file>` | Copies the database while the server runs: SQLite by itself, PostgreSQL with `pg_dump`. |
| `restore -check <file>` | Checks a SQLite copy before it is put in place, without touching the database of the server. |
| `user create [-admin]\|passwd\|delete <name>`, `user list` | Manages users. Deleting a user deletes their feeds and articles; deleting the default user makes the oldest remaining user the default user and an administrator. |
| `feed add -user <name> [-category <name>] <address>` | Subscribes a user to a feed and fetches it. |
| `opml import -user <name> [<file>]`, `opml export -user <name>` | Reads subscriptions from a file or standard input; writes them to standard output. |
| `doctor` | Checks the settings and what they name, and changes nothing: the flags, the database and the version of its schema, the settings of the installation, the SMTP server (it logs in and sends no letter), the browser, the translation service (it asks for the list of models), the OpenID Connect provider (its discovery document), the feeds set to a proxy freshgo does not go through (SOCKS4 and SOCKS4A, which FreshRSS allows), and the feeds whose last refresh failed, listed. Each check gets a line: `ok`, `FAIL`, `warn` or `skip`; the command exits with 1 when one failed. `serve`, `refresh` and `purge` do not start with settings of the installation that do not read, and say how to repair them. |
| `healthcheck` | Asks the server at `-listen` whether it works, with `GET /healthz`, and exits with 1 when it does not. An address that listens on every interface is asked over loopback. The image runs it as its `HEALTHCHECK`. |
| `vapid-keys` | Prints a new pair of keys for Web Push, as lines of the configuration file; see "Web Push". |
| `completion bash\|zsh\|fish` | Prints a script that completes the commands, their actions and flags in that shell: `source <(freshgo completion bash)`, the same for zsh, `freshgo completion fish \| source`. |
| `version` | Prints the version. |

`freshgo <command> -h` lists the flags of a command.

A running server sees what `user` and `import` change in the installation settings, such as who the default user is, within five seconds.

## Settings

Every setting is a flag and an environment variable, and can be written in a configuration file as well. A flag wins over the file, the file over the environment. The help of a command shows a value of the environment as the default of its flag, except for the five that carry secrets: `-database-url`, `-smtp-url`, `-oidc-client-secret`, `-translate-key` and `-vapid-private-key`.

| Flag | Variable | Default | Meaning |
|---|---|---|---|
| `-database-url` | `FRESHGO_DATABASE_URL` | `sqlite://freshgo.sqlite` | `sqlite://<path>` or `postgres://<dsn>`. |
| `-listen` | `FRESHGO_LISTEN` | `127.0.0.1:8080` | Address the HTTP server binds to. |
| `-debug-listen` | `FRESHGO_DEBUG_LISTEN` | | Address the profiles of the Go runtime, under `/debug/pprof/`, and the Prometheus metrics, under `/metrics`, are handed out at, apart from the server and without a login: `127.0.0.1:6060`. They show what the server does and can keep it busy, so the address is not one for the public; see "Metrics". |
| `-base-url` | `FRESHGO_BASE_URL` | | Public address of the server. Set it behind a reverse proxy: links to feed icons are built from it, and WebSub needs it. |
| `-refresh-interval` | `FRESHGO_REFRESH_INTERVAL` | `10m` | How often `serve` looks for feeds that are due. |
| `-fetch-allowlist` | `FRESHGO_FETCH_ALLOWLIST` | | Internal destinations feeds may be fetched from: `host:port`, a CIDR range, or `*`, separated by commas. Without it, requests to private, loopback and reserved addresses are refused. |
| `-websub` | `FRESHGO_WEBSUB` | off | Subscribe to the WebSub hubs feeds announce. |
| `-trusted-proxies` | `FRESHGO_TRUSTED_PROXIES` | `127.0.0.0/8,::1/128` | Reverse proxies whose word is taken for who the user is and for the address of the browser: addresses or CIDR ranges, separated by commas. |
| `-oidc-client-secret` | `FRESHGO_OIDC_CLIENT_SECRET` | | Secret of the client the installation is at its OpenID Connect provider; see "Signing in through a provider". |
| `-oidc-session-duration` | `FRESHGO_OIDC_SESSION_DURATION` | `0s` | Idle timeout for persistent OpenID Connect logins. Zero uses browser-session cookies. |
| `-oidc-session-max-age` | `FRESHGO_OIDC_SESSION_MAX_AGE` | `24h` | Maximum time between provider checks for persistent OIDC logins. Must be positive when persistence is enabled. |
| `-translate-url` | `FRESHGO_TRANSLATE_URL` | | Address of the OpenAI-compatible API that translates articles, without `/chat/completions`; see "Translating articles". |
| `-translate-key` | `FRESHGO_TRANSLATE_KEY` | | Key of that API. |
| `-translate-model` | `FRESHGO_TRANSLATE_MODEL` | | Model that translates. |
| `-browser-url` | `FRESHGO_BROWSER_URL` | | Websocket of the DevTools protocol of a browser that reads the pages of the feeds set to it: `ws://host:port`; see "Pages only a browser gets". |
| `-log-level` | `FRESHGO_LOG_LEVEL` | `info` | Least level of what goes to the log: `debug`, `info`, `warn` or `error`. At `debug` every request is logged with its method, path, status and duration, without the query. The warnings and errors about a user are kept for the journal of the user at every level. |
| `-log-format` | `FRESHGO_LOG_FORMAT` | `text` | `text` or `json`. |
| `-smtp-url` | `FRESHGO_SMTP_URL` | | SMTP server for the letters that confirm e-mail addresses, reset forgotten passwords and carry the daily digest: `smtp[s]://user:password@host:port?from=address`. Without it, confirmation cannot be required and passwords are reset only by an administrator or `freshgo user passwd`. |
| `-vapid-public-key`, `-vapid-private-key`, `-vapid-subject` | `FRESHGO_VAPID_PUBLIC_KEY`, `FRESHGO_VAPID_PRIVATE_KEY`, `FRESHGO_VAPID_SUBJECT` | | The keys that sign Web Push messages, as `freshgo vapid-keys` prints them, and a `mailto:` or `https:` address push services may contact you at. All three or none; see "Web Push". |

The file is YAML, named by `-config` before the command: `freshgo -config /etc/freshgo.yaml serve`. Its keys are the names of the flags without the dash; a key that is no setting, or a value its flag does not take, stops the command before it starts. The file is read once, at start.

```yaml
database-url: postgres://freshgo:password@db/freshgo
listen: 0.0.0.0:8080
base-url: https://rss.example.org
refresh-interval: 15m
websub: true
```

The garbage collector of Go runs with `GOGC=200` unless the variable `GOGC` is set: the heap grows to three times what is in use before a collection, where the runtime of Go lets it grow to twice. An answer of the API takes about a third less time for it, and the process about 8 MB more memory. `GOGC=100` gives the memory back.

### Daily digest

With an SMTP server (`-smtp-url`), a user who has an e-mail address in the profile can tick "Send a digest of unread entries once a day" there. Nothing is offered while the server has no SMTP server or the profile has no address, and a form that asks for it anyway leaves it off.

The server looks at the users every hour. For a user whose last digest is a day old, it sends one plain-text letter, in the language of the user, with the unread entries of the reading list (feeds of priority 0 and above, as in the apps) that arrived since: the feed, the title and the link, the newest first. The letter names a hundred entries and says how many more there are. When nothing new arrived, no letter goes out and the period still moves on. The first period begins when the switch is turned on. A letter that fails is logged, and the next look tries again for the same period. Users who are kept out, or whose address is not yet confirmed, get nothing.

### Web Push

With VAPID keys, a user can switch on notifications in a browser: when a refresh brings unread entries to the reading list, the browser shows one notification with their number and the title of the newest, even while freshgo is not open. Nothing is offered while the keys are not set.

Make a pair of keys once, put them and a contact address in the settings, and restart the server:

```sh
freshgo vapid-keys
# vapid-public-key: BEl6…
# vapid-private-key: 4kW1…
```

```yaml
vapid-public-key: BEl6…
vapid-private-key: 4kW1…
vapid-subject: mailto:you@example.org
```

Then each user opens the profile, presses "Notify me in this browser" in the part "Notifications in this browser" and allows notifications; every browser is switched on on its own, and the same button switches it off. Browsers allow push on pages served over HTTPS (and on `localhost`), so freshgo has to sit behind a reverse proxy with a certificate. A new pair of keys makes the browsers subscribed with the old pair stop getting messages; they switch notifications on again.

The user gets one message per browser for a refresh, in the language of the interface; it counts the entries of the reading list that are unread (feeds of priority 0 and above, as in the apps), so entries a filter marked read are not news. A push service that no longer knows a browser (404 or 410) loses its subscription; any other failure is logged and the subscription stays. The message goes to the address the browser gave, through the same rules as feeds: an address that is internal is refused unless `-fetch-allowlist` names it. Sending is done in the background and holds the refresh back for nothing.

An app that talks to freshgo over the Google Reader API subscribes with the token of the API, through a UnifiedPush distributor such as ntfy on Android (FCM is not supported):

| Request | Answer |
|---|---|
| `GET /api/freshgo/push` | `{"vapidPublicKey": "…"}`, or 404 while the server has no VAPID keys |
| `POST /api/freshgo/push/subscribe` with `{"endpoint": "https://…", "keys": {"p256dh": "…", "auth": "…"}}` | 204; 400 for what is not a subscription, 409 beyond ten browsers and apps of a user |
| `POST /api/freshgo/push/unsubscribe` with `{"endpoint": "https://…"}` | 204 |

Each request carries `Authorization: GoogleLogin auth=<user>/<token>`, as every call of the API does. An app gets the message of new entries a browser gets, `{"kind": "entries", "title": …, "body": …, "count": 3, "newest": "1700000000000000"}`, where `newest` is the identifier of the newest entry as `stream/items/ids` gives it. Entries read, starred or otherwise changed are told to apps alone, at most once per 30 seconds, as `{"kind": "changes"}`; the app that made the change is told as well. A distributor on a home network or a tailnet has an internal address, so `-fetch-allowlist` has to name it.

### Translating articles

With a service to translate with, an open article has the action "Translate" (key `T`). The text comes a few paragraphs at a time and is shown as it comes; the action then stops the translation, and afterwards switches between the translation and the original. A translation is kept with the article until its text changes. The language is that of the interface, or the one set on the page "Reading" of the settings. Clients of the Google Reader API get the original.

The service is any API that speaks the chat completions of OpenAI. Nothing is built in: the three settings name the address of the API (without `/chat/completions`), a key and a model, and without all three nothing offers to translate.

```
FRESHGO_TRANSLATE_URL=https://routerai.ru/api/v1
FRESHGO_TRANSLATE_KEY=...
FRESHGO_TRANSLATE_MODEL=openai/gpt-6-luna
```

`openai/gpt-6-luna` is the model recommended: of the two measured on twelve articles of 1425 paragraphs in all (prose, code, tables, lists, German, Chinese and Japanese sources) it needed a second request for the fewest paragraphs and the fewest tokens. `deepseek-v4-flash` at `https://api.deepseek.com` translated all of them too, but it reasons before every answer, and freshgo sends nothing that switches the reasoning of a model off: expect several times the waiting and the tokens. The numbers are in issue #31.

The model is sent the text of the article, paragraph by paragraph, and never its markup: links, images and code stand as numbered marks and are put back as they were. What an article says therefore leaves your server for the service you named, each time you ask for a translation.

### Summaries

With the same service as for translation, an open article has the action "Summarise" (key `Y`). The model writes a summary of at most five sentences in the language of translation (the one set on the page "Reading", or else that of the interface); it is shown above the text, which a click on its title folds, and kept with the article until its text changes. The article itself is not changed, and clients of the Google Reader API and exports do not see the summary. If the model fails, the article stays as it was and says that it could not be summarised.

The form of a feed has the box "Summarise long entries" (it shows only where the service is set). For such a feed, a new entry with more than 3000 characters of text gets its summary right after it is stored; the refresh does not wait for the model and does not fail with it, and an entry that could not be summarised is only logged. The model is sent the text of the article without markup, the first 12000 characters of it, so what an article says leaves your server for the service you named, each time a summary is made.

### Label suggestions

With the same service, an open article has the action "Suggest labels". The model is sent the title, the first 6000 characters of the text without markup and the names of your labels, and answers with at most three label names, preferring yours; a new name is allowed. The names are shown under the article, each with "Add", and one "Dismiss" for all of them. Nothing is attached or made until you press "Add": the label is made then, if you have none of that name, and put on the article. A name that a category has, one that is too long, one the article has already as a label and repeats are left out. The suggestions are kept with the article until its text changes, and clients of the Google Reader API and exports do not see them. If the model fails, the article stays as it was and says that no labels could be suggested.

The page "Reading" of the settings and the form of a feed have the field "Ask the model for labels for the entries that match" (they show only where the service is set): one search a line, in the search language of the reading screen, kept beside the other filters as the action `suggest`. A new entry that a search of the user or of the feed matches gets its suggestions right after it is stored; the refresh does not wait for the model and does not fail with it, and an entry that could not be given any is only logged. What the model is sent leaves your server for the service you named, each time labels are suggested.

### Signing in through a provider

Next to the login by password, users can sign in through an OpenID Connect provider such as [Pocket ID](https://pocket-id.org):

1. At the provider, register a client (a confidential one, with a secret) whose callback address is `<public address of the server>/oidc/callback`, and choose there who may sign in. The page "Authentication" of the administration shows the address.
2. Start the server with the secret of the client in `FRESHGO_OIDC_CLIENT_SECRET` and with `-base-url`.
3. On the page "Authentication", enter the address of the provider (the issuer: the address its `/.well-known/openid-configuration` lies under) and the client ID.

The login page then has a link to the provider. At the first sign-in of an account of the provider, freshgo binds that account (the issuer and the subject of its ID token) to the user named in the claim `preferred_username`, which has to be a user name here; later sign-ins find the user by the subject, so a changed name keeps the user, and another account that takes the same name is refused. A name nobody has gets a user when "Create a user for a name the reverse proxy or the provider vouches for" is on, and is refused otherwise. Administrators are made in freshgo, unless the field "Group of administrators" names a group: then the provider decides, at every sign-in, through the claim `groups`, which the provider has to release: freshgo asks for the scope `groups` when the provider lists it, and reads the claim from the ID token or, failing that, from the userinfo endpoint. When the claim is in neither, the log says so and the user is not an administrator. The API passwords of apps are not touched.

Set `FRESHGO_OIDC_SESSION_DURATION` to a positive duration to keep new sign-ins across browser restarts. Activity renews the session and its cookie. Sign in again after enabling this setting.

For persistent sessions, `FRESHGO_OIDC_SESSION_MAX_AGE` sets the interval between provider checks. Once the interval has elapsed, the next visit to a protected page starts the provider sign-in flow. The provider can reuse its own login, and FreshGo replaces the session token after a successful check.

Changing the issuer, client ID or administrator group invalidates persistent OIDC sessions. They also require the provider and client secret to remain configured.

For actions that require recent authentication, FreshGo checks the ID token’s `auth_time`. A provider check alone does not count as a fresh login. FreshGo allows five seconds of clock skew. A missing or implausible timestamp still allows ordinary sign-in. If recent authentication cannot be confirmed, the user can authenticate again through the provider (`max_age=0`), a password or a passkey, where available. Providers that omit `auth_time` cannot confirm recent authentication.

### Signing in with a passkey

A user can sign in with a passkey (WebAuthn): the device checks that it is them, by a fingerprint, a face or a PIN, and the passkey replaces the password and the code of an authenticator app. Passkeys are bound to the address of the server, so `-base-url` has to be set to an `https://` address with a host name (`http://localhost` works for trying it out); without one the profile says passkeys are not available.

1. Log in, open "Profile" in the settings and give the new passkey a name under "Passkeys". The browser asks for the device. Adding a passkey takes a recent login, as the administration does (`reauth_time`): an older one is sent to type the password again first. A user who came through a provider and has no password can add one too.
2. The login page then has a button "Sign in with a passkey". A user can have as many passkeys as they like, one for each device, and renames or removes them in the profile. An administrator removes the passkeys of another user, who lost a device, on the page of that user; that also ends the logins of the user.
3. The page that asks an administrator for the password again (`/reauth`) takes a passkey as well.

On the page "Authentication" of the administration, "Switch off signing in by password" leaves passkeys and the provider as the only ways to sign in: the login page has no password form, `POST /login` with a password is refused, and registration and the reset of the password by a letter are closed. It cannot be switched on while the administrator who asks has no passkey and no provider to sign in through, and the last passkey of a user stays while there is no provider. The passwords for apps (Google Reader API, Fever) are not touched and keep working, and so does `freshgo user passwd`. It is also the way back in: if every administrator loses their passkeys while logins by password are off, `freshgo user passwd <name>` for an administrator (the default user or one with the administrator role) sets a password and switches logins by password on again, and says so; for any other user it only sets the password.

### Images of articles

The server can hand out the images of articles from its own address, so that the sites they lie on see the server and not the reader. The setting is on the page "System" of the administration:

- "those served over http" (the default): only the images a page served over `https` would not show at all;
- "all": every image;
- "none": the addresses stay as the feeds have them.

It holds for the web interface and for apps that read through the Google Reader API; for apps, start the server with `-base-url` so that the addresses lead to where the apps reach it. The addresses are signed: the server fetches only what it has put into an article itself. Images are passed through, not stored, and the browser is told to keep them for three days. Audio and video are not handed out.

### Pages only a browser gets

Some sites answer a request for a page with a check that only a browser passes, the "Just a moment…" of Cloudflare among them: the feed is read, and the full text of its articles cannot be taken. With a browser beside the server, a feed can have its pages read by it.

Two things are set, once for the installation: a browser that speaks the DevTools protocol runs beside the server, and the server is told where it is. In the `compose.yaml` of "Behind a reverse proxy" that is one more service, and one more setting of the server:

```yaml
services:
  freshgo:
    environment:
      FRESHGO_BROWSER_URL: ws://browser:9222
    depends_on:
      - browser

  browser:
    image: lightpanda/browser:nightly
    restart: unless-stopped
```

`docker compose up -d` then starts the browser with the server, and it comes back with it when the host starts again: nothing is started by hand. The browser publishes no port.

The address is a setting of the server, not of a feed. With it, the settings of every feed have the box "Read the pages with a browser" under "Full text of entries"; without it the box is not there. Check it for the feeds whose pages need a browser.

Without Compose, the two containers are given a network of their own:

```sh
docker network create freshgo
docker run -d --name browser --restart unless-stopped --network freshgo lightpanda/browser:nightly
docker run -d --name freshgo --restart unless-stopped --network freshgo \
  -v freshgo:/data -p 127.0.0.1:8080:8080 -e FRESHGO_BROWSER_URL=ws://browser:9222 ghcr.io/juev/freshgo
```

[Lightpanda](https://lightpanda.io) is the lightest browser that was tried: about 30 MiB idle and a few hundred while it reads a page. The headless shell of Chrome works the same way, started with one flag: `chromedp/headless-shell --disable-blink-features=AutomationControlled`. Every page is opened in a tab that knows nothing of the pages before it. A page takes seconds instead of a fraction of one, and the browser reads one page at a time, so set it for the feeds that need it and not for all.

The browser goes its own way to the network. The proxy of the installation, and the proxy, cookies and user agent of the feed, do not apply to it: a check is passed by the address and the signs of the browser itself, and in the trial it was not passed through a proxy. The address of an article is held to the address rules of every request before the browser gets it, but what a page then loads is the browser's own matter: keep the browser where it reaches nothing internal that a page of the web must not see. A container reaches what its host reaches unless a firewall says otherwise, so that is a matter of the rules of the host, not of the network above. The port of the browser needs no publishing and must not be reachable from outside: whoever reaches it drives the browser.

A check that wants a click or a puzzle is not passed. The article then keeps the text of the feed, and "Full text" says that the page stays behind a check.

### Proxy

An administrator sets one proxy for all feeds on the page "System" of the administration: `http://`, `https://`, `socks5://` or `socks5h://`, with `user:password@` when it asks for them. Feeds, the pages of their articles and icons are then fetched through it, from the next request on. A feed keeps a proxy of its own, and can be set to go through none. A feed imported from FreshRSS may have a SOCKS4 or SOCKS4A proxy, which freshgo does not go through: `import` and `doctor` name such feeds, and the page of the feed says it fails until another kind is chosen. Its icon is fetched the way the feed is.

When only a few feeds need the proxy, mark it on the same page as being for the feeds that choose it. Everything is then fetched directly, except the feeds whose settings say "That of the installation" under "Proxy": the address is typed once, for the installation, and not for every feed. A feed that chose the proxy fails with a message about it when the installation has none; it is not fetched directly instead.

Whether a feed needs the proxy can be found out in its settings: "Check that the feed answers" requests it without a proxy and through every proxy there is, and shows what each came to. A site that refuses the address of the server answers through the proxy and not directly; a feed that is gone answers by neither.

The proxy of the environment (`HTTP_PROXY`) is not used.

### WebSub

With `-websub` and a `-base-url` that hubs can reach, a feed that announces a hub, in its document or in the `Link` headers of the answer, is subscribed to at the next refresh, and new articles arrive when the hub pushes them; it is also polled hourly unless its own period is longer. The path `/websub/` must be reachable from outside without authentication. Pushes are accepted only with a valid signature. Without a public address the server logs one warning and polls all feeds as usual.

### Metrics

With `-debug-listen`, `/metrics` at that address has, besides the metrics of the Go runtime and of the process:

| Metric | What it is |
|---|---|
| `freshgo_refresh_feed_duration_seconds{result}` | How long the refresh of a feed took, a histogram by `result`: `refreshed`, `unchanged` (the site answered 304) or `failed`. Its `_count` is the number of feeds. |
| `freshgo_refresh_entries_total{change}` | Articles the refresh stored, `new` or `updated`. |
| `freshgo_refresh_last_run_timestamp_seconds` | When the last refresh of the feeds of every user ended, in Unix seconds; 0 before the first. |
| `freshgo_http_requests_total{code}` | Requests the server answered, by status. |
| `freshgo_database_size_bytes` | Size of the database, read at each scrape: the SQLite file without its `-wal`, or the PostgreSQL database. |

### Paths the server answers

`/healthz` (whether the server works, without a login: 200 while the database answers, 503 when it does not answer within two seconds, with the error in the log; the JSON says, as `lastRefresh`, when the last refresh of the feeds of every user ended), `/accounts/` and `/reader/` (Google Reader API), `/api/greader.php` (the same API at the FreshRSS path), `/api/fever.php` (Fever API, when switched on), `/favicon/` (feed icons), `/websub/` (when WebSub is on), `/api/misc.php` (extensions). Every other path belongs to the web interface.

## Development

```sh
make test               # unit tests, SQLite only
make test-integration   # the same tests on SQLite and on a PostgreSQL started in Docker
make lint
make test-e2e           # needs Chrome: the interface in a headless browser, keyboard only, with accessibility checks
```

`make lint` runs the `golangci-lint` that is installed; CI runs v2.14.0 (`.github/workflows/ci.yml`), and a local one of another version may find more or less.

GitHub Actions runs the lint, the integration tests, the browser tests and a trial build of the release on every push to `main` and on every pull request (`.github/workflows/ci.yml`). A release is a tag:

```sh
git tag v1.2.3
git push origin v1.2.3
```

[GoReleaser](https://goreleaser.com) then builds the binaries, publishes the GitHub release with the archives and a changelog made from the commit messages, and pushes the image for both platforms to `ghcr.io` (`.goreleaser.yaml`, `.github/workflows/release.yml`). `goreleaser release --snapshot --clean` does the same locally without publishing anything.

Behaviour is checked against a real FreshRSS 1.30.1: `testdata/reference/` holds what it produced from a fixed corpus of feeds and what it answered to a list of API requests; `testdata/reference/README.md` says how to regenerate it. The contracts are in `docs/specs/`.

## License

AGPL-3.0, as FreshRSS, whose behaviour this code follows.
