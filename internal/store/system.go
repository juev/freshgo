package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// SettingSystem holds System as a JSON object.
const SettingSystem = "system"

// Ways users are told apart, System.AuthType.
const (
	// AuthForm asks for a name and a password.
	AuthForm = "form"
	// AuthHTTP takes the name from the reverse proxy in front of the server.
	AuthHTTP = "http_auth"
	// AuthNone lets everybody in as the default user.
	AuthNone = "none"
)

// System is what an administrator sets for the whole installation. The
// fields are named as in the config.php of FreshRSS, which import reads them
// from; a field that is not stored has the default of FreshRSS.
type System struct {
	// Title is what the installation calls itself in the interface.
	Title string `json:"title"`
	// Language is the interface language of visitors that state no
	// preference of their own.
	Language string `json:"language"`
	// DefaultUser is the user anonymous visitors read as, and an
	// administrator whatever their own settings say. Empty until the first
	// user is created.
	DefaultUser string `json:"default_user"`
	AuthType    string `json:"auth_type"`
	// PasswordLoginOff refuses a login by password: users log in with a
	// passkey or through the provider. The passwords of API clients are
	// not part of it.
	PasswordLoginOff bool `json:"password_login_off"`
	// AllowAnonymous lets visitors who are not logged in read the entries
	// of the default user; AllowAnonymousRefresh also lets them refresh the
	// feeds.
	AllowAnonymous        bool `json:"allow_anonymous"`
	AllowAnonymousRefresh bool `json:"allow_anonymous_refresh"`
	// APIEnabled switches the Google Reader API and the public feeds of
	// saved queries on.
	APIEnabled bool `json:"api_enabled"`
	// FeverEnabled switches the Fever API on; it answers only while
	// APIEnabled is on too.
	FeverEnabled bool `json:"fever_enabled"`
	// ForceEmailValidation keeps a user out until they have followed the
	// link sent to their address.
	ForceEmailValidation bool `json:"force_email_validation"`
	// HTTPAuthAutoRegister creates a user for a name the reverse proxy
	// vouches for and nobody has yet.
	HTTPAuthAutoRegister bool `json:"http_auth_auto_register"`
	// ReauthTime is how many seconds after typing the password an
	// administrator may act without typing it again.
	ReauthTime int `json:"reauth_time"`
	// ClosedRegistrationMessage is shown to visitors when nobody can
	// register any more.
	ClosedRegistrationMessage string `json:"closed_registration_message"`
	Limits                    Limits `json:"limits"`
	// TOS are the terms a visitor has to accept to register, as HTML; empty
	// for none. FreshRSS keeps them in the file data/tos.html.
	TOS string `json:"tos"`
	// OIDC names the OpenID Connect provider visitors can sign in through,
	// next to the login by password.
	OIDC OIDC `json:"oidc"`

	// MediaProxy says which images of entries the server hands out from
	// its own address: "none", "http-only" or "all" (internal/mediaproxy).
	MediaProxy string `json:"media_proxy"`
	// Proxy is the address of the proxy feeds are fetched through unless
	// they have their own or are set to go through none: a URL with the
	// scheme http, https, socks5 or socks5h. Empty for none.
	Proxy string `json:"proxy"`
	// ProxyChosenOnly keeps the proxy to the feeds that have chosen it;
	// otherwise everything without a proxy of its own goes through it.
	ProxyChosenOnly bool `json:"proxy_chosen_only"`
}

// OIDC is the client the installation is at an OpenID Connect provider.
// The secret of the client is not a setting: the server is started with it.
type OIDC struct {
	// Issuer is the address of the provider, the one its discovery
	// document is found under; empty for no provider.
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	// AdminGroup is the group of the provider whose members are
	// administrators here, and nobody else who signs in through it; empty
	// leaves administration to this installation.
	AdminGroup string `json:"admin_group"`
}

// OIDCProvider identifies the provider configuration that granted a persistent login.
func (s System) OIDCProvider() string {
	if s.AuthType != AuthForm || s.OIDC.Issuer == "" || s.OIDC.ClientID == "" {
		return ""
	}
	return fmt.Sprintf("%q %q %q", s.OIDC.Issuer, s.OIDC.ClientID, s.OIDC.AdminGroup)
}

// Limits bound what users may take up.
type Limits struct {
	// CookieDuration is how many seconds a visitor who asked to be
	// remembered stays logged in without coming back.
	CookieDuration int `json:"cookie_duration"`
	MaxFeeds       int `json:"max_feeds"`
	MaxCategories  int `json:"max_categories"`
	// MaxRegistrations is the number of users from which on nobody can
	// register on their own; zero is no limit, one closes registration.
	MaxRegistrations int `json:"max_registrations"`
}

// DefaultSystem returns the settings of an installation nobody has
// configured: those of FreshRSS, except that the API is on, since it is what
// freshgo has been serving all along.
func DefaultSystem() System {
	return System{
		Title:                "freshgo",
		Language:             "en",
		AuthType:             AuthForm,
		APIEnabled:           true,
		HTTPAuthAutoRegister: true,
		ReauthTime:           1200,
		MediaProxy:           "http-only",
		Limits: Limits{
			CookieDuration:   7_776_000,
			MaxFeeds:         131072,
			MaxCategories:    16384,
			MaxRegistrations: 1,
		},
	}
}

// System returns the installation-wide settings: what is stored over the
// defaults. A default user who is gone is replaced by the user created
// first among those left, or by none, so that an installation keeps an
// administrator as long as it has users.
//
// Every request asks for them, so outside a transaction they come from
// what was read last: a change made through this Store is seen at once,
// one made by another process, such as a command of freshgo run next to
// the server, within systemTTL.
func (s *Store) System(ctx context.Context) (System, error) {
	if _, ok := s.q.(*sql.Tx); ok {
		return s.readSystem(ctx)
	}
	return s.system.get(s.now(), func() (System, error) { return s.readSystem(ctx) })
}

// systemTTL is how long System answers from what it read.
const systemTTL = 5 * time.Second

// systemCache holds what System read last. A Store shares it with the
// Stores of its transactions.
type systemCache struct {
	mu    sync.Mutex
	value System
	// read is when value was read; zero when there is none.
	read time.Time
	// version counts the changes, so that a value read before one is not
	// kept after it.
	version uint64
}

func (c *systemCache) get(now time.Time, read func() (System, error)) (System, error) {
	c.mu.Lock()
	if !c.read.IsZero() && now.Sub(c.read) < systemTTL {
		defer c.mu.Unlock()
		return c.value, nil
	}
	version := c.version
	c.mu.Unlock()
	value, err := read()
	if err != nil {
		return System{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version == version {
		c.value, c.read = value, now
	}
	return value, nil
}

func (c *systemCache) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.read = time.Time{}
	c.version++
}

// changedSystem tells the cache of System that what it holds is out of
// date: at once, or when the transaction is committed.
func (s *Store) changedSystem() {
	if s.systemChanged != nil {
		*s.systemChanged = true
		return
	}
	s.system.forget()
}

func (s *Store) readSystem(ctx context.Context) (System, error) {
	system := DefaultSystem()
	stored, err := s.Setting(ctx, SettingSystem)
	if errors.Is(err, ErrNotFound) {
		return system, nil
	}
	if err != nil {
		return System{}, err
	}
	if err := json.Unmarshal([]byte(stored), &system); err != nil {
		return System{}, fmt.Errorf("store: setting %q: %w", SettingSystem, err)
	}
	if system.DefaultUser != "" {
		err := s.queryRow(ctx, `
			SELECT name FROM users ORDER BY name = ? DESC, id LIMIT 1`,
			system.DefaultUser).Scan(&system.DefaultUser)
		if errors.Is(err, ErrNotFound) {
			system.DefaultUser = ""
		} else if err != nil {
			return System{}, fmt.Errorf("store: default user: %w", err)
		}
	}
	return system, nil
}

// SetSystem replaces the installation-wide settings.
func (s *Store) SetSystem(ctx context.Context, system System) error {
	value, err := json.Marshal(system)
	if err != nil {
		return fmt.Errorf("store: set setting %q: %w", SettingSystem, err)
	}
	return s.InTx(ctx, func(tx *Store) error {
		if err := tx.SetSetting(ctx, SettingSystem, string(value)); err != nil {
			return err
		}
		_, err := tx.exec(ctx, "DELETE FROM sessions WHERE oidc_provider <> ?", system.OIDCProvider())
		return err
	})
}
