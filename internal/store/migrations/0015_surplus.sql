CREATE TABLE providers_new (
  name                  TEXT PRIMARY KEY,
  kind                  TEXT NOT NULL CHECK (kind IN ('builtin','openai-compatible','typesafe-compatible','soniox','surplus')),
  type                  TEXT NOT NULL DEFAULT '',
  base_url              TEXT NOT NULL DEFAULT '',
  allow_private_network INTEGER NOT NULL DEFAULT 0,
  min_discount          INTEGER NULL CHECK (min_discount BETWEEN 0 AND 100),
  zdr                   INTEGER NOT NULL DEFAULT 0,
  created_at            TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at            TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
) STRICT;
INSERT INTO providers_new (name, kind, type, base_url, allow_private_network, created_at, updated_at)
  SELECT name, kind, type, base_url, allow_private_network, created_at, updated_at FROM providers;
CREATE TEMP TABLE provider_keys_copy AS SELECT * FROM provider_keys;
DROP TABLE provider_keys;
DROP TABLE providers;
ALTER TABLE providers_new RENAME TO providers;
CREATE TABLE provider_keys (
  id       TEXT PRIMARY KEY,
  provider TEXT NOT NULL REFERENCES providers(name) ON DELETE CASCADE,
  name     TEXT NOT NULL,
  secret   BLOB NOT NULL,
  enabled  INTEGER NOT NULL DEFAULT 1,
  UNIQUE (provider, name)
) STRICT;
INSERT INTO provider_keys SELECT * FROM provider_keys_copy;
DROP TABLE provider_keys_copy;

CREATE TRIGGER generation_providers_insert AFTER INSERT ON providers BEGIN UPDATE store_generation SET generation = generation + 1; END;
CREATE TRIGGER generation_providers_update AFTER UPDATE ON providers BEGIN UPDATE store_generation SET generation = generation + 1; END;
CREATE TRIGGER generation_providers_delete AFTER DELETE ON providers BEGIN UPDATE store_generation SET generation = generation + 1; END;

CREATE TRIGGER generation_provider_keys_insert AFTER INSERT ON provider_keys BEGIN UPDATE store_generation SET generation = generation + 1; END;
CREATE TRIGGER generation_provider_keys_update AFTER UPDATE ON provider_keys BEGIN UPDATE store_generation SET generation = generation + 1; END;
CREATE TRIGGER generation_provider_keys_delete AFTER DELETE ON provider_keys BEGIN UPDATE store_generation SET generation = generation + 1; END;
