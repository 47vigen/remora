ALTER TABLE aliases ADD COLUMN attempt_timeout_seconds INTEGER NOT NULL DEFAULT 0 CHECK (attempt_timeout_seconds BETWEEN 0 AND 300);
