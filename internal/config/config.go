// Package config reads freshgo settings from flags and environment variables.
package config

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Environment variable names. A flag given on the command line wins over the
// variable, the variable wins over the default.
const (
	EnvDatabaseURL = "FRESHGO_DATABASE_URL"
	EnvListen      = "FRESHGO_LISTEN"
	EnvBaseURL     = "FRESHGO_BASE_URL"
	// EnvDebugListen names the address the profiles of the runtime and the
	// metrics are handed out at.
	EnvDebugListen = "FRESHGO_DEBUG_LISTEN"
	// EnvFetchAllowlist and EnvRefreshInterval are read by the commands that
	// refresh feeds.
	EnvFetchAllowlist  = "FRESHGO_FETCH_ALLOWLIST"
	EnvRefreshInterval = "FRESHGO_REFRESH_INTERVAL"
	// EnvWebSub switches WebSub on with a value strconv.ParseBool takes for true.
	EnvWebSub = "FRESHGO_WEBSUB"
	// EnvSMTPURL names the server letters are sent through.
	EnvSMTPURL = "FRESHGO_SMTP_URL"
	// EnvOIDCClientSecret is the secret of the client the installation is
	// at its OpenID Connect provider.
	EnvOIDCClientSecret    = "FRESHGO_OIDC_CLIENT_SECRET"
	EnvOIDCSessionDuration = "FRESHGO_OIDC_SESSION_DURATION"
	EnvOIDCSessionMaxAge   = "FRESHGO_OIDC_SESSION_MAX_AGE"
	// EnvTranslateURL, EnvTranslateKey and EnvTranslateModel name the
	// service that translates entries: the address of an OpenAI-compatible
	// API, its key and a model.
	EnvTranslateURL   = "FRESHGO_TRANSLATE_URL"
	EnvTranslateKey   = "FRESHGO_TRANSLATE_KEY"
	EnvTranslateModel = "FRESHGO_TRANSLATE_MODEL"
	// EnvVAPIDPublicKey, EnvVAPIDPrivateKey and EnvVAPIDSubject name the
	// keys the server signs Web Push messages with and who to contact about
	// them.
	EnvVAPIDPublicKey  = "FRESHGO_VAPID_PUBLIC_KEY"
	EnvVAPIDPrivateKey = "FRESHGO_VAPID_PRIVATE_KEY"
	EnvVAPIDSubject    = "FRESHGO_VAPID_SUBJECT"
	// EnvBrowserURL names the browser that reads the pages a request does
	// not get: the websocket of its DevTools protocol.
	EnvBrowserURL = "FRESHGO_BROWSER_URL"
	// EnvTrustedProxies is read by the web interface.
	EnvTrustedProxies = "FRESHGO_TRUSTED_PROXIES"
	// EnvLogLevel and EnvLogFormat say what the log holds and how it is
	// written.
	EnvLogLevel  = "FRESHGO_LOG_LEVEL"
	EnvLogFormat = "FRESHGO_LOG_FORMAT"
)

const (
	defaultDatabaseURL = "sqlite://freshgo.sqlite"
	defaultListen      = "127.0.0.1:8080"
	// defaultRefreshInterval is on the order of the cron period FreshRSS is
	// usually run with.
	defaultRefreshInterval = 10 * time.Minute
	// defaultTrustedProxies is a reverse proxy on the same machine, as in
	// FreshRSS.
	defaultTrustedProxies = "127.0.0.0/8,::1/128"
)

// Driver identifies a database engine.
type Driver string

const (
	DriverSQLite   Driver = "sqlite"
	DriverPostgres Driver = "postgres"
)

// Config holds the settings shared by all subcommands.
type Config struct {
	// DatabaseURL is sqlite://<path> or postgres://<dsn>.
	DatabaseURL string
	// Listen is the address the HTTP server binds to.
	Listen string
	// DebugListen is the address the profiles of the Go runtime and the
	// metrics are handed out at, apart from the server. Empty: they are not
	// handed out.
	DebugListen string
	// BaseURL is the public address of the server, without a trailing slash.
	// Empty means it is unknown: links are built from the request, WebSub is off.
	BaseURL string
	// FetchAllowlist names, separated by commas, the internal destinations
	// feeds may be fetched from: "host:port", "ip:port", a CIDR range, or
	// "*" for all of them. Without it requests to private and loopback
	// addresses are refused.
	FetchAllowlist string
	// RefreshInterval is how often the server looks for feeds that are due.
	RefreshInterval time.Duration
	// WebSub makes the server subscribe to the hubs feeds announce, so that
	// new entries are pushed to it. It needs a BaseURL hubs can reach.
	WebSub bool
	// TrustedProxies names, separated by commas, the addresses and CIDR
	// ranges of the reverse proxies whose word is taken for who the user
	// is, when users are told apart by the proxy.
	TrustedProxies string
	// SMTPURL is the server letters are sent through, empty for none:
	// smtp://user:password@host:port?from=address, or smtps://.
	SMTPURL string
	// OIDCClientSecret is the secret the OpenID Connect provider gave the
	// client named in the settings of the installation; without it nobody
	// signs in through a provider.
	OIDCClientSecret string
	// OIDCSessionDuration is the idle timeout for persistent OIDC sessions.
	// Zero keeps browser-only sessions.
	OIDCSessionDuration time.Duration
	// OIDCSessionMaxAge limits time between provider checks for persistent logins.
	OIDCSessionMaxAge time.Duration
	// TranslateURL, TranslateKey and TranslateModel name the service that
	// translates entries: the address of an OpenAI-compatible API without
	// "/chat/completions", its key and a model. All empty, and nothing is
	// translated.
	TranslateURL, TranslateKey, TranslateModel string
	// VAPIDPublicKey and VAPIDPrivateKey are the pair of keys, base64url as
	// "freshgo vapid-keys" prints them, that Web Push messages are signed
	// with; VAPIDSubject is the mailto: or https: address the push services
	// may contact the operator at. All empty, and no push is offered.
	VAPIDPublicKey, VAPIDPrivateKey, VAPIDSubject string
	// BrowserURL is the websocket of the DevTools protocol of a browser
	// that runs already, for the feeds whose pages only a browser gets.
	// Empty: no page is read by a browser.
	BrowserURL string
	// LogLevel is the least level a record of the log needs: debug, info,
	// warn or error; empty is info. At debug every request is logged.
	LogLevel string
	// LogFormat is text or json; empty is text.
	LogFormat string

	// invalid is what was wrong with the environment, reported by Validate.
	invalid error
}

// Bind registers the shared flags on fs. Defaults come from getenv, so the
// precedence flag > environment > built-in default falls out of flag parsing.
func Bind(fs *flag.FlagSet, getenv func(string) string) *Config {
	c := &Config{}
	fs.StringVar(&c.DatabaseURL, "database-url", envOr(getenv, EnvDatabaseURL, defaultDatabaseURL),
		"database: sqlite://<path> or postgres://<dsn> ($"+EnvDatabaseURL+")")
	fs.StringVar(&c.Listen, "listen", envOr(getenv, EnvListen, defaultListen),
		"HTTP listen address ($"+EnvListen+")")
	fs.StringVar(&c.DebugListen, "debug-listen", getenv(EnvDebugListen),
		"address to hand out the profiles of the Go runtime at, under /debug/pprof/, and the metrics, under /metrics; empty for none ($"+EnvDebugListen+")")
	fs.StringVar(&c.BaseURL, "base-url", getenv(EnvBaseURL),
		"public URL of the server ($"+EnvBaseURL+")")
	fs.StringVar(&c.FetchAllowlist, "fetch-allowlist", getenv(EnvFetchAllowlist),
		"internal addresses feeds may be fetched from, comma-separated: host:port, CIDR or * ($"+EnvFetchAllowlist+")")
	interval := defaultRefreshInterval
	if v := getenv(EnvRefreshInterval); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			c.invalid = fmt.Errorf("$%s: %w", EnvRefreshInterval, err)
		} else {
			interval = d
		}
	}
	fs.DurationVar(&c.RefreshInterval, "refresh-interval", interval,
		"how often the server looks for feeds to refresh ($"+EnvRefreshInterval+")")
	webSub := false
	if v := getenv(EnvWebSub); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			c.invalid = errors.Join(c.invalid, fmt.Errorf("$%s: %w", EnvWebSub, err))
		}
		webSub = on
	}
	fs.BoolVar(&c.WebSub, "websub", webSub,
		"subscribe to the WebSub hubs of feeds; needs a public -base-url ($"+EnvWebSub+")")
	fs.StringVar(&c.TrustedProxies, "trusted-proxies", envOr(getenv, EnvTrustedProxies, defaultTrustedProxies),
		"reverse proxies that may name the user, comma-separated addresses or CIDR ranges ($"+EnvTrustedProxies+")")
	fs.StringVar(&c.SMTPURL, "smtp-url", getenv(EnvSMTPURL),
		"SMTP server for the letters that confirm e-mail addresses: smtp[s]://user:password@host:port?from=address ($"+EnvSMTPURL+")")
	fs.StringVar(&c.OIDCClientSecret, "oidc-client-secret", getenv(EnvOIDCClientSecret),
		"secret of the OpenID Connect client set up on the page of authentication ($"+EnvOIDCClientSecret+")")
	bindOIDCDuration := func(dst *time.Duration, d time.Duration, flagName, envName, help string) {
		if raw := getenv(envName); raw != "" {
			var err error
			d, err = time.ParseDuration(raw)
			if err != nil {
				c.invalid = errors.Join(c.invalid, fmt.Errorf("$%s: %w", envName, err))
			}
		}
		fs.DurationVar(dst, flagName, d, help+" ($"+envName+")")
	}
	bindOIDCDuration(&c.OIDCSessionDuration, 0, "oidc-session-duration", EnvOIDCSessionDuration,
		"idle timeout for persistent OpenID Connect sessions; zero keeps browser-only sessions")
	bindOIDCDuration(&c.OIDCSessionMaxAge, 24*time.Hour, "oidc-session-max-age", EnvOIDCSessionMaxAge,
		"maximum time between provider checks for persistent OpenID Connect sessions")
	fs.StringVar(&c.TranslateURL, "translate-url", getenv(EnvTranslateURL),
		"address of the OpenAI-compatible API that translates entries, without /chat/completions ($"+EnvTranslateURL+")")
	fs.StringVar(&c.BrowserURL, "browser-url", getenv(EnvBrowserURL),
		"websocket of the DevTools protocol of a browser that reads the pages of feeds set to it, ws://host:port ($"+EnvBrowserURL+")")
	fs.StringVar(&c.TranslateKey, "translate-key", getenv(EnvTranslateKey),
		"key of the API that translates entries ($"+EnvTranslateKey+")")
	fs.StringVar(&c.TranslateModel, "translate-model", getenv(EnvTranslateModel),
		"model that translates entries ($"+EnvTranslateModel+")")
	fs.StringVar(&c.VAPIDPublicKey, "vapid-public-key", getenv(EnvVAPIDPublicKey),
		"public VAPID key that signs Web Push messages, as \"freshgo vapid-keys\" prints it ($"+EnvVAPIDPublicKey+")")
	fs.StringVar(&c.VAPIDPrivateKey, "vapid-private-key", getenv(EnvVAPIDPrivateKey),
		"private VAPID key that signs Web Push messages ($"+EnvVAPIDPrivateKey+")")
	fs.StringVar(&c.VAPIDSubject, "vapid-subject", getenv(EnvVAPIDSubject),
		"mailto: or https: address push services may contact the operator at ($"+EnvVAPIDSubject+")")
	fs.StringVar(&c.LogLevel, "log-level", envOr(getenv, EnvLogLevel, "info"),
		"least level of what is logged: debug, info, warn or error; debug logs every request ($"+EnvLogLevel+")")
	fs.StringVar(&c.LogFormat, "log-format", envOr(getenv, EnvLogFormat, "text"),
		"format of the log: text or json ($"+EnvLogFormat+")")
	// The help of a command prints the default of every flag, and these
	// variables carry passwords: it shows what is built in instead.
	fs.Lookup("database-url").DefValue = defaultDatabaseURL
	fs.Lookup("smtp-url").DefValue = ""
	fs.Lookup("oidc-client-secret").DefValue = ""
	fs.Lookup("translate-key").DefValue = ""
	fs.Lookup("vapid-private-key").DefValue = ""
	return c
}

// Proxies returns the entries of TrustedProxies as address ranges.
func (c *Config) Proxies() ([]netip.Prefix, error) {
	var ranges []netip.Prefix
	for _, entry := range strings.Split(c.TrustedProxies, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			ranges = append(ranges, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("trusted proxy %q: want an address or a CIDR range", entry)
		}
		ranges = append(ranges, netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen()))
	}
	return ranges, nil
}

// Allowlist returns the entries of FetchAllowlist.
func (c *Config) Allowlist() []string {
	var list []string
	for _, entry := range strings.Split(c.FetchAllowlist, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			list = append(list, entry)
		}
	}
	return list
}

// Validate checks the values after flag parsing and normalizes BaseURL.
func (c *Config) Validate() error {
	if c.invalid != nil {
		return c.invalid
	}
	if _, _, err := c.Database(); err != nil {
		return err
	}
	if set := c.TranslateURL != ""; set != (c.TranslateKey != "") || set != (c.TranslateModel != "") {
		return errors.New("translating entries needs -translate-url, -translate-key and -translate-model together")
	}
	if c.TranslateURL != "" {
		if u, err := url.Parse(c.TranslateURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("translate URL %q: want an http or https address", c.TranslateURL)
		}
	}
	if err := c.validateVAPID(); err != nil {
		return err
	}
	if c.BrowserURL != "" {
		if u, err := url.Parse(c.BrowserURL); err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
			return fmt.Errorf("browser URL %q: want a ws or wss address", c.BrowserURL)
		}
	}
	if c.RefreshInterval <= 0 {
		return fmt.Errorf("refresh interval %s: want a positive duration", c.RefreshInterval)
	}
	if c.OIDCSessionDuration < 0 || c.OIDCSessionDuration%time.Second != 0 {
		return fmt.Errorf("OIDC session duration %s: want a non-negative number of whole seconds", c.OIDCSessionDuration)
	}
	if c.OIDCSessionMaxAge < 0 || c.OIDCSessionMaxAge%time.Second != 0 {
		return fmt.Errorf("OIDC session maximum age %s: want a non-negative number of whole seconds", c.OIDCSessionMaxAge)
	}
	if c.OIDCSessionDuration > 0 && c.OIDCSessionMaxAge == 0 {
		return errors.New("persistent OIDC sessions require a positive maximum age")
	}
	if _, err := c.Proxies(); err != nil {
		return err
	}
	if _, err := c.logLevel(); err != nil {
		return err
	}
	if c.LogFormat != "" && c.LogFormat != "text" && c.LogFormat != "json" {
		return fmt.Errorf("log format %q: want text or json", c.LogFormat)
	}
	if c.BaseURL != "" {
		u, err := url.Parse(c.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("base URL %q: want http(s)://host[/path]", c.BaseURL)
		}
		c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	}
	return nil
}

// validateVAPID checks that the keys of Web Push come whole, that they are a
// pair, and that the subject is an address a push service can contact.
func (c *Config) validateVAPID() error {
	set := c.VAPIDPublicKey != ""
	if set != (c.VAPIDPrivateKey != "") || set != (c.VAPIDSubject != "") {
		return errors.New("push messages need -vapid-public-key, -vapid-private-key and -vapid-subject together")
	}
	if !set {
		return nil
	}
	private, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(c.VAPIDPrivateKey, "="))
	if err != nil {
		return fmt.Errorf("VAPID private key: want base64url as \"freshgo vapid-keys\" prints it: %w", err)
	}
	key, err := ecdh.P256().NewPrivateKey(private)
	if err != nil {
		return fmt.Errorf("VAPID private key: %w", err)
	}
	public, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(c.VAPIDPublicKey, "="))
	if err != nil {
		return fmt.Errorf("VAPID public key: want base64url as \"freshgo vapid-keys\" prints it: %w", err)
	}
	if !bytes.Equal(public, key.PublicKey().Bytes()) {
		return errors.New("VAPID public key is not the public half of the private key")
	}
	if !contactAddress(c.VAPIDSubject) {
		return fmt.Errorf("VAPID subject %q: want mailto:address or an https address", c.VAPIDSubject)
	}
	return nil
}

// contactAddress reports whether subject is a mailto: address or an https
// address, the two forms RFC 8292 allows.
func contactAddress(subject string) bool {
	if rest, ok := strings.CutPrefix(subject, "mailto:"); ok {
		return strings.Contains(rest, "@")
	}
	u, err := url.Parse(subject)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

func (c *Config) logLevel() (slog.Level, error) {
	var level slog.Level
	if c.LogLevel == "" {
		return slog.LevelInfo, nil
	}
	if err := level.UnmarshalText([]byte(c.LogLevel)); err != nil {
		return 0, fmt.Errorf("log level %q: want debug, info, warn or error", c.LogLevel)
	}
	return level, nil
}

// LogHandler returns the handler that writes the log to w as LogLevel and
// LogFormat say. It is called after Validate.
func (c *Config) LogHandler(w io.Writer) slog.Handler {
	level, _ := c.logLevel()
	opts := &slog.HandlerOptions{Level: level}
	if c.LogFormat == "json" {
		return slog.NewJSONHandler(w, opts)
	}
	return slog.NewTextHandler(w, opts)
}

// Database splits DatabaseURL into the engine and the value its driver wants:
// a file path for SQLite, the URL itself for PostgreSQL. The errors do not
// repeat the URL: it may carry a password.
func (c *Config) Database() (Driver, string, error) {
	scheme, rest, ok := strings.Cut(c.DatabaseURL, "://")
	if !ok {
		return "", "", errors.New("database URL: want sqlite://<path> or postgres://<dsn>")
	}
	switch scheme {
	case "sqlite":
		if rest == "" {
			return "", "", errors.New("database URL: empty SQLite path")
		}
		return DriverSQLite, rest, nil
	case "postgres", "postgresql":
		return DriverPostgres, c.DatabaseURL, nil
	default:
		return "", "", fmt.Errorf("database URL: unknown scheme %q", scheme)
	}
}

func envOr(getenv func(string) string, key, def string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return def
}
