-- 0222: which accounts were used from the same device, address or network, so
-- staff can tell when a banned person comes back.
--
-- digest is an HMAC under a key derived from the server secret; no address,
-- cookie or User-Agent is stored, and the value cannot be reversed from a
-- database dump alone. kind keeps strong evidence (device) apart from weak
-- (address, and the coarser network it is in, both shared by many people).
--
-- A row is deleted 90 days after it was last seen, except while the account is
-- closed by staff or suspended: those are the accounts a new one is compared with.
CREATE TABLE account_fingerprints (
    user_id       UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    kind          TEXT        NOT NULL CHECK (kind IN ('device', 'address', 'network')),
    digest        TEXT        NOT NULL CHECK (char_length(digest) = 64),
    first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, kind, digest)
);

-- "Which other accounts share this one?"
CREATE INDEX account_fingerprints_digest_idx ON account_fingerprints (kind, digest);
