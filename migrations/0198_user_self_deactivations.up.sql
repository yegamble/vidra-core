-- 0198: the positive marker that an account was deactivated BY ITS OWNER, and
-- so may be reactivated by its owner (POST /auth/reactivate).
--
-- users.is_active=false is written by several unrelated paths — the owner's
-- self-deactivation, a staff ban, the hard-delete tombstone, a PeerTube import
-- of a suspended or MFA-enrolled source account, an admin-created account
-- discarded after a failed create — and bans made before 0155 have no
-- user_bans row. "Inactive and not banned" therefore does NOT mean "the owner
-- closed it"; inferring it would let suspended and held accounts back in.
-- Only the self-deactivation writes this row (in the same statement as the
-- flag), and every staff write of is_active, the discard and the tombstone
-- delete it in the same transaction as their own write.
--
-- No backfill: accounts deactivated before this migration have no marker and
-- stay admin-only (fail closed).
--
-- A separate table rather than a users column, for the same reason as 0155
-- (users has ~15 hand-listed RETURNING clauses) and for rollback: code that
-- predates this table simply never reads it, so an app-only rollback keeps
-- working and nobody becomes active because of it.
CREATE TABLE user_self_deactivations (
    user_id        UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    deactivated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
