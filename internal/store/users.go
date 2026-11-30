package store

import (
	"context"
	"crypto/md5" // the key of the Fever protocol, which defines it
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/juev/freshgo/internal/config"
)

// CreateUser adds a user together with the default category and sets u.ID.
// A taken name gives ErrConflict. In an installation that has no default
// user yet, the user becomes it.
// LockUsers makes other transactions that add users wait until this one
// ends, so that what it counts stays true while it adds one. It has to be
// called inside InTx.
func (s *Store) LockUsers(ctx context.Context) error {
	// SQLite has a single writer anyway.
	if s.driver != config.DriverPostgres {
		return nil
	}
	if _, err := s.exec(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("store: lock users: %w", err)
	}
	return nil
}

func (s *Store) CreateUser(ctx context.Context, u *User) error {
	settings, err := withFeedToken(u.Settings)
	if err != nil {
		return fmt.Errorf("store: create user %q: %w", u.Name, err)
	}
	u.Settings = settings
	return s.InTx(ctx, func(tx *Store) error {
		err := tx.queryRow(ctx, `
			INSERT INTO users (name, api_password_hash, fever_key, settings) VALUES (?, ?, ?, ?)
			RETURNING id`, u.Name, u.APIPasswordHash, u.FeverKeyDigest, jsonObject(u.Settings)).Scan(&u.ID)
		if err != nil {
			return fmt.Errorf("store: create user %q: %w", u.Name, err)
		}
		// The default user may have been one who is gone.
		tx.changedSystem()
		system, err := tx.System(ctx)
		if err != nil {
			return err
		}
		if system.DefaultUser == "" {
			system.DefaultUser = u.Name
			if err := tx.SetSystem(ctx, system); err != nil {
				return err
			}
		}
		return tx.CreateCategory(ctx, &Category{UserID: u.ID, ID: DefaultCategoryID, Name: DefaultCategoryName})
	})
}

// withFeedToken returns settings with a random "token", the secret of the
// public feeds of the user, when they have none or an empty one: a new user
// has the addresses of those feeds from the start.
func withFeedToken(settings json.RawMessage) (json.RawMessage, error) {
	members := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(jsonObject(settings)), &members); err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	var token string
	if raw, ok := members["token"]; ok && json.Unmarshal(raw, &token) == nil && token != "" {
		return settings, nil
	}
	token, err := NewFeedToken()
	if err != nil {
		return nil, err
	}
	members["token"], _ = json.Marshal(token)
	return json.Marshal(members)
}

// NewFeedToken returns a random secret for the public feeds of a user.
func NewFeedToken() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("feed token: %w", err)
	}
	return hex.EncodeToString(random), nil
}

// UserByName returns the user with the given name or ErrNotFound.
func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	u, err := scanUser(s.queryRow(ctx, `
		SELECT id, name, api_password_hash, fever_key, settings FROM users WHERE name = ?`, name))
	if err != nil {
		return nil, fmt.Errorf("store: user %q: %w", name, err)
	}
	return u, nil
}

// Users returns all users ordered by name.
func (s *Store) Users(ctx context.Context) ([]*User, error) {
	rows, err := s.query(ctx, `SELECT id, name, api_password_hash, fever_key, settings FROM users ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("store: users: %w", err)
	}
	users, err := collect(rows, scanUser)
	if err != nil {
		return nil, fmt.Errorf("store: users: %w", err)
	}
	return users, nil
}

func scanUser(sc scanner) (*User, error) {
	u := &User{}
	var settings string
	if err := sc.Scan(&u.ID, &u.Name, &u.APIPasswordHash, &u.FeverKeyDigest, &settings); err != nil {
		return nil, err
	}
	u.Settings = []byte(settings)
	return u, nil
}

// userNamePattern is what FreshRSS takes for a user name
// (FreshRSS_user_Controller::USERNAME_PATTERN). API tokens start with the
// name, so the rule is part of what clients rely on.
var userNamePattern = regexp.MustCompile(`^([0-9a-zA-Z_][0-9a-zA-Z_.@\-]{1,38}|[0-9a-zA-Z])$`)

// ValidUserName reports whether a user can be called name.
func ValidUserName(name string) bool {
	return userNamePattern.MatchString(name)
}

// FeverKey returns the key a Fever client logs in with: the md5 hash of
// "name:password" in lower-case hexadecimal, as the Fever protocol defines it.
// A user who has no API password has no key.
func FeverKey(name, password string) string {
	if password == "" {
		return ""
	}
	sum := md5.Sum([]byte(name + ":" + password))
	return hex.EncodeToString(sum[:])
}

// FeverKeyDigest returns the value stored for a user's Fever key.
func FeverKeyDigest(name, password string) string {
	return digestFeverKey(FeverKey(name, password))
}

func digestFeverKey(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// UserByFeverKey finds the user by the normalized key sent by a Fever client.
// A key that matches no stored digest returns ErrNotFound.
func (s *Store) UserByFeverKey(ctx context.Context, key string) (*User, error) {
	if key == "" {
		return nil, fmt.Errorf("store: user by Fever key: %w", ErrNotFound)
	}
	digest := digestFeverKey(key)
	u, err := scanUser(s.queryRow(ctx, `
		SELECT id, name, api_password_hash, fever_key, settings FROM users WHERE fever_key = ? AND fever_key <> ''`, digest))
	if err != nil {
		return nil, fmt.Errorf("store: user by Fever key: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(u.FeverKeyDigest), []byte(digest)) != 1 {
		return nil, fmt.Errorf("store: user by Fever key: %w", ErrNotFound)
	}
	return u, nil
}

// SetAPIPasswordHash replaces the hash of the API password of a user, and
// with it the digest of the Fever key made from the same password. The tokens
// issued for the old password stop working.
func (s *Store) SetAPIPasswordHash(ctx context.Context, userID int64, hash, feverDigest string) error {
	n, err := s.affected(ctx, `UPDATE users SET api_password_hash = ?, fever_key = ? WHERE id = ?`, hash, feverDigest, userID)
	if err != nil {
		return fmt.Errorf("store: set API password of user %d: %w", userID, err)
	}
	if n == 0 {
		return fmt.Errorf("store: set API password of user %d: %w", userID, ErrNotFound)
	}
	return nil
}

// DeleteUser removes a user with everything that belongs to them.
func (s *Store) DeleteUser(ctx context.Context, userID int64) error {
	n, err := s.affected(ctx, `DELETE FROM users WHERE id = ?`, userID)
	if err != nil {
		return fmt.Errorf("store: delete user %d: %w", userID, err)
	}
	if n == 0 {
		return fmt.Errorf("store: delete user %d: %w", userID, ErrNotFound)
	}
	// They may have been the default user.
	s.changedSystem()
	return nil
}

// UserByID returns the user with the identifier or ErrNotFound.
func (s *Store) UserByID(ctx context.Context, id int64) (*User, error) {
	u, err := scanUser(s.queryRow(ctx, `
		SELECT id, name, api_password_hash, fever_key, settings FROM users WHERE id = ?`, id))
	if err != nil {
		return nil, fmt.Errorf("store: user %d: %w", id, err)
	}
	return u, nil
}

// UpdateUserSettings lets change rewrite the settings of a user, given as
// the members of the JSON object, and stores the result. Changes of the same
// user made at once are applied one after another, none is lost.
func (s *Store) UpdateUserSettings(ctx context.Context, userID int64, change func(settings map[string]json.RawMessage) error) error {
	return s.InTx(ctx, func(tx *Store) error {
		// A write that changes nothing makes other writers of the row wait
		// on PostgreSQL; SQLite has a single writer anyway.
		n, err := tx.affected(ctx, `UPDATE users SET settings = settings WHERE id = ?`, userID)
		if err != nil {
			return fmt.Errorf("store: update settings of user %d: %w", userID, err)
		}
		if n == 0 {
			return fmt.Errorf("store: update settings of user %d: %w", userID, ErrNotFound)
		}
		var stored string
		if err := tx.queryRow(ctx, `SELECT settings FROM users WHERE id = ?`, userID).Scan(&stored); err != nil {
			return fmt.Errorf("store: update settings of user %d: %w", userID, err)
		}
		settings := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(stored), &settings); err != nil {
			return fmt.Errorf("store: settings of user %d: %w", userID, err)
		}
		if err := change(settings); err != nil {
			return err
		}
		updated, err := json.Marshal(settings)
		if err != nil {
			return fmt.Errorf("store: update settings of user %d: %w", userID, err)
		}
		if _, err := tx.exec(ctx, `UPDATE users SET settings = ? WHERE id = ?`, string(updated), userID); err != nil {
			return fmt.Errorf("store: update settings of user %d: %w", userID, err)
		}
		return nil
	})
}

// UserTotals is how much a user keeps.
type UserTotals struct {
	Feeds   int
	Entries int
}

// UserTotals counts the feeds and the entries of every user that has any,
// by user.
func (s *Store) UserTotals(ctx context.Context) (map[int64]UserTotals, error) {
	totals := map[int64]UserTotals{}
	for i, query := range []string{
		`SELECT user_id, COUNT(*) FROM feeds GROUP BY user_id`,
		`SELECT user_id, COUNT(*) FROM entries GROUP BY user_id`,
	} {
		rows, err := s.query(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("store: user totals: %w", err)
		}
		for rows.Next() {
			var (
				userID int64
				n      int
			)
			if err := rows.Scan(&userID, &n); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("store: user totals: %w", err)
			}
			t := totals[userID]
			if i == 0 {
				t.Feeds = n
			} else {
				t.Entries = n
			}
			totals[userID] = t
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, fmt.Errorf("store: user totals: %w", err)
		}
	}
	return totals, nil
}
