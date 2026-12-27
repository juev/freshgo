package config

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

func parse(t *testing.T, env map[string]string, args ...string) *Config {
	t.Helper()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	c := Bind(fs, func(k string) string { return env[k] })
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return c
}

func TestPrecedence(t *testing.T) {
	env := map[string]string{EnvListen: "0.0.0.0:9000"}

	if got := parse(t, nil).Listen; got != defaultListen {
		t.Errorf("no env, no flag: Listen = %q, want default %q", got, defaultListen)
	}
	if got := parse(t, env).Listen; got != "0.0.0.0:9000" {
		t.Errorf("env only: Listen = %q, want value from environment", got)
	}
	if got := parse(t, env, "-listen", ":1234").Listen; got != ":1234" {
		t.Errorf("env and flag: Listen = %q, want value from flag", got)
	}
}

func TestDatabase(t *testing.T) {
	tests := []struct {
		url     string
		driver  Driver
		dsn     string
		wantErr bool
	}{
		{url: "sqlite://data/freshgo.sqlite", driver: DriverSQLite, dsn: "data/freshgo.sqlite"},
		{url: "sqlite:///var/lib/freshgo/db.sqlite", driver: DriverSQLite, dsn: "/var/lib/freshgo/db.sqlite"},
		{url: "postgres://u:p@localhost:5432/freshgo", driver: DriverPostgres, dsn: "postgres://u:p@localhost:5432/freshgo"},
		{url: "postgresql://localhost/freshgo", driver: DriverPostgres, dsn: "postgresql://localhost/freshgo"},
		{url: "sqlite://", wantErr: true},
		{url: "mysql://localhost/freshgo", wantErr: true},
		{url: "freshgo.sqlite", wantErr: true},
		{url: "postgress://u:secret@localhost/freshgo", wantErr: true},
		{url: "postgres:/u:secret@localhost/freshgo", wantErr: true},
		{url: "host=localhost user=u password=secret", wantErr: true},
	}
	for _, tt := range tests {
		c := &Config{DatabaseURL: tt.url}
		driver, dsn, err := c.Database()
		if (err != nil) != tt.wantErr {
			t.Errorf("Database(%q) error = %v, wantErr %v", tt.url, err, tt.wantErr)
			continue
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("Database(%q) shows the password: %v", tt.url, err)
		}
		if driver != tt.driver || dsn != tt.dsn {
			t.Errorf("Database(%q) = %q, %q; want %q, %q", tt.url, driver, dsn, tt.driver, tt.dsn)
		}
	}
}

func TestValidateBaseURL(t *testing.T) {
	c := &Config{DatabaseURL: defaultDatabaseURL, BaseURL: "https://rss.example.org/reader/", RefreshInterval: time.Minute}
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if c.BaseURL != "https://rss.example.org/reader" {
		t.Errorf("BaseURL = %q, want trailing slash removed", c.BaseURL)
	}

	for _, bad := range []string{"rss.example.org", "ftp://rss.example.org", "https://"} {
		c := &Config{DatabaseURL: defaultDatabaseURL, BaseURL: bad, RefreshInterval: time.Minute}
		if err := c.Validate(); err == nil {
			t.Errorf("Validate with BaseURL %q: no error", bad)
		}
	}
}

func TestRefreshSettings(t *testing.T) {
	c := parse(t, nil)
	if c.RefreshInterval != defaultRefreshInterval || c.Allowlist() != nil {
		t.Errorf("defaults: interval %s, allowlist %q", c.RefreshInterval, c.Allowlist())
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate of the defaults: %v", err)
	}

	env := map[string]string{EnvRefreshInterval: "30m", EnvFetchAllowlist: "feeds.lan:8080, 10.0.0.0/8,"}
	c = parse(t, env)
	if c.RefreshInterval != 30*time.Minute || !reflect.DeepEqual(c.Allowlist(), []string{"feeds.lan:8080", "10.0.0.0/8"}) {
		t.Errorf("from environment: interval %s, allowlist %q", c.RefreshInterval, c.Allowlist())
	}
	c = parse(t, env, "-refresh-interval", "5m", "-fetch-allowlist", "*")
	if c.RefreshInterval != 5*time.Minute || !reflect.DeepEqual(c.Allowlist(), []string{"*"}) {
		t.Errorf("flags over environment: interval %s, allowlist %q", c.RefreshInterval, c.Allowlist())
	}

	if err := parse(t, map[string]string{EnvRefreshInterval: "soon"}).Validate(); err == nil {
		t.Error("Validate accepted a refresh interval that is not a duration")
	}
	if err := parse(t, nil, "-refresh-interval", "0s").Validate(); err == nil {
		t.Error("Validate accepted a zero refresh interval")
	}
}

func TestWebSubSetting(t *testing.T) {
	if parse(t, nil).WebSub {
		t.Error("WebSub is on by default")
	}
	if !parse(t, map[string]string{EnvWebSub: "true"}).WebSub || !parse(t, nil, "-websub").WebSub {
		t.Error("WebSub is not switched on by the environment or by the flag")
	}
	if parse(t, map[string]string{EnvWebSub: "1"}, "-websub=false").WebSub {
		t.Error("the flag does not win over the environment")
	}
	if err := parse(t, map[string]string{EnvWebSub: "maybe"}).Validate(); err == nil {
		t.Error("Validate accepted a WebSub value that is not a boolean")
	}
}

func TestOIDCSessionDuration(t *testing.T) {
	env := map[string]string{EnvOIDCSessionDuration: "336h"}
	if got := parse(t, nil).OIDCSessionDuration; got != 0 {
		t.Errorf("default duration = %s, want zero", got)
	}
	cfg := parse(t, env)
	if err := cfg.Validate(); err != nil || cfg.OIDCSessionDuration != 336*time.Hour {
		t.Errorf("duration = %s, validation error = %v", cfg.OIDCSessionDuration, err)
	}
	if got := parse(t, env, "-oidc-session-duration", "0").OIDCSessionDuration; got != 0 {
		t.Errorf("flag override = %s, want zero", got)
	}
	for _, value := range []string{"14d", "-1h", "500ms"} {
		if err := parse(t, map[string]string{EnvOIDCSessionDuration: value}).Validate(); err == nil {
			t.Errorf("duration %q was accepted", value)
		}
	}
}

func TestOIDCSessionMaxAge(t *testing.T) {
	env := map[string]string{EnvOIDCSessionDuration: "336h"}
	cfg := parse(t, env)
	if err := cfg.Validate(); err != nil || cfg.OIDCSessionMaxAge != 24*time.Hour {
		t.Errorf("maximum age = %s, validation error = %v", cfg.OIDCSessionMaxAge, err)
	}
	cfg = parse(t, env, "-oidc-session-max-age", "2h")
	if err := cfg.Validate(); err != nil || cfg.OIDCSessionMaxAge != 2*time.Hour {
		t.Errorf("override = %s, validation error = %v", cfg.OIDCSessionMaxAge, err)
	}
	if err := parse(t, env, "-oidc-session-max-age", "0s").Validate(); err == nil {
		t.Error("zero maximum age was accepted")
	}
	for _, duration := range []string{"0", "-24h", "500ms", "1d"} {
		env[EnvOIDCSessionMaxAge] = duration
		if err := parse(t, env).Validate(); err == nil {
			t.Errorf("invalid maximum age %q was accepted", duration)
		}
	}
}

func TestOIDCClientSecret(t *testing.T) {
	if got := parse(t, nil).OIDCClientSecret; got != "" {
		t.Errorf("the secret by default = %q", got)
	}
	if got := parse(t, map[string]string{EnvOIDCClientSecret: "from the environment"}).OIDCClientSecret; got != "from the environment" {
		t.Errorf("the secret of the environment = %q", got)
	}
	if got := parse(t, map[string]string{EnvOIDCClientSecret: "from the environment"}, "-oidc-client-secret", "from the flag").OIDCClientSecret; got != "from the flag" {
		t.Errorf("the secret with a flag = %q, want that of the flag", got)
	}
}

func TestHelpKeepsSecrets(t *testing.T) {
	env := map[string]string{
		EnvDatabaseURL:      "postgres://freshgo:database-password@db/freshgo",
		EnvSMTPURL:          "smtp://freshgo:smtp-password@mail:587?from=a@example.org",
		EnvOIDCClientSecret: "oidc-password",
		EnvTranslateKey:     "translate-password",
		EnvListen:           "0.0.0.0:9000",
	}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var help strings.Builder
	fs.SetOutput(&help)
	c := Bind(fs, func(k string) string { return env[k] })
	if err := fs.Parse([]string{"-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("parse -h: %v", err)
	}
	for _, secret := range []string{"database-password", "smtp-password", "oidc-password", "translate-password"} {
		if strings.Contains(help.String(), secret) {
			t.Errorf("the help shows %q:\n%s", secret, help.String())
		}
	}
	for _, shown := range []string{defaultDatabaseURL, "0.0.0.0:9000"} {
		if !strings.Contains(help.String(), shown) {
			t.Errorf("the help does not show %q:\n%s", shown, help.String())
		}
	}
	if c.DatabaseURL != env[EnvDatabaseURL] || c.SMTPURL != env[EnvSMTPURL] || c.OIDCClientSecret != env[EnvOIDCClientSecret] {
		t.Errorf("the values of the environment are not taken: %+v", c)
	}
}

// The service that translates is named whole or not at all.
func TestTranslateSettings(t *testing.T) {
	whole := map[string]string{EnvTranslateURL: "https://api.example/v1", EnvTranslateKey: "key", EnvTranslateModel: "model"}
	c := parse(t, whole)
	if err := c.Validate(); err != nil || c.TranslateURL != "https://api.example/v1" || c.TranslateKey != "key" || c.TranslateModel != "model" {
		t.Errorf("the three settings: %+v, %v", c, err)
	}
	if err := parse(t, nil).Validate(); err != nil {
		t.Errorf("none of the settings: %v", err)
	}
	for _, missing := range []string{EnvTranslateURL, EnvTranslateKey, EnvTranslateModel} {
		part := map[string]string{}
		for name, value := range whole {
			if name != missing {
				part[name] = value
			}
		}
		if err := parse(t, part).Validate(); err == nil || !strings.Contains(err.Error(), "together") {
			t.Errorf("without %s: error = %v", missing, err)
		}
	}
	whole[EnvTranslateURL] = "api.example/v1"
	if err := parse(t, whole).Validate(); err == nil {
		t.Error("an address without a scheme is taken")
	}
}

// The browser is named by the websocket of its DevTools protocol.
func TestBrowserURL(t *testing.T) {
	for _, address := range []string{"ws://browser:9222", "wss://browsers.example/session?token=t", "ws://127.0.0.1:9222/devtools/browser/1"} {
		c := parse(t, map[string]string{EnvBrowserURL: address})
		if err := c.Validate(); err != nil || c.BrowserURL != address {
			t.Errorf("%s: %q, %v", address, c.BrowserURL, err)
		}
	}
	if c := parse(t, nil); c.BrowserURL != "" || c.Validate() != nil {
		t.Errorf("without the setting: %q, %v", c.BrowserURL, c.Validate())
	}
	for _, address := range []string{"http://browser:9222", "browser:9222", "ws://", "ws:///devtools"} {
		if err := parse(t, map[string]string{EnvBrowserURL: address}).Validate(); err == nil || !strings.Contains(err.Error(), "browser URL") {
			t.Errorf("%s: error = %v", address, err)
		}
	}
}

func TestTrustedProxies(t *testing.T) {
	prefixes := func(c *Config) []string {
		t.Helper()
		ranges, err := c.Proxies()
		if err != nil {
			t.Fatalf("Proxies of %q: %v", c.TrustedProxies, err)
		}
		var out []string
		for _, r := range ranges {
			out = append(out, r.String())
		}
		return out
	}
	if got := prefixes(parse(t, nil)); !reflect.DeepEqual(got, []string{"127.0.0.0/8", "::1/128"}) {
		t.Errorf("default proxies = %v, want this machine", got)
	}
	c := parse(t, map[string]string{EnvTrustedProxies: "10.1.2.3, 192.168.5.9/16,fd00::1,"})
	if got := prefixes(c); !reflect.DeepEqual(got, []string{"10.1.2.3/32", "192.168.0.0/16", "fd00::1/128"}) {
		t.Errorf("proxies from the environment = %v", got)
	}
	if got := prefixes(parse(t, nil, "-trusted-proxies", "")); got != nil {
		t.Errorf("no proxies = %v, want none", got)
	}
	if err := parse(t, nil, "-trusted-proxies", "proxy.lan").Validate(); err == nil {
		t.Error("Validate accepted a proxy given by name")
	}
}

// The log is written at the level and in the format asked for; anything
// else is refused before the database is opened.
func TestLog(t *testing.T) {
	var out strings.Builder
	c := parse(t, map[string]string{EnvLogLevel: "warn", EnvLogFormat: "json"})
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	log := slog.New(c.LogHandler(&out))
	log.Info("left out")
	log.Warn("kept", "n", 1)
	if got := out.String(); strings.Contains(got, "left out") || !strings.Contains(got, `"msg":"kept","n":1`) {
		t.Errorf("warn, json: log %q", got)
	}
	out.Reset()
	c = parse(t, nil, "-log-level", "debug")
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	slog.New(c.LogHandler(&out)).Debug("seen")
	if got := out.String(); !strings.Contains(got, "level=DEBUG msg=seen") {
		t.Errorf("debug, text: log %q", got)
	}
	for _, args := range [][]string{{"-log-level", "loud"}, {"-log-format", "xml"}} {
		if err := parse(t, nil, args...).Validate(); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

// vapidPair returns a pair of VAPID keys in the form "freshgo vapid-keys"
// prints them.
func vapidPair(t *testing.T) (public, private string) {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(key.Bytes())
}

// Web Push is set up whole or not at all: both keys, which have to be a
// pair, and an address to contact.
func TestVAPIDSettings(t *testing.T) {
	public, private := vapidPair(t)
	otherPublic, _ := vapidPair(t)
	whole := map[string]string{EnvVAPIDPublicKey: public, EnvVAPIDPrivateKey: private, EnvVAPIDSubject: "mailto:admin@example.org"}
	c := parse(t, whole)
	if err := c.Validate(); err != nil || c.VAPIDPublicKey != public || c.VAPIDPrivateKey != private || c.VAPIDSubject != "mailto:admin@example.org" {
		t.Errorf("the three settings: %+v, %v", c, err)
	}
	if err := parse(t, nil).Validate(); err != nil {
		t.Errorf("none of the settings: %v", err)
	}
	// The flags take what the variables do.
	flags := parse(t, nil, "-vapid-public-key", public, "-vapid-private-key", private, "-vapid-subject", "https://example.org/contact")
	if err := flags.Validate(); err != nil || flags.VAPIDSubject != "https://example.org/contact" {
		t.Errorf("the three flags: %+v, %v", flags, err)
	}
	for _, missing := range []string{EnvVAPIDPublicKey, EnvVAPIDPrivateKey, EnvVAPIDSubject} {
		part := map[string]string{}
		for name, value := range whole {
			if name != missing {
				part[name] = value
			}
		}
		if err := parse(t, part).Validate(); err == nil || !strings.Contains(err.Error(), "together") {
			t.Errorf("without %s: error = %v", missing, err)
		}
	}
	for name, change := range map[string]map[string]string{
		"keys that are not a pair":    {EnvVAPIDPublicKey: otherPublic},
		"a public key that is text":   {EnvVAPIDPublicKey: "not a key"},
		"a private key that is text":  {EnvVAPIDPrivateKey: "not a key"},
		"a private key that is short": {EnvVAPIDPrivateKey: private[:20]},
		"a subject without a scheme":  {EnvVAPIDSubject: "admin@example.org"},
		"a subject over http":         {EnvVAPIDSubject: "http://example.org/"},
		"a mailto: without address":   {EnvVAPIDSubject: "mailto:admin"},
	} {
		env := map[string]string{}
		for k, v := range whole {
			env[k] = v
		}
		for k, v := range change {
			env[k] = v
		}
		if err := parse(t, env).Validate(); err == nil || !strings.Contains(err.Error(), "VAPID") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

// The help of a command shows the defaults of the flags; the private key is
// not among what it shows.
func TestHelpKeepsVAPIDPrivateKey(t *testing.T) {
	_, private := vapidPair(t)
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var help strings.Builder
	fs.SetOutput(&help)
	Bind(fs, func(k string) string { return map[string]string{EnvVAPIDPrivateKey: private}[k] })
	_ = fs.Parse([]string{"-h"})
	if strings.Contains(help.String(), private) {
		t.Errorf("the help shows the private key:\n%s", help.String())
	}
}
