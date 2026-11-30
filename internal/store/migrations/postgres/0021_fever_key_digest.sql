-- The Go step hashes the retained keys and then drops the legacy column.
DROP INDEX users_fever_key;
ALTER TABLE users RENAME COLUMN fever_key TO fever_key_legacy;
ALTER TABLE users ADD COLUMN fever_key TEXT NOT NULL DEFAULT '' CHECK (length(fever_key) IN (0, 64));
CREATE INDEX users_fever_key ON users (fever_key) WHERE fever_key <> '';
