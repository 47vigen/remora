CREATE TABLE provider_billing (
  provider        TEXT PRIMARY KEY,
  mode            TEXT NOT NULL CHECK (mode IN ('metered','subscription','free','surplus')),
  monthly_fee_usd REAL NULL CHECK (monthly_fee_usd IS NULL OR monthly_fee_usd >= 0)
) STRICT;

CREATE TABLE price_catalog (
  source     TEXT NOT NULL,
  model      TEXT NOT NULL,
  input      REAL NOT NULL,
  output     REAL NOT NULL,
  cache_read REAL NULL,
  cache_write REAL NULL, -- USD per 1M tokens
  fetched_at INTEGER NOT NULL,
  PRIMARY KEY (source, model)
) STRICT, WITHOUT ROWID;

CREATE TABLE price_override (
  provider TEXT NOT NULL,
  model    TEXT NOT NULL,
  price_as TEXT NOT NULL, -- "<source>/<model>"
  PRIMARY KEY (provider, model)
) STRICT;

CREATE TABLE request_cost (
  log_id           TEXT PRIMARY KEY,
  at               INTEGER NOT NULL,
  provider         TEXT NOT NULL,
  model            TEXT NOT NULL,
  key_id           TEXT NOT NULL,
  actual_usd       REAL NULL,
  equivalent_usd   REAL NULL,
  actual_state     TEXT NOT NULL CHECK (actual_state IN ('exact','estimated','unpriced')),
  equivalent_state TEXT NOT NULL CHECK (equivalent_state IN ('exact','estimated','unpriced'))
) STRICT;

CREATE INDEX request_cost_at ON request_cost (at);

CREATE TABLE cost_daily (
  day                 TEXT NOT NULL,
  provider            TEXT NOT NULL,
  model               TEXT NOT NULL,
  key_id              TEXT NOT NULL, -- day = UTC YYYY-MM-DD
  requests            INTEGER NOT NULL,
  actual_usd          REAL NOT NULL,
  equivalent_usd      REAL NOT NULL,
  saving_usd          REAL NOT NULL, -- equivalent - actual over rows priced on both sides
  unpriced_actual     INTEGER NOT NULL,
  unpriced_equivalent INTEGER NOT NULL,
  PRIMARY KEY (day, provider, model, key_id)
) STRICT, WITHOUT ROWID;
