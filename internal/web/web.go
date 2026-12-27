// Package web is the web interface of freshgo: pages rendered by the server,
// every action a link or a form, with a script on top that makes them
// quicker to use from the keyboard. The contract is docs/specs/web.md.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/juev/freshgo/internal/authguard"
	"github.com/juev/freshgo/internal/events"
	"github.com/juev/freshgo/internal/hooks"
	"github.com/juev/freshgo/internal/mediaproxy"
	"github.com/juev/freshgo/internal/refresh"
	"github.com/juev/freshgo/internal/store"
	"github.com/juev/freshgo/internal/translate"
	"github.com/juev/freshgo/internal/web/i18n"
)

//go:embed static
var staticFiles embed.FS

// StaticPath is where the stylesheet and the script are served from.
const StaticPath = "/static/"

// Options are what the interface works with.
type Options struct {
	DB  *store.Store
	Log *slog.Logger
	// Refresher fetches feeds when a page asks for it.
	Refresher *refresh.Refresher
	// Hooks are the extension points pages call; nil stands for none.
	Hooks *hooks.Registry
	// BaseURL is the public address of the server, empty when unknown. Its
	// path, if it has one, is where a reverse proxy has put the interface:
	// links start with it, requests arrive without it.
	BaseURL string
	// Version is shown on the about page.
	Version string
	// Mailer sends letters; nil when the server was given no SMTP server,
	// and then nothing that needs a letter is offered.
	Mailer Mailer
	// FetchAllowlist are the internal addresses feeds may be fetched from,
	// shown to administrators.
	FetchAllowlist []string
	// TrustedProxies are the reverse proxies whose word is taken for who
	// the user is, when the installation tells users apart that way.
	TrustedProxies []netip.Prefix
	// Images fetches the images of entries the server hands out from its
	// own address; nil, and it hands out none.
	Images Fetcher
	// Services sends entries to the services that take them from the server
	// (share.go); nil, and entries are sent by the browser alone.
	Services Fetcher
	// Sources reads the accounts users import from other servers
	// (transfer.go); nil, and the page offers no such import. The addresses
	// it may reach are those of the guard of its client.
	Sources Fetcher
	// OIDCClientSecret is the secret of the client the settings name at an
	// OpenID Connect provider; empty when the server was given none, and
	// then nobody signs in through a provider.
	OIDCClientSecret string
	// OIDCSessionDuration makes OIDC sessions persistent for this idle period.
	OIDCSessionDuration time.Duration
	// OIDCSessionMaxAge limits how long a persistent OIDC login can go between provider checks.
	OIDCSessionMaxAge time.Duration
	// Translator translates entries; nil when the server was given no
	// service for it, and then no entry offers to be translated.
	Translator *translate.Translator
	// PushKey is the public VAPID key of the installation; empty when it has
	// none, and then no browser is offered notifications.
	PushKey string
	// Guard counts the failures of a login; the server shares it with the
	// API, so that moving from one to the other does not start the count
	// anew. Nil, and the interface has one of its own.
	Guard *authguard.Guard
	// Events tells the open pages of a user that entries of theirs changed;
	// nil, and pages look for changes now and then.
	Events *events.Broker
}

// Handler serves the interface.
type Handler struct {
	db        *store.Store
	log       *slog.Logger
	refresher *refresh.Refresher
	// translator is nil when entries are not translated.
	translator *translate.Translator
	// pushKey is empty when notifications are not offered.
	pushKey string
	hooks   *hooks.Registry
	baseURL string
	// prefix is the path of the public address, without a trailing slash.
	prefix  string
	version string
	texts   *i18n.Bundle
	pages   pages
	// assets maps the name of a static file to what its address ends with
	// to tell its versions apart.
	assets    map[string]string
	mux       *http.ServeMux
	proxies   []netip.Prefix
	allowlist []string
	mailer    Mailer
	// crossOrigin turns down requests that change something and come from
	// another site.
	crossOrigin *http.CrossOriginProtection
	guard       *authguard.Guard
	// codeLogins are the logins that wait for the code of an app.
	codeLogins codeLogins
	// ceremonies are the challenges given to authenticators of passkeys
	// whose answers are awaited.
	ceremonies ceremonies
	// undos are the last actions of users that can be taken back.
	undos undoing
	// letters holds back letters to one user after the first few.
	letters authguard.Guard
	// registrants holds back registrations from one address after the
	// first few, registered caps them for everybody.
	registrants authguard.Guard
	registered  window
	decoys      authguard.Decoys
	now         func() time.Time
	images      Fetcher
	// services is Options.Services.
	services Fetcher
	// sources is Options.Sources.
	sources Fetcher
	// oidcSecret and oidc are what signing in through a provider takes.
	oidcSecret          string
	oidcSessionDuration time.Duration
	oidcSessionMaxAge   time.Duration
	oidc                oidcProviders
	// versions are the versions of the public documents handed out.
	versions versions
	// events is Options.Events; heartbeat is how often a stream of them
	// says it is there when there is nothing to tell.
	events    *events.Broker
	heartbeat time.Duration
}

// New returns the interface, or an error when what is built into the binary
// does not hold together.
func New(o Options) (*Handler, error) {
	guard := o.Guard
	if guard == nil {
		guard = &authguard.Guard{}
	}
	h := &Handler{
		db: o.DB, log: o.Log, refresher: o.Refresher, translator: o.Translator, pushKey: o.PushKey, baseURL: o.BaseURL, version: o.Version, assets: map[string]string{},
		proxies: o.TrustedProxies, allowlist: o.FetchAllowlist, mailer: o.Mailer, crossOrigin: http.NewCrossOriginProtection(), now: time.Now, hooks: o.Hooks,
		guard: guard, events: o.Events, heartbeat: heartbeat,
	}
	if h.hooks == nil {
		h.hooks = &hooks.Registry{}
	}
	h.images = o.Images
	h.services = o.Services
	h.sources = o.Sources
	h.oidcSessionDuration = o.OIDCSessionDuration
	h.oidcSessionMaxAge = o.OIDCSessionMaxAge
	if h.oidcSessionMaxAge == 0 {
		h.oidcSessionMaxAge = 24 * time.Hour
	}
	h.oidcSecret, h.oidc.client = o.OIDCClientSecret, &http.Client{Timeout: oidcTimeout}
	if o.BaseURL != "" {
		public, err := url.Parse(o.BaseURL)
		if err != nil {
			return nil, err
		}
		h.prefix = strings.TrimSuffix(public.Path, "/")
		// Behind a reverse proxy the Host of a request need not be the
		// one the browser sees; the public address is.
		if err := h.crossOrigin.AddTrustedOrigin(public.Scheme + "://" + public.Host); err != nil {
			return nil, err
		}
	}
	h.crossOrigin.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.fail(w, r, http.StatusForbidden)
	}))
	var err error
	if h.texts, err = i18n.Load(); err != nil {
		return nil, err
	}
	if h.pages, err = loadPages(); err != nil {
		return nil, err
	}
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		return nil, err
	}
	err = fs.WalkDir(static, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := fs.ReadFile(static, name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(content)
		h.assets[name] = hex.EncodeToString(sum[:6])
		return nil
	})
	if err != nil {
		return nil, err
	}

	h.mux = http.NewServeMux()
	files := http.StripPrefix(StaticPath, http.FileServerFS(static))
	h.mux.HandleFunc("GET "+StaticPath, func(w http.ResponseWriter, r *http.Request) {
		// An address that names the version it wants never changes what it
		// answers with.
		name := strings.TrimPrefix(r.URL.Path, StaticPath)
		if version, known := h.assets[name]; known && r.URL.Query().Get("v") == version {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
	h.mux.HandleFunc("GET /{$}", h.protect(readers, h.reader(streamMain)))
	h.mux.HandleFunc("GET /feeds/{id}", h.protect(readers, h.reader(streamFeed)))
	h.mux.HandleFunc("GET /categories/{id}", h.protect(readers, h.reader(streamCategory)))
	h.mux.HandleFunc("GET /labels/{id}", h.protect(readers, h.reader(streamLabel)))
	h.mux.HandleFunc("GET /queries/{id}", h.protect(readers, h.reader(streamQuery)))
	h.mux.HandleFunc("POST /queries", h.protect(members, h.saveQuery))
	h.mux.HandleFunc("GET /settings/queries", h.protect(members, h.queriesPage))
	h.mux.HandleFunc("GET /settings/queries/{n}", h.protect(members, h.queryPage))
	h.mux.HandleFunc("POST /settings/queries/{n}", h.protect(members, h.editQuery))
	h.mux.HandleFunc("GET /shared/{file}", h.sharedFile)
	h.mux.HandleFunc("GET /api/query.php", h.legacyQuery)
	h.mux.HandleFunc("GET /rss", h.userFeed("rss"))
	h.mux.HandleFunc("GET /opml", h.userFeed("opml"))
	h.mux.HandleFunc("GET /i/", h.legacyIndex)
	h.mux.HandleFunc("GET /entries/{id}", h.protect(readers, h.entry))
	h.mux.HandleFunc("POST /entries/{id}/read", h.protect(members, h.markEntry))
	h.mux.HandleFunc("POST /entries/{id}/star", h.protect(members, h.starEntry))
	h.mux.HandleFunc("POST /entries/{id}/fulltext", h.protect(members, h.fullTextEntry))
	h.mux.HandleFunc("POST /entries/{id}/translate", h.protect(members, h.translateEntry))
	h.mux.HandleFunc("POST /entries/{id}/summary", h.protect(members, h.summariseEntry))
	h.mux.HandleFunc("POST /entries/{id}/label-suggestions", h.protect(members, h.suggestLabels))
	h.mux.HandleFunc("POST /entries/{id}/label-suggestions/add", h.protect(members, h.addSuggestedLabel))
	h.mux.HandleFunc("POST /entries/{id}/label-suggestions/dismiss", h.protect(members, h.dismissSuggestedLabels))
	h.mux.HandleFunc("POST /entries/{id}/labels", h.protect(members, h.labelEntry))
	h.mux.HandleFunc("POST /entries/{id}/save", h.protect(members, h.saveEntry))
	h.mux.HandleFunc("POST /read-all", h.protect(members, h.markAll))
	h.mux.HandleFunc("POST /undo", h.protect(members, h.undo))
	h.mux.HandleFunc("POST /settings/view", h.protect(members, h.saveView))
	h.mux.HandleFunc("POST /refresh", h.protect(readers, h.refreshNow))
	h.mux.HandleFunc("GET /palette", h.protect(readers, h.palette))
	h.mux.HandleFunc("GET /subscriptions", h.protect(members, h.subscriptions))
	h.mux.HandleFunc("GET /subscriptions/add", h.protect(members, h.addPage))
	h.mux.HandleFunc("GET /subscriptions/problems", h.protect(members, h.problems))
	h.mux.HandleFunc("GET /subscriptions/transfer", h.protect(members, h.transferPage))
	h.mux.HandleFunc("POST /subscriptions/import", h.protect(members, h.importFile))
	h.mux.HandleFunc("POST /subscriptions/import-server", h.protect(members, h.importServer))
	h.mux.HandleFunc("POST /subscriptions/export", h.protect(members, h.exportFiles))
	h.mux.HandleFunc("POST /subscriptions/feeds", h.protect(members, h.addFeed))
	h.mux.HandleFunc("GET /subscriptions/feeds/{id}", h.protect(members, h.feedPage))
	h.mux.HandleFunc("POST /subscriptions/feeds/{id}", h.protect(members, h.saveFeed))
	h.mux.HandleFunc("POST /subscriptions/feeds/{id}/preview", h.protect(members, h.previewFeed))
	h.mux.HandleFunc("POST /subscriptions/feeds/{id}/check", h.protect(members, h.checkFeed))
	h.mux.HandleFunc("POST /subscriptions/feeds/{id}/refresh", h.protect(members, h.feedAction(h.refreshFeed)))
	h.mux.HandleFunc("POST /subscriptions/feeds/{id}/reload", h.protect(members, h.feedAction(h.reloadFeed)))
	h.mux.HandleFunc("POST /subscriptions/feeds/{id}/truncate", h.protect(members, h.feedAction(h.truncateFeed)))
	h.mux.HandleFunc("POST /subscriptions/feeds/{id}/delete", h.protect(members, h.deleteFeed))
	h.mux.HandleFunc("POST /subscriptions/categories", h.protect(members, h.createCategory))
	h.mux.HandleFunc("GET /subscriptions/categories/{id}", h.protect(members, h.categoryPage))
	h.mux.HandleFunc("POST /subscriptions/categories/{id}", h.protect(members, h.saveCategory))
	h.mux.HandleFunc("POST /subscriptions/categories/{id}/delete", h.protect(members, h.categoryAction(h.deleteCategory)))
	h.mux.HandleFunc("POST /subscriptions/categories/{id}/empty", h.protect(members, h.categoryAction(h.emptyCategory)))
	h.mux.HandleFunc("POST /subscriptions/categories/{id}/opml", h.protect(members, h.categoryAction(h.refreshCategoryOPML)))
	h.mux.HandleFunc("POST /subscriptions/labels", h.protect(members, h.createLabel))
	h.mux.HandleFunc("GET /subscriptions/labels/{id}", h.protect(members, h.labelPage))
	h.mux.HandleFunc("POST /subscriptions/labels/{id}", h.protect(members, h.saveLabel))
	h.mux.HandleFunc("POST /subscriptions/labels/{id}/preview", h.protect(members, h.previewLabel))
	h.mux.HandleFunc("POST /subscriptions/labels/{id}/delete", h.protect(members, h.deleteLabel))
	h.mux.HandleFunc("GET /stats", h.protect(members, h.statsOverview))
	h.mux.HandleFunc("GET /stats/repartition", h.protect(members, h.statsRepartition))
	h.mux.HandleFunc("GET /stats/unread", h.protect(members, h.statsUnread))
	h.mux.HandleFunc("GET /settings/display", h.protect(members, h.displayPage))
	h.mux.HandleFunc("POST /settings/display", h.protect(members, h.saveDisplay))
	h.mux.HandleFunc("GET /settings/reading", h.protect(members, h.readingPage))
	h.mux.HandleFunc("POST /settings/reading", h.protect(members, h.saveReading))
	h.mux.HandleFunc("GET /settings/filtering", h.protect(members, h.filteringPage))
	h.mux.HandleFunc("POST /settings/filtering", h.protect(members, h.saveFiltering))
	h.mux.HandleFunc("GET /settings/archiving", h.protect(members, h.archivingPage))
	h.mux.HandleFunc("POST /settings/archiving", h.protect(members, h.saveArchiving))
	h.mux.HandleFunc("POST /settings/archiving/purge", h.protect(members, h.purgeNow))
	h.mux.HandleFunc("GET /settings/integrations", h.protect(members, h.integrationsPage))
	h.mux.HandleFunc("POST /settings/integrations", h.protect(members, h.saveIntegrations))
	h.mux.HandleFunc("GET /settings/privacy", h.protect(members, h.privacyPage))
	h.mux.HandleFunc("POST /settings/privacy", h.protect(members, h.savePrivacy))
	h.mux.HandleFunc("POST "+pushPath, h.protect(members, h.subscribePush))
	h.mux.HandleFunc("POST "+pushDeletePath, h.protect(members, h.unsubscribePush))
	h.mux.HandleFunc("GET "+workerPath, h.worker)
	h.mux.HandleFunc("GET /settings/profile", h.protect(members, h.profilePage))
	h.mux.HandleFunc("POST /settings/profile", h.protect(members, h.saveProfile))
	h.mux.HandleFunc("POST /settings/profile/token", h.protect(members, h.regenerateToken))
	h.mux.HandleFunc("POST /settings/profile/password", h.protect(members, h.changePassword))
	h.mux.HandleFunc("POST /settings/profile/totp", h.protect(members, h.changeTOTP))
	h.mux.HandleFunc("POST /settings/profile/api-password", h.protect(members, h.changeAPIPassword))
	h.mux.HandleFunc("POST "+passkeyBeginPath, h.protect(members, h.beginPasskey))
	h.mux.HandleFunc("POST "+passkeyFinishPath, h.protect(members, h.finishPasskey))
	h.mux.HandleFunc("POST /settings/profile/passkeys/{id}/rename", h.protect(members, h.renamePasskey))
	h.mux.HandleFunc("POST /settings/profile/passkeys/{id}/delete", h.protect(members, h.deletePasskey))
	h.mux.HandleFunc("POST /settings/profile/delete", h.protect(members, h.deleteAccount))
	h.mux.HandleFunc("GET /log", h.protect(members, h.journal))
	h.mux.HandleFunc("POST /log/clear", h.protect(members, h.clearJournal))
	h.mux.HandleFunc("GET "+mediaproxy.Path+"{digest}/{address}", h.media)
	h.mux.HandleFunc("POST "+passkeyLoginBeginPath, h.beginPasskeyLogin)
	h.mux.HandleFunc("POST "+passkeyLoginFinishPath, h.finishPasskeyLogin)
	h.mux.HandleFunc("GET /oidc/login", h.oidcLogin)
	h.mux.HandleFunc("GET "+oidcCallbackPath, h.oidcCallback)
	h.mux.HandleFunc("POST "+passkeyReauthBeginPath, h.protect(members, h.beginPasskeyReauth))
	h.mux.HandleFunc("POST "+passkeyReauthFinishPath, h.protect(members, h.finishPasskeyReauth))
	h.mux.HandleFunc("GET /reauth", h.protect(members, h.reauthPage))
	h.mux.HandleFunc("POST /reauth", h.protect(members, h.reauth))
	h.mux.HandleFunc("GET /admin/users", h.administrators(h.usersPage))
	h.mux.HandleFunc("POST /admin/users", h.administrators(h.createUser))
	h.mux.HandleFunc("GET /admin/users/{name}", h.administrators(h.userPage))
	h.mux.HandleFunc("POST /admin/users/{name}", h.administrators(h.updateUser))
	h.mux.HandleFunc("POST /admin/users/{name}/passkeys/delete", h.administrators(h.removeUserPasskeys))
	h.mux.HandleFunc("GET /admin/system", h.administrators(h.systemPage))
	h.mux.HandleFunc("POST /admin/system", h.administrators(h.saveSystem))
	h.mux.HandleFunc("GET /admin/authentication", h.administrators(h.authenticationPage))
	h.mux.HandleFunc("POST /admin/authentication", h.administrators(h.saveAuthentication))
	h.mux.HandleFunc("GET /settings/keys", h.protect(members, h.keysPage))
	h.mux.HandleFunc("POST /settings/keys", h.protect(members, h.saveKeys))
	h.mux.HandleFunc("GET /about", h.about)
	h.mux.HandleFunc("GET "+manifestPath, h.manifest)
	h.mux.HandleFunc("GET /register", h.registerPage)
	h.mux.HandleFunc("POST /register", h.register)
	h.mux.HandleFunc("GET /validate-email", h.validateEmail)
	h.mux.HandleFunc("POST /validate-email/resend", h.protect(members, h.resendValidation))
	h.mux.HandleFunc("GET /tos", h.termsPage)
	h.mux.HandleFunc("GET /reset", h.resetPassword)
	h.mux.HandleFunc("POST /reset", h.sendReset)
	h.mux.HandleFunc("POST /reset/password", h.saveReset)
	h.mux.HandleFunc("GET /login", h.loginPage)
	h.mux.HandleFunc("POST /login", h.login)
	h.mux.HandleFunc("POST /login/code", h.loginCode)
	h.mux.HandleFunc("POST /logout", h.logout)
	if h.events != nil {
		h.mux.HandleFunc("GET "+eventsPath, h.eventStream)
	}
	return h, nil
}

// contentSecurityPolicy lets a page load its own stylesheet and script and
// nothing else that runs; entries bring pictures, sound and frames from
// anywhere.
const contentSecurityPolicy = "default-src 'self'; img-src * data: blob:; media-src *; frame-src *; " +
	"object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

// hsts tells a browser that reached the server over HTTPS to come back only
// that way for a year.
const hsts = "max-age=31536000"

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Content-Security-Policy", contentSecurityPolicy)
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "same-origin")
	if h.secure(r) {
		header.Set("Strict-Transport-Security", hsts)
	}

	// Static files and the images of entries are the same for everybody.
	if !strings.HasPrefix(r.URL.Path, StaticPath) && !strings.HasPrefix(r.URL.Path, mediaproxy.Path) {
		system, err := h.db.System(r.Context())
		if err != nil {
			h.broken(w, r, err)
			return
		}
		s := &request{system: system}
		s.who, err = h.identify(w, r, s)
		if err != nil {
			h.broken(w, r, err)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), requestKey{}, s))
	}
	h.crossOrigin.Handler(http.HandlerFunc(h.route)).ServeHTTP(w, r)
}

// route hands a request to its page.
func (h *Handler) route(w http.ResponseWriter, r *http.Request) {
	if !isText(r.URL.Query()) {
		h.fail(w, r, http.StatusBadRequest)
		return
	}
	// The mux answers what it has no page for in plain text; ask it first
	// who would handle the request.
	if _, pattern := h.mux.Handler(r); pattern == "" {
		status := http.StatusNotFound
		if h.knowsPath(r) {
			status = http.StatusMethodNotAllowed
		}
		h.fail(w, r, status)
		return
	}
	h.mux.ServeHTTP(w, r)
}

// knowsPath reports whether the path of a request has a handler for some
// other method.
func (h *Handler) knowsPath(r *http.Request) bool {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		if method == r.Method {
			continue
		}
		probe := r.Clone(r.Context())
		probe.Method = method
		if _, pattern := h.mux.Handler(probe); pattern != "" {
			return true
		}
	}
	return false
}

// url returns the address of a page of the interface as links have to
// spell it.
func (h *Handler) url(p string) string {
	return h.prefix + p
}

// asset returns the address of a static file, which changes when the file does.
func (h *Handler) asset(name string) string {
	return h.url(path.Join(StaticPath, name)) + "?v=" + h.assets[name]
}

func (h *Handler) about(w http.ResponseWriter, r *http.Request) {
	v := h.view(r, "about", "about.heading")
	api := h.baseURL
	if api == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		api = scheme + "://" + r.Host
	}
	v.Data = struct{ Version, API string }{h.version, api}
	h.render(w, r, http.StatusOK, "about", v)
}

// manifestPath is where the web application manifest is served.
const manifestPath = "/manifest.webmanifest"

// manifestIcons are the icons a phone or a desktop takes for the installed
// application: the ones it shows as they are, and one it cuts to the shape
// of its own icons.
var manifestIcons = []struct{ file, sizes, purpose string }{
	{"icon-192.png", "192x192", "any"},
	{"icon-512.png", "512x512", "any"},
	{"icon-maskable-512.png", "512x512", "maskable"},
}

// manifest tells a browser how freshgo is installed as an application of
// its own: under the name of the installation, in a window without the
// bars of a browser, opening the reading screen. It asks for no login: a
// browser fetches it before anybody has logged in, and it says no more than
// the login page does.
func (h *Handler) manifest(w http.ResponseWriter, r *http.Request) {
	type icon struct {
		Src     string `json:"src"`
		Sizes   string `json:"sizes"`
		Type    string `json:"type"`
		Purpose string `json:"purpose"`
	}
	start := h.url("/")
	m := struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
		StartURL  string `json:"start_url"`
		Scope     string `json:"scope"`
		Display   string `json:"display"`
		Icons     []icon `json:"icons"`
	}{ID: start, Name: state(r).system.Title, ShortName: state(r).system.Title, StartURL: start, Scope: start, Display: "standalone"}
	for _, i := range manifestIcons {
		m.Icons = append(m.Icons, icon{Src: h.asset(i.file), Sizes: i.sizes, Type: "image/png", Purpose: i.purpose})
	}
	data, err := json.Marshal(m)
	if err != nil {
		h.broken(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/manifest+json")
	// The name is the administrator's to change.
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

// fail answers with the page of an HTTP error.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, status int) {
	key := "error.500"
	switch status {
	case http.StatusBadRequest:
		key = "error.400"
	case http.StatusForbidden:
		key = "error.403"
	case http.StatusNotFound:
		key = "error.404"
	case http.StatusMethodNotAllowed:
		key = "error.405"
	}
	v := h.view(r, "", key+".heading")
	v.Data = struct{ Text string }{v.T(key + ".text")}
	h.render(w, r, status, "error", v)
}

// broken logs what went wrong on the server and answers with the page that
// says so.
func (h *Handler) broken(w http.ResponseWriter, r *http.Request, err error) {
	// The reader went away: nobody is left to answer.
	if r.Context().Err() != nil && errors.Is(err, r.Context().Err()) {
		return
	}
	h.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	h.fail(w, r, http.StatusInternalServerError)
}
