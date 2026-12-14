-- Schema changes and one-time backfills share the transaction of the startup batch.
SELECT pg_advisory_xact_lock(426108971, 1);
CREATE TABLE IF NOT EXISTS accounts (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 issuer text NOT NULL, subject text NOT NULL, username text UNIQUE,
 UNIQUE(issuer,subject)
);
CREATE TABLE IF NOT EXISTS credentials (
 digest bytea PRIMARY KEY, account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
 kind text NOT NULL CHECK(kind IN ('session','device')), name text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS credentials_account ON credentials(account_id);
CREATE TABLE IF NOT EXISTS finds (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
 request_id text NOT NULL, substance text NOT NULL, dose text NOT NULL, brand text NOT NULL,
 location text NOT NULL, source text NOT NULL, picture bytea, hidden boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(account_id,request_id)
);
CREATE INDEX IF NOT EXISTS finds_recent_author ON finds(account_id,created_at DESC);
ALTER TABLE finds ADD COLUMN IF NOT EXISTS thumbnail bytea;
CREATE INDEX IF NOT EXISTS finds_photos ON finds(id DESC) WHERE picture IS NOT NULL AND NOT hidden;
CREATE TABLE IF NOT EXISTS reports (
 find_id bigint REFERENCES finds ON DELETE CASCADE, account_id bigint REFERENCES accounts ON DELETE CASCADE,
 PRIMARY KEY(find_id,account_id)
);
CREATE TABLE IF NOT EXISTS blocks (
 owner_id bigint REFERENCES accounts ON DELETE CASCADE, blocked_id bigint REFERENCES accounts ON DELETE CASCADE,
 PRIMARY KEY(owner_id,blocked_id)
);

CREATE INDEX IF NOT EXISTS finds_visible_author ON finds(account_id, id DESC) WHERE NOT hidden;
CREATE INDEX IF NOT EXISTS reports_account ON reports(account_id);
CREATE INDEX IF NOT EXISTS blocks_target ON blocks(blocked_id);

DO $$
BEGIN
 IF NOT EXISTS (SELECT FROM pg_constraint WHERE conrelid='blocks'::regclass AND conname='blocks_distinct_accounts') THEN
   ALTER TABLE blocks ADD CONSTRAINT blocks_distinct_accounts CHECK (owner_id <> blocked_id) NOT VALID;
   IF NOT EXISTS (SELECT FROM blocks WHERE owner_id=blocked_id) THEN
     ALTER TABLE blocks VALIDATE CONSTRAINT blocks_distinct_accounts;
   END IF;
 END IF;
 IF to_regclass('find_write_events') IS NULL THEN
   CREATE TABLE find_write_events (
     account_id bigint NOT NULL REFERENCES accounts ON DELETE CASCADE,
     kind text NOT NULL CHECK(kind IN ('create','photo')),
     occurred_at timestamptz NOT NULL DEFAULT now()
   );
   CREATE INDEX find_write_events_owner ON find_write_events(account_id,kind,occurred_at);
   INSERT INTO find_write_events(account_id,kind,occurred_at)
     SELECT account_id,'create',created_at FROM finds WHERE created_at > now() - interval '1 hour';
 END IF;
END $$;

CREATE INDEX IF NOT EXISTS find_write_events_expiry ON find_write_events(occurred_at);

ALTER TABLE finds ADD COLUMN IF NOT EXISTS latitude double precision CHECK (latitude BETWEEN -90 AND 90);
ALTER TABLE finds ADD COLUMN IF NOT EXISTS longitude double precision CHECK (longitude BETWEEN -180 AND 180);
DO $$
BEGIN
 -- Existing text locations are queued once for the background geocoder.
 IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='finds'::regclass AND attname='geocode_pending' AND NOT attisdropped) THEN
   ALTER TABLE finds ADD COLUMN geocode_pending boolean NOT NULL DEFAULT false;
   UPDATE finds SET geocode_pending = true WHERE location <> '' AND latitude IS NULL;
 END IF;
END $$;
CREATE INDEX IF NOT EXISTS finds_geocode_pending ON finds(id) WHERE geocode_pending;
CREATE INDEX IF NOT EXISTS finds_located ON finds(id DESC) WHERE latitude IS NOT NULL AND NOT hidden;
CREATE TABLE IF NOT EXISTS magic_links (
 digest bytea PRIMARY KEY, email text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS magic_links_email ON magic_links(email, created_at);
