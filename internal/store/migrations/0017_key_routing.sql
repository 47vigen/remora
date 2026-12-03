ALTER TABLE providers ADD COLUMN key_strategy TEXT NOT NULL DEFAULT 'random'
  CHECK (key_strategy IN ('priority','fill-first','round-robin','random','p2c','least-used'));
ALTER TABLE provider_keys ADD COLUMN priority INTEGER NULL CHECK (priority IS NULL OR priority >= 0);
-- Set when the upstream rejected the key itself (a 401); cleared by an edit of the value or by re-enabling.
ALTER TABLE provider_keys ADD COLUMN disabled_reason TEXT NULL;
