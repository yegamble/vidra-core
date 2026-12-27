-- name: CreateLiveStream :one
-- Create a live stream for a channel with a pre-hashed stream key. The raw key is
-- returned to the caller once by the service; only the hash is stored here.
INSERT INTO live_streams (channel_id, title, description, privacy, permanent, replay_enabled, stream_key_hash, scheduled_start_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, sqlc.narg('scheduled_start_at'))
RETURNING id, channel_id, title, description, privacy, state, permanent, replay_enabled, started_at, created_at, updated_at, scheduled_start_at;

-- name: GetLiveStreamByID :one
-- One live stream joined with its owning channel (owner_id for authz, handle +
-- display name for display). Never returns the stream key hash.
SELECT ls.id, ls.channel_id, ls.title, ls.description, ls.privacy, ls.state, ls.permanent,
       ls.replay_enabled, ls.started_at, ls.created_at, ls.updated_at, ls.scheduled_start_at,
       ls.terminated_at, ls.terminated_by, ls.termination_reason_code, ls.termination_reason,
       ch.owner_id, ch.handle AS channel_handle, ch.display_name AS channel_display_name,
       -- owner_hidden: the owner's content is not shown to the public.
       -- owner_barred: that, or suspended, so nothing new may go out either.
       (NOT u.is_active OR u.deleted_at IS NOT NULL)::boolean AS owner_hidden,
       ((NOT u.is_active OR u.deleted_at IS NOT NULL) OR EXISTS (SELECT 1 FROM account_sanctions x
                                              WHERE x.user_id = u.id AND x.kind = 'suspension'
                                                AND x.lifted_at IS NULL AND x.ends_at > now()))::boolean AS owner_barred
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
JOIN users u ON u.id = ch.owner_id
WHERE ls.id = $1;

-- name: ListLiveStreamsByChannel :many
-- A channel's live streams, newest first (owner management list). No key hash.
SELECT id, channel_id, title, description, privacy, state, permanent, replay_enabled, started_at, created_at, updated_at, scheduled_start_at,
       terminated_at, terminated_by, termination_reason_code, termination_reason
FROM live_streams
WHERE channel_id = sqlc.arg('channel_id')
ORDER BY created_at DESC, id
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountLiveStreamsByChannel :one
-- How many rows ListLiveStreamsByChannel would return, ignoring pagination.
SELECT count(*)::bigint FROM live_streams WHERE channel_id = sqlc.arg('channel_id');

-- name: ListLivePublicStreams :many
-- Public "Live now" listing: currently-live PUBLIC streams across all channels,
-- most-recently-started first. Unlisted/private streams and offline/ended streams
-- never appear. Joined with the owning channel for display; never the key hash.
--
-- Owner gate: an active owner who has not opted out of discovery (is_active,
-- NOT unlisted), the same clauses ListPublicVideosSorted and SearchChannels carry.
--
-- A16 ruling: the per-viewer mute/block clause, verbatim from
-- ListPublicVideosSorted and ListPublicVideosByChannel. This rail took NO viewer
-- at all, so a muted or blocked account's live stream stayed on the muter's home
-- rail while every other list had dropped it. viewer_id is NULL for an anonymous
-- caller, which makes both NOT EXISTS trivially true.
SELECT ls.id, ls.title, ls.description, ls.started_at,
       ch.handle AS channel_handle, ch.display_name AS channel_display_name
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
JOIN users u ON u.id = ch.owner_id
WHERE ls.state = 'live' AND ls.privacy = 'public'
  AND u.is_active = TRUE AND NOT u.unlisted
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = ch.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = ch.owner_id
  )
ORDER BY ls.started_at DESC NULLS LAST, ls.id
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountLivePublicStreams :one
-- How many rows ListLivePublicStreams would return, ignoring pagination. The
-- channels JOIN is part of the predicate, and so is the per-viewer mute/block
-- clause — a total that counted rows the list filters out would promise a page
-- the list cannot serve. CountLiveStreamsLive below counts ALL live sessions
-- (including private/unlisted) for the instance-wide publish cap and would
-- over-report this public rail.
SELECT count(*)::bigint
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
JOIN users u ON u.id = ch.owner_id
WHERE ls.state = 'live' AND ls.privacy = 'public'
  AND u.is_active = TRUE AND NOT u.unlisted
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = ch.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = ch.owner_id
  );

-- name: ListUpcomingLiveStreams :many
-- Public "Upcoming" listing (migration 0168): PUBLIC, offline streams that carry
-- a planned start, soonest first. A planned start up to one hour in the past is
-- still listed so a broadcaster who is a few minutes late reads "starting soon"
-- rather than vanishing; after that the announcement is stale and drops out
-- (the row is not touched — the owner can still edit or clear it).
--
-- Same visibility as every other public discovery surface: privacy = 'public'
-- only, an ACTIVE owner who has not opted out of discovery (is_active, NOT
-- unlisted — the clauses ListPublicVideosSorted and SearchChannels carry), a
-- stream no moderator terminated, and the per-viewer mute/block clause verbatim. channel_handle is an optional filter
-- for the channel page (NULL = every channel).
SELECT ls.id, ls.title, ls.description, ls.scheduled_start_at,
       ch.handle AS channel_handle, ch.display_name AS channel_display_name
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
JOIN users u ON u.id = ch.owner_id
WHERE ls.state = 'offline' AND ls.privacy = 'public'
  AND u.is_active = TRUE AND NOT u.unlisted
  AND ls.termination_reason_code IS NULL
  AND ls.scheduled_start_at IS NOT NULL
  AND ls.scheduled_start_at > now() - interval '1 hour'
  AND (sqlc.narg('channel_handle')::text IS NULL OR ch.handle = sqlc.narg('channel_handle')::text)
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = ch.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = ch.owner_id
  )
ORDER BY ls.scheduled_start_at, ls.id
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountUpcomingLiveStreams :one
-- How many rows ListUpcomingLiveStreams would return, ignoring pagination —
-- same predicate, including the viewer clause (a total that counted rows the
-- list filters out would promise a page it cannot serve).
SELECT count(*)::bigint
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
JOIN users u ON u.id = ch.owner_id
WHERE ls.state = 'offline' AND ls.privacy = 'public'
  AND u.is_active = TRUE AND NOT u.unlisted
  AND ls.termination_reason_code IS NULL
  AND ls.scheduled_start_at IS NOT NULL
  AND ls.scheduled_start_at > now() - interval '1 hour'
  AND (sqlc.narg('channel_handle')::text IS NULL OR ch.handle = sqlc.narg('channel_handle')::text)
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = ch.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = ch.owner_id
  );

-- name: UpdateLiveStreamKey :exec
-- Rotate a stream's key (store the new hash).
UPDATE live_streams SET stream_key_hash = $2, updated_at = now() WHERE id = $1;

-- name: UpdateLiveStream :one
-- Edit a stream's mutable metadata (title/description/privacy/permanent/
-- replay_enabled/scheduled_start_at — the last is REPLACED, so NULL clears it). The caller has already authorised ownership. Never touches the
-- stream key or live state.
UPDATE live_streams
SET title = $2, description = $3, privacy = $4, permanent = $5, replay_enabled = $6,
    -- A stream that went live after the caller's check cannot be announced.
    scheduled_start_at = CASE WHEN state = 'live' THEN NULL ELSE sqlc.narg('scheduled_start_at')::timestamptz END,
    updated_at = now()
WHERE id = $1
RETURNING id, channel_id, title, description, privacy, state, permanent, replay_enabled, started_at, created_at, updated_at, scheduled_start_at;

-- name: GetLiveStreamByKeyHash :one
-- Look up a stream by its key hash — the RTMP ingest boundary authenticates a
-- publisher by hashing the presented stream key. Returns id, channel + owner
-- (the per-user simultaneous-lives cap counts by owner, config-parity W11),
-- permanent (so stop can decide ended vs offline), current state, and whether
-- the owner is still active — a deactivated account keeps its stream key, and
-- without this the publish boundary would let a blocked creator broadcast to
-- the public "Live now" rail while every HTTP route refuses their token.
SELECT ls.id, ls.channel_id, ls.permanent, ls.state, ch.owner_id,
       (u.is_active AND NOT EXISTS (SELECT 1 FROM account_sanctions x
                                    WHERE x.user_id = u.id AND x.kind = 'suspension'
                                      AND x.lifted_at IS NULL AND x.ends_at > now()))::boolean AS owner_active
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
JOIN users u ON u.id = ch.owner_id
WHERE ls.stream_key_hash = $1;

-- name: CountLiveStreamsLive :one
-- How many sessions are currently live across the instance (the
-- live_max_instance_lives publish-callback cap, config-parity W11).
SELECT count(*) FROM live_streams WHERE state = 'live';

-- name: CountLiveStreamsLiveByOwner :one
-- How many sessions the given user currently has live across all their
-- channels (the live_max_user_lives publish-callback cap, config-parity W11).
SELECT count(*)
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
WHERE ls.state = 'live' AND ch.owner_id = $1;

-- name: ListOverdueLiveStreams :many
-- Currently-live sessions that started before the cutoff — the
-- live_max_duration_secs watchdog force-closes these (config-parity W11).
-- started_at IS NOT NULL guards streams that went live before started_at
-- tracking existed (migration 0076): with no session start there is nothing
-- truthful to measure, so they are never force-closed for length.
-- Sessions whose owner has been banned, closed or suspended since going live are
-- listed too, whatever their age; a NULL cutoff (no limit set) lists only those.
SELECT ls.id, ls.permanent, ls.started_at,
       ((NOT u.is_active OR u.deleted_at IS NOT NULL) OR EXISTS (SELECT 1 FROM account_sanctions x
                                              WHERE x.user_id = u.id AND x.kind = 'suspension'
                                                AND x.lifted_at IS NULL AND x.ends_at > now()))::boolean AS owner_barred
FROM live_streams ls
JOIN channels ch ON ch.id = ls.channel_id
JOIN users u ON u.id = ch.owner_id
WHERE ls.state = 'live'
  AND (ls.started_at < sqlc.narg('started_before')::timestamptz
       OR (NOT u.is_active OR u.deleted_at IS NOT NULL) OR EXISTS (SELECT 1 FROM account_sanctions x
                                              WHERE x.user_id = u.id AND x.kind = 'suspension'
                                                AND x.lifted_at IS NULL AND x.ends_at > now()))
ORDER BY ls.started_at, ls.id;

-- name: SetLiveStreamState :exec
-- Flip a stream's live state (offline/live/ended), set by the ingest boundary.
-- Entering 'live' from a non-live state stamps started_at (the current session's
-- start, surfaced by the public "Live now" listing); an idempotent re-assert of
-- 'live' (e.g. the post-rename re-invocation) preserves the original start;
-- leaving live (offline/ended) clears it.
--
-- Going live also CLEARS any moderator termination (migration 0141). A
-- terminated PERMANENT stream is not destroyed — its key is rotated and the
-- moderator's reason is shown to the creator — so if it is allowed to broadcast
-- again, carrying last month's takedown notice on its page forever would be a
-- lie about the current session. The audit trail keeps the history; the row
-- describes only what is true now. Leaving live does NOT clear it, because that
-- is precisely when the creator needs to read it.
UPDATE live_streams
SET state = $2,
    started_at = CASE
        WHEN $2 = 'live' AND state <> 'live' THEN now()
        WHEN $2 = 'live' THEN started_at
        ELSE NULL
    END,
    scheduled_start_at = CASE WHEN $2 = 'live' THEN NULL ELSE scheduled_start_at END,
    terminated_at = CASE WHEN $2 = 'live' THEN NULL ELSE terminated_at END,
    terminated_by = CASE WHEN $2 = 'live' THEN NULL ELSE terminated_by END,
    termination_reason_code = CASE WHEN $2 = 'live' THEN NULL ELSE termination_reason_code END,
    termination_reason = CASE WHEN $2 = 'live' THEN '' ELSE termination_reason END,
    updated_at = now()
WHERE id = $1;

-- name: DeleteLiveStream :execrows
DELETE FROM live_streams WHERE id = $1;

-- name: TerminateLiveStream :exec
-- End a live session and record WHY, in one statement (migration 0141).
--
-- One statement rather than a state flip plus an update, because the two must
-- not be separable: a crash between them would leave a stream ended with no
-- reason — indistinguishable from an ordinary publisher disconnect — and the
-- creator would be told nothing at all, which is the exact gap this closes.
--
-- The state is the caller's ($2): 'ended' for a one-shot stream, 'offline' for
-- a permanent one, mirroring what the duration watchdog and the stop hook
-- already decide. started_at is cleared exactly as leaving live always clears
-- it. reason_code may be NULL and reason may be '' — that combination is the
-- OWNER ending their own broadcast, which is not a moderation action.
UPDATE live_streams
SET state = $2,
    started_at = NULL,
    scheduled_start_at = NULL,
    terminated_at = now(),
    terminated_by = sqlc.narg('terminated_by'),
    termination_reason_code = sqlc.narg('termination_reason_code'),
    termination_reason = sqlc.arg('termination_reason'),
    updated_at = now()
WHERE id = $1;
