-- name: CreateVideo :one
INSERT INTO videos (channel_id, title, description, privacy, category, language, license, publish_at, is_sensitive, comments_policy, download_enabled, publish_after_transcode, sensitive_reason, support, sensitive_flags)
VALUES (sqlc.arg('channel_id'), sqlc.arg('title'), sqlc.arg('description'), sqlc.arg('privacy'), sqlc.arg('category'), sqlc.arg('language'), sqlc.arg('license'), sqlc.arg('publish_at'), sqlc.arg('is_sensitive'), sqlc.arg('comments_policy'), sqlc.arg('download_enabled'), sqlc.arg('publish_after_transcode'), sqlc.arg('sensitive_reason'), sqlc.arg('support'), COALESCE(sqlc.arg('sensitive_flags')::text[], '{}'))
RETURNING id, channel_id, title, description, privacy, state, created_at, updated_at, category, language, license, publish_at, embed_privacy, embed_allowed_domains, is_sensitive, comments_policy, download_enabled, publish_after_transcode, pinned_comment_id, sensitive_reason, originally_published_at, short_code, peertube_uuid, transcode_generation, support, sensitive_flags, peertube_published_at;

-- name: CountPublicVideos :one
-- Public, published videos — the "local posts" count NodeInfo advertises. Only
-- these ever federate, so this is the right public-facing total.
SELECT count(*) FROM videos v
JOIN channels c ON c.id = v.channel_id
WHERE v.privacy = 'public' AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active);

-- name: CountPublicVideosByChannel :one
-- Public, published videos for one channel — the totalItems of its AP outbox.
-- A moderator-blocked video is not federated (T13), so it is not counted.
SELECT count(*) FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users u ON u.id = c.owner_id
WHERE v.channel_id = $1 AND v.privacy = 'public' AND v.state = 'published'
  AND u.is_active AND u.deleted_at IS NULL
  AND NOT EXISTS (SELECT FROM user_bans b WHERE b.user_id = u.id)
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id);

-- name: ListChannelOutboxVideos :many
-- One page of a channel's public, published videos (newest first) for the AP
-- outbox collection — the fields needed to render a Create{Video}, which since
-- the A29 remediation includes what makes the object PLAYABLE at a follower:
-- the duration, whether a poster exists (and its media type), and whether a
-- ready HLS ladder exists. A remote server that renders its own player needs
-- all three, and inferring them from a second query per row is how an outbox
-- page becomes N+1 lookups.
-- short_code builds the object's `url` (the human watch page). Its `id` stays
-- the uuid form and must never move: remote servers key on it.
SELECT v.id, v.title, v.description, v.short_code, v.support,
       v.created_at, v.updated_at, v.publish_at, v.originally_published_at,
       vm.duration_seconds,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       -- COALESCE, not a bare scalar subquery: a video with no poster makes the
       -- subquery NULL, and the column the row scans into is NOT NULL. The
       -- EXISTS above is what says whether there IS a poster; this only says
       -- what type it is.
       COALESCE((SELECT f.content_type FROM video_files f
                 WHERE f.video_id = v.id AND f.kind = 'thumbnail'
                 ORDER BY f.created_at DESC LIMIT 1), '')::text AS thumbnail_content_type,
       EXISTS (
           SELECT 1 FROM streaming_playlists sp
           WHERE sp.video_id = v.id AND sp.state = 'ready' AND sp.master_key <> ''
       ) AS has_hls,
       -- The PeerTube-required facts GetVideoFederationFacts carries for the
       -- pushed object (T05), so the walked outbox and the push agree.
       v.category, v.language, v.license, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, v.comments_policy,
       v.download_enabled, v.publish_after_transcode,
       CASE WHEN au.profile_public THEN au.username ELSE '' END::text AS owner_username,
       COALESCE(vc.views, 0)::bigint AS views,
       ARRAY(SELECT t.tag FROM video_tags t WHERE t.video_id = v.id ORDER BY t.tag)::text[] AS tags,
       ARRAY(SELECT cp.language FROM captions cp WHERE cp.video_id = v.id ORDER BY cp.language)::text[] AS caption_languages,
       COALESCE(th.id::text, '')::text AS thumbnail_file_id,
       COALESCE(th.storage_key, '')::text AS thumbnail_storage_key
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN LATERAL (
    -- The poster row /thumbnail serves: its OWN storage key (an importer
    -- reference-mode poster keeps its source key) and its id, which the
    -- poster-size cache keys on — a replaced poster is a new row.
    SELECT f.id, f.storage_key FROM video_files f
    WHERE f.video_id = v.id AND f.kind = 'thumbnail'
    ORDER BY f.created_at DESC LIMIT 1
) th ON true
WHERE v.channel_id = $1 AND v.privacy = 'public' AND v.state = 'published'
  AND au.is_active AND au.deleted_at IS NULL
  AND NOT EXISTS (SELECT FROM user_bans b WHERE b.user_id = au.id)
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
ORDER BY v.created_at DESC, v.id DESC
LIMIT $2 OFFSET $3;

-- name: GetVideoFederationFacts :one
-- What PeerTube's inbound Video validator requires (or a follower needs to
-- render) beyond GetVideoByID (T05): the owning account for attributedTo, the
-- view count, the hashtags and the caption languages. Federation-only, so the
-- hot GetVideoByID row stays as it is.
SELECT CASE WHEN au.profile_public THEN au.username ELSE '' END::text AS owner_username,
       COALESCE(vc.views, 0)::bigint AS views,
       ARRAY(SELECT t.tag FROM video_tags t WHERE t.video_id = v.id ORDER BY t.tag)::text[] AS tags,
       ARRAY(SELECT cp.language FROM captions cp WHERE cp.video_id = v.id ORDER BY cp.language)::text[] AS caption_languages,
       COALESCE(th.id::text, '')::text AS thumbnail_file_id,
       COALESCE(th.storage_key, '')::text AS thumbnail_storage_key
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN LATERAL (
    -- The poster row /thumbnail serves: its OWN storage key (an importer
    -- reference-mode poster keeps its source key) and its id, which the
    -- poster-size cache keys on — a replaced poster is a new row.
    SELECT f.id, f.storage_key FROM video_files f
    WHERE f.video_id = v.id AND f.kind = 'thumbnail'
    ORDER BY f.created_at DESC LIMIT 1
) th ON true
WHERE v.id = $1;

-- name: GetVideoByID :one
SELECT v.id, v.peertube_published_at AS source_published, v.short_code, v.channel_id, v.title, v.description, v.privacy, v.state, v.created_at, v.updated_at,
       v.category, v.language, v.license, v.publish_at, v.originally_published_at,
       v.is_sensitive, v.sensitive_flags, v.sensitive_reason, v.support,
       v.comments_policy, v.download_enabled, v.publish_after_transcode,
       c.owner_id, c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       -- Federation's outbound Video needs the duration, the poster's media type
       -- and whether a ready HLS ladder exists (A29 remediation). They ride this
       -- row rather than a second lookup for the same reason every other
       -- authorization-adjacent value does: two queries can disagree.
       vm.duration_seconds AS metadata_duration_seconds,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       -- COALESCE, not a bare scalar subquery: a video with no poster makes the
       -- subquery NULL, and the column the row scans into is NOT NULL. The
       -- EXISTS above is what says whether there IS a poster; this only says
       -- what type it is.
       COALESCE((SELECT f.content_type FROM video_files f
                 WHERE f.video_id = v.id AND f.kind = 'thumbnail'
                 ORDER BY f.created_at DESC LIMIT 1), '')::text AS thumbnail_content_type,
       EXISTS (
           SELECT 1 FROM streaming_playlists sp
           WHERE sp.video_id = v.id AND sp.state = 'ready' AND sp.master_key <> ''
       ) AS has_hls,
       -- Federation must not serve or push a moderator-blocked video (T13); the
       -- flag rides this row so the check cannot disagree with the read.
       (NOT au.is_active OR au.deleted_at IS NOT NULL OR EXISTS (SELECT FROM user_bans b WHERE b.user_id = au.id))::boolean AS owner_inactive,
       EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id) AS blocked
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE v.id = $1;

-- name: ListVideoIDsByOwner :many
-- Every video (any privacy/state) owned by a user, resolved via their channels.
-- Drives the IPFS mirror's unlisted-toggle re-evaluation (spec §3): flipping a user
-- unlisted must pull ALL their public videos (and derivatives) off the mirror, and
-- re-listing re-pins the still-eligible ones. Returns ALL of the owner's videos —
-- SyncVideo re-derives per-video eligibility (pin vs unpin) from committed state.
SELECT v.id
FROM videos v
JOIN channels c ON c.id = v.channel_id
WHERE c.owner_id = $1
ORDER BY v.id;

-- name: ListVideosByChannel :many
-- A channel's videos (owner view, all states) with discovery-card data plus
-- publish_at so the studio can badge scheduled videos. Paginated: this used to
-- have no LIMIT at all, so a channel with 50k videos serialised 50k rows on
-- every studio page load. sort accepts 'published_at' (oldest first) or
-- '-published_at' (newest first, the previous fixed behaviour and the default);
-- the id tiebreaker makes page boundaries stable.
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at, v.publish_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code,
       -- A moderator block changes neither state nor privacy, so without this
       -- column the owner's own management list shows a blocked video as
       -- 'published' while it 404s for everyone including them (A16 slice 2).
       -- It is selected only on the OWNER view; the public listing below never
       -- returns a blocked row at all.
       EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id) AS blocked,
       -- ...and WHY, which the A16 ruling made creator-facing: a creator told
       -- only that something was taken down cannot appeal it or fix the next
       -- upload. The subselect is correlated on the same row as `blocked`, so an
       -- unblocked video reads '' and the marker and its reason can never
       -- disagree. This is the OWNER listing; no public query selects it.
       COALESCE(
           (SELECT b.reason FROM video_blocks b WHERE b.video_id = v.id),
           ''
       )::text AS block_reason
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE v.channel_id = sqlc.arg('channel_id')
ORDER BY
    CASE WHEN sqlc.arg('sort')::text = 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END ASC,
    CASE WHEN sqlc.arg('sort')::text <> 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END DESC,
    v.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountVideosByChannel :one
-- How many rows ListVideosByChannel would return, ignoring pagination.
SELECT count(*)::bigint FROM videos v WHERE v.channel_id = sqlc.arg('channel_id');

-- name: ListOwnerVideos :many
-- Every video across ALL channels the caller OWNS (owner_id is the channel's
-- owner, so a foreign channel_id simply matches nothing — it can never widen
-- the scope). Optional filters, each NULL = off: q (case-insensitive title
-- substring, served by videos_title_trgm_idx; the caller escapes LIKE
-- wildcards), privacy, state, channel_id. Same row shape and ordering rules as
-- ListVideosByChannel so the studio list renders unchanged.
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at, v.publish_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code,
       EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id) AS blocked,
       COALESCE(
           (SELECT b.reason FROM video_blocks b WHERE b.video_id = v.id),
           ''
       )::text AS block_reason
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE c.owner_id = sqlc.arg('owner_id')
  AND (sqlc.narg('q')::text IS NULL OR v.title ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('privacy')::text IS NULL OR v.privacy = sqlc.narg('privacy')::text)
  AND (sqlc.narg('state')::text IS NULL OR v.state = sqlc.narg('state')::text)
  AND (sqlc.narg('channel_id')::uuid IS NULL OR v.channel_id = sqlc.narg('channel_id')::uuid)
ORDER BY
    CASE WHEN sqlc.arg('sort')::text = 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END ASC,
    CASE WHEN sqlc.arg('sort')::text <> 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END DESC,
    v.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountOwnerVideos :one
-- How many rows ListOwnerVideos would return, ignoring pagination.
SELECT count(*)::bigint
FROM videos v
JOIN channels c ON c.id = v.channel_id
WHERE c.owner_id = sqlc.arg('owner_id')
  AND (sqlc.narg('q')::text IS NULL OR v.title ILIKE '%' || sqlc.narg('q')::text || '%')
  AND (sqlc.narg('privacy')::text IS NULL OR v.privacy = sqlc.narg('privacy')::text)
  AND (sqlc.narg('state')::text IS NULL OR v.state = sqlc.narg('state')::text)
  AND (sqlc.narg('channel_id')::uuid IS NULL OR v.channel_id = sqlc.narg('channel_id')::uuid);

-- name: ListVideoIDsByChannel :many
-- Every video id in a channel, UNPAGINATED — the account-deletion sweep, which
-- must visit all of them (a delete that stopped at the UI page size would leave
-- orphaned blobs). Kept separate from ListVideosByChannel so the paginated UI
-- list can never lose its LIMIT again; only the id is needed here.
SELECT id FROM videos WHERE channel_id = $1 ORDER BY id;

-- name: ListPublicVideosByChannel :many
-- A channel's public, published videos with discovery-card data — plus its
-- 'internal' ones when the viewer is signed in (viewer_id non-NULL; 0160: the
-- tier is visible to any signed-in account of this instance, never anonymous).
-- Shape: one branch per sort direction, each a plain ORDER BY that
-- videos_channel_listing_idx (0210) serves, so the scan stops at the page; the
-- branch for the other direction is switched off by its sort test before it
-- reads anything. The owner mute/block check is evaluated once, and card data
-- is joined for the page only. TestChannelAndRelatedListsMatchTheReferenceStatements
-- holds the rows and their order to the previous single-sort form.
WITH page AS MATERIALIZED (
    (SELECT v.id, COALESCE(v.peertube_published_at, v.created_at) AS asc_key, NULL::timestamptz AS desc_key
     FROM videos v
     WHERE v.channel_id = sqlc.arg('channel_id') AND (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
       AND v.state = 'published'
       AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
       AND EXISTS (
           SELECT 1 FROM channels c
           WHERE c.id = sqlc.arg('channel_id')
             AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active)
             AND NOT EXISTS (
                 SELECT 1 FROM muted_accounts m
                 WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
             )
             AND NOT EXISTS (
                 SELECT 1 FROM user_blocks ub
                 WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
             )
       )
       AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
       AND sqlc.arg('sort')::text = 'published_at'
     ORDER BY COALESCE(v.peertube_published_at, v.created_at) ASC, v.id DESC
     LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset'))
    UNION ALL
    (SELECT v.id, NULL::timestamptz AS asc_key, COALESCE(v.peertube_published_at, v.created_at) AS desc_key
     FROM videos v
     WHERE v.channel_id = sqlc.arg('channel_id') AND (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
       AND v.state = 'published'
       AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
       AND EXISTS (
           SELECT 1 FROM channels c
           WHERE c.id = sqlc.arg('channel_id')
             AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active)
             AND NOT EXISTS (
                 SELECT 1 FROM muted_accounts m
                 WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
             )
             AND NOT EXISTS (
                 SELECT 1 FROM user_blocks ub
                 WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
             )
       )
       AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
       AND sqlc.arg('sort')::text <> 'published_at'
     ORDER BY COALESCE(v.peertube_published_at, v.created_at) DESC, v.id DESC
     LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset'))
)
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM page p
JOIN videos v ON v.id = p.id
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
ORDER BY p.asc_key ASC, p.desc_key DESC, v.id DESC;

-- name: CountPublicVideosByChannelVisible :one
-- How many rows ListPublicVideosByChannel would return, ignoring pagination.
-- The block predicate must stay identical: CountPublicVideosByChannel above
-- answers the AP outbox's question (it counts blocked videos too) and would
-- over-report this list. Same for the per-viewer mute/block clause added with
-- the A16 ruling — a total taken without it would promise the muter a page the
-- list cannot serve. The channels JOIN exists only to reach c.owner_id.
SELECT count(*)::bigint
FROM videos v
JOIN channels c ON c.id = v.channel_id
WHERE v.channel_id = sqlc.arg('channel_id') AND (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
  AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active)
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
  )
  AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid));

-- name: ListPublicVideosByOwner :many
-- TWIN of ListPublicVideosByChannel scoped to an ACCOUNT (every channel its
-- owner has — the profile Videos tab): the only difference is the owner scope,
-- so any visibility predicate edited there must be edited here and in the
-- count below. An account's public, published videos with discovery-card data — plus its
-- 'internal' ones when the viewer is signed in (viewer_id non-NULL; 0160: the
-- tier is visible to any signed-in account of this instance, never anonymous).
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE c.owner_id = sqlc.arg('owner_id')::uuid AND (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
  AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active)
  -- A16 ruling: the per-viewer mute/block clause, verbatim from
  -- ListPublicVideosSorted. It was missing here alone, so a muted account's own
  -- channel page kept listing everything the mute hid everywhere else, and an
  -- autosuggest channel hit linked straight to it. viewer_id is NULL for an
  -- anonymous caller, which makes both NOT EXISTS trivially true.
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
  )
  -- Sensitive-content "hide" moved INTO the query (it used to be a Go-side skip
  -- over the whole result set). With a LIMIT that filter has to be in SQL or a
  -- page would silently return fewer rows than asked for and the total would
  -- count rows the caller can never see.
  AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
ORDER BY
    CASE WHEN sqlc.arg('sort')::text = 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END ASC,
    CASE WHEN sqlc.arg('sort')::text <> 'published_at' THEN COALESCE(v.peertube_published_at, v.created_at) END DESC,
    v.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountPublicVideosByOwnerVisible :one
-- How many rows ListPublicVideosByOwner would return, ignoring pagination.
-- The block predicate must stay identical: CountPublicVideosByChannel above
-- answers the AP outbox's question (it counts blocked videos too) and would
-- over-report this list. Same for the per-viewer mute/block clause added with
-- the A16 ruling — a total taken without it would promise the muter a page the
-- list cannot serve. The channels JOIN exists only to reach c.owner_id.
SELECT count(*)::bigint
FROM videos v
JOIN channels c ON c.id = v.channel_id
WHERE c.owner_id = sqlc.arg('owner_id')::uuid AND (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
  AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active)
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
  )
  AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid));

-- name: ListPublicVideosSorted :many
-- The public feed, joined with view counts and thumbnail availability so cards
-- have what they need, ordered by the requested mode:
--   recent   -> newest first (the NULL CASE terms fall through to created_at)
--   popular  -> most all-time views first
--   trending -> views decayed by age (Hacker-News-style gravity)
--   originally_published_at -> newest first by the creator-declared original
--               date, falling back to created_at when unset (and for remote rows)
--   name     -> title A-Z, case-insensitive
-- Every mode ends in the same created_at DESC, id DESC tiebreak, so a page
-- boundary is deterministic. (No likes sort: it needs a denormalised counter.)
-- Optional filters (NULL = off): tag (exact, tags are stored lowercased),
-- category, and language (taxonomy ids; validated by the HTTP layer).
-- include_remote (feed ?scope=all, remote-content §4) UNIONs in federated
-- remote videos (metadata-only cards flagged remote, carrying origin domain +
-- watch/stream URLs). Remote videos have no local taxonomy/tags, so any active
-- tag/category/language filter excludes them; they have no local views, so
-- popular/trending sort them after viewed local videos. Blocked instances hide
-- remote rows for everyone; a signed-in viewer's muted instances hide them too.
-- A signed-in viewer (viewer_id non-NULL) also gets local 'internal' videos
-- (0160); an anonymous one, and every federated/RSS/sitemap caller, does not.
SELECT feed.id, feed.remote, feed.channel_id, feed.title, feed.description,
       feed.privacy, feed.state, feed.created_at, feed.updated_at, feed.views,
       feed.has_thumbnail, feed.channel_handle, feed.channel_display_name,
       feed.author_display_name,
       feed.duration_seconds, feed.domain, feed.watch_url, feed.stream_url,
       feed.is_sensitive, feed.sensitive_flags, feed.sensitive_reason, feed.listed_at, feed.short_code
FROM (
    SELECT v.id,
           false AS remote,
           v.channel_id,
           v.title, v.description, v.privacy, v.state,
           v.created_at, v.updated_at,
           COALESCE(vc.views, 0)::bigint AS views,
           COALESCE(v.originally_published_at, v.created_at) AS sort_at,
           EXISTS (
               SELECT 1 FROM video_files f
               WHERE f.video_id = v.id AND f.kind = 'thumbnail'
           ) AS has_thumbnail,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           au.display_name AS author_display_name,
           vm.duration_seconds,
           ''::text AS domain,
           ''::text AS watch_url,
           NULL::text AS stream_url,
           v.is_sensitive, v.sensitive_flags,
           v.sensitive_reason,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
      AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
      )
      -- §13: owners the viewer has BLOCKED are hidden too (per-viewer, like mutes).
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
      )
      AND (sqlc.narg('tag')::text IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t WHERE t.video_id = v.id AND t.tag = sqlc.narg('tag')
      ))
      AND (sqlc.narg('category')::text IS NULL OR v.category = sqlc.narg('category'))
      AND (sqlc.narg('language')::text[] IS NULL OR v.language = ANY(sqlc.narg('language')::text[]))
      -- Unlisted owners (§16) are excluded from discovery; direct URLs still serve.
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      -- Sensitive-content policy "hide" (instance-platform-info): flagged videos
      -- drop out of PUBLIC discovery only (owner/admin/direct reads unfiltered).
      AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at, rv.updated_at,
           0::bigint AS views,
           COALESCE(rv.published_at, rv.fetched_at) AS sort_at,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username AS channel_display_name,
           ''::text AS author_display_name,
           rv.duration_seconds,
           ra.domain,
           rv.watch_url,
           rv.stream_url,
           rv.is_sensitive, rv.sensitive_flags,
           ''::text AS sensitive_reason,
           COALESCE(rv.published_at, rv.fetched_at)::timestamptz AS listed_at, ''::text AS short_code
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    WHERE sqlc.arg('include_remote')::bool
      AND sqlc.narg('tag')::text IS NULL
      AND sqlc.narg('category')::text IS NULL
      AND sqlc.narg('language')::text[] IS NULL
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      -- The origin's sensitive flag under the same policy as v.is_sensitive (T05).
      AND NOT (rv.is_sensitive AND vidra_sensitive_hidden(rv.is_sensitive, rv.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = sqlc.narg('viewer_id') AND mi.domain = ra.domain
      )
      -- The per-remote-ACCOUNT block (A29-F7, migration 0138). Before it, the
      -- only control a viewer had against one remote person was blocking their
      -- whole instance — one troll costing them every creator on that server.
      -- One-directional like every other viewer control: it hides them from the
      -- blocker, not the blocker from them.
      --
      -- Read through remote_actor_block_reach (0142), which is where "blocked
      -- for this reader" is defined ONCE: it expands a block of an ACCOUNT along
      -- attributedTo to every channel actor that account owns — the rehearsal's
      -- finding that a block of @name@domain hid nothing because the videos are
      -- attributed to the Group — and unions in the admin's instance-wide
      -- per-actor blocks as rows with a NULL blocker_id, which is why the
      -- predicate reads "mine OR everyone's". A NULL viewer (anonymous) keeps
      -- only the admin half, which is exactly the difference between the scopes.
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = sqlc.narg('viewer_id') OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
) AS feed
ORDER BY
    CASE WHEN sqlc.arg('sort')::text = 'popular' THEN feed.views END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'trending'
         THEN feed.views::float8
              / power(EXTRACT(EPOCH FROM (now() - feed.created_at))::float8 / 3600.0 + 2.0, 1.5)
    END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'originally_published_at' THEN feed.sort_at END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'name' THEN lower(feed.title) END ASC,
    CASE WHEN sqlc.arg('sort')::text = 'recent' THEN feed.listed_at
         ELSE feed.created_at END DESC, feed.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: ListPublicVideosRecent :many
-- ListPublicVideosSorted for the one shape most page loads ask for: an
-- ANONYMOUS caller, local scope, no tag/category/language, sort=recent. With no
-- viewer the per-viewer predicates are constants (no mutes, no blocks, no
-- 'internal' rows) and vidra_sensitive_hidden(.., NULL) is exactly
-- "is_sensitive AND hide_sensitive", so the page can be read off
-- videos_public_published_idx and stop after LIMIT rows instead of building
-- every public row first. The unlisted-owner rule is an anti-join on the few
-- unlisted owners' channels. Card columns are joined for the page only, and are
-- the same columns in the same order as ListPublicVideosSorted.
WITH page AS MATERIALIZED (
    SELECT v.id, COALESCE(v.peertube_published_at, v.created_at) AS published_sort
    FROM videos v
    WHERE v.privacy = 'public' AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM channels uc JOIN users u ON u.id = uc.owner_id
          WHERE uc.id = v.channel_id AND (u.unlisted OR NOT u.is_active)
      )
      AND NOT (v.is_sensitive AND sqlc.arg('hide_sensitive')::bool)
    ORDER BY published_sort DESC, v.id DESC
    LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset')
)
SELECT v.id, false AS remote, v.channel_id, v.title, v.description,
       v.privacy, v.state, v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds,
       ''::text AS domain, ''::text AS watch_url, NULL::text AS stream_url,
       v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM page p
JOIN videos v ON v.id = p.id
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
ORDER BY p.published_sort DESC, p.id DESC;

-- name: ListPublicVideosRanked :many
-- The same anonymous, local, unfiltered shape as ListPublicVideosRecent for the
-- sorts no index can order (popular, trending, originally_published_at, name):
-- rank on the id and the sort key alone, keep the page, then join the card
-- columns for those rows. The ORDER BY terms mirror ListPublicVideosSorted one
-- for one, so both statements return the same rows in the same order.
WITH page AS MATERIALIZED (
    SELECT v.id, v.created_at,
           CASE WHEN sqlc.arg('sort')::text = 'popular' THEN COALESCE(vc.views, 0)::bigint END AS by_views,
           CASE WHEN sqlc.arg('sort')::text = 'trending'
                THEN COALESCE(vc.views, 0)::float8
                     / power(EXTRACT(EPOCH FROM (now() - v.created_at))::float8 / 3600.0 + 2.0, 1.5)
           END AS by_score,
           CASE WHEN sqlc.arg('sort')::text = 'originally_published_at'
                THEN COALESCE(v.originally_published_at, v.created_at) END AS by_date,
           CASE WHEN sqlc.arg('sort')::text = 'name' THEN lower(v.title) END AS by_name
    FROM videos v
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    WHERE v.privacy = 'public' AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM channels uc JOIN users u ON u.id = uc.owner_id
          WHERE uc.id = v.channel_id AND (u.unlisted OR NOT u.is_active)
      )
      AND NOT (v.is_sensitive AND sqlc.arg('hide_sensitive')::bool)
    ORDER BY by_views DESC, by_score DESC, by_date DESC, by_name ASC, v.created_at DESC, v.id DESC
    LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset')
)
SELECT v.id, false AS remote, v.channel_id, v.title, v.description,
       v.privacy, v.state, v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds,
       ''::text AS domain, ''::text AS watch_url, NULL::text AS stream_url,
       v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM page p
JOIN videos v ON v.id = p.id
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
ORDER BY p.by_views DESC, p.by_score DESC, p.by_date DESC, p.by_name ASC, p.created_at DESC, p.id DESC;

-- name: CountPublicVideosLocal :one
-- CountPublicVideosSorted for the anonymous, local, unfiltered shape: the total
-- that goes with ListPublicVideosRecent and ListPublicVideosRanked.
-- It stops at stop_after rows (NULL counts them all); see video.Total.
SELECT count(*)::bigint FROM (
SELECT 1
FROM videos v
WHERE v.privacy = 'public' AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND NOT EXISTS (
      SELECT 1 FROM channels uc JOIN users u ON u.id = uc.owner_id
      WHERE uc.id = v.channel_id AND (u.unlisted OR NOT u.is_active)
  )
  AND NOT (v.is_sensitive AND sqlc.arg('hide_sensitive')::bool)
LIMIT sqlc.narg('stop_after')::bigint
) AS counted;

-- name: CountPublicVideosSorted :one
-- How many rows ListPublicVideosSorted would return for the same filters,
-- viewer and scope, ignoring pagination. The whole UNION body is repeated
-- verbatim because every one of its predicates is per-request: mutes and
-- blocks are per-VIEWER, and ?scope=local drops the remote arm entirely. A
-- total taken over anything wider would promise pages the feed cannot serve.
-- The sort mode is deliberately absent: ordering cannot change a count.
-- It stops at stop_after rows (NULL counts them all); see video.Total.
SELECT count(*)::bigint FROM (
SELECT 1
FROM (
    SELECT v.id,
           false AS remote,
           v.channel_id,
           v.title, v.description, v.privacy, v.state,
           v.created_at, v.updated_at,
           COALESCE(vc.views, 0)::bigint AS views,
           EXISTS (
               SELECT 1 FROM video_files f
               WHERE f.video_id = v.id AND f.kind = 'thumbnail'
           ) AS has_thumbnail,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           au.display_name AS author_display_name,
           vm.duration_seconds,
           ''::text AS domain,
           ''::text AS watch_url,
           NULL::text AS stream_url,
           v.is_sensitive, v.sensitive_flags,
           v.sensitive_reason
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE (v.privacy = 'public' OR (v.privacy = 'internal' AND sqlc.narg('viewer_id')::uuid IS NOT NULL))
      AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
      )
      -- §13: owners the viewer has BLOCKED are hidden too (per-viewer, like mutes).
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
      )
      AND (sqlc.narg('tag')::text IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t WHERE t.video_id = v.id AND t.tag = sqlc.narg('tag')
      ))
      AND (sqlc.narg('category')::text IS NULL OR v.category = sqlc.narg('category'))
      AND (sqlc.narg('language')::text[] IS NULL OR v.language = ANY(sqlc.narg('language')::text[]))
      -- Unlisted owners (§16) are excluded from discovery; direct URLs still serve.
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      -- Sensitive-content policy "hide" (instance-platform-info): flagged videos
      -- drop out of PUBLIC discovery only (owner/admin/direct reads unfiltered).
      AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at, rv.updated_at,
           0::bigint AS views,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username AS channel_display_name,
           ''::text AS author_display_name,
           rv.duration_seconds,
           ra.domain,
           rv.watch_url,
           rv.stream_url,
           rv.is_sensitive, rv.sensitive_flags,
           ''::text AS sensitive_reason
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    WHERE sqlc.arg('include_remote')::bool
      AND sqlc.narg('tag')::text IS NULL
      AND sqlc.narg('category')::text IS NULL
      AND sqlc.narg('language')::text[] IS NULL
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      -- The origin's sensitive flag under the same policy as v.is_sensitive (T05).
      AND NOT (rv.is_sensitive AND vidra_sensitive_hidden(rv.is_sensitive, rv.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = sqlc.narg('viewer_id') AND mi.domain = ra.domain
      )
      -- The per-remote-ACCOUNT block (A29-F7, migration 0138). Before it, the
      -- only control a viewer had against one remote person was blocking their
      -- whole instance — one troll costing them every creator on that server.
      -- One-directional like every other viewer control: it hides them from the
      -- blocker, not the blocker from them.
      --
      -- Read through remote_actor_block_reach (0142), which is where "blocked
      -- for this reader" is defined ONCE: it expands a block of an ACCOUNT along
      -- attributedTo to every channel actor that account owns — the rehearsal's
      -- finding that a block of @name@domain hid nothing because the videos are
      -- attributed to the Group — and unions in the admin's instance-wide
      -- per-actor blocks as rows with a NULL blocker_id, which is why the
      -- predicate reads "mine OR everyone's". A NULL viewer (anonymous) keeps
      -- only the admin half, which is exactly the difference between the scopes.
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = sqlc.narg('viewer_id') OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
) AS feed
LIMIT sqlc.narg('stop_after')::bigint
) AS counted;

-- name: ListSubscriptionVideos :many
-- The "subscriptions" feed (remote-content §3): a UNION of public (and, the
-- follower being signed in by definition, 'internal' — 0160), published
-- videos from the LOCAL channels the user follows and the ingested remote
-- videos of their ACCEPTED remote-channel follows, newest first, with the same
-- discovery-card shape as the main feed. Remote cards are flagged remote and
-- carry the origin domain + watch/stream URLs; instance mutes (the user's) and
-- the admin instance blocklist hide remote rows.
-- Shape: the page is chosen on narrow rows (id, remote, listed_at) and only
-- those rows are joined to their card data, instead of building every followed
-- row with its joins and sorting the lot. The visibility predicates are the
-- previous statement's; TestSubscriptionFeedMatchesTheReferenceStatement holds
-- rows and order to it.
WITH page AS MATERIALIZED (
    SELECT e.id, e.remote, e.listed_at
    FROM (
        SELECT v.id, false AS remote,
               COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at
        FROM channel_follows cf
        JOIN channels fc ON fc.id = cf.channel_id
        JOIN videos v ON v.channel_id = fc.id
        WHERE cf.follower_id = sqlc.arg('follower_id')
          AND v.privacy IN ('public', 'internal') AND v.state = 'published'
          AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
          AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = fc.owner_id AND NOT hu.is_active)
          AND NOT EXISTS (
              SELECT 1 FROM muted_accounts m
              WHERE m.muter_id = sqlc.arg('follower_id') AND m.muted_id = fc.owner_id
          )
          AND NOT EXISTS (
              SELECT 1 FROM user_blocks ub
              WHERE ub.blocker_id = sqlc.arg('follower_id') AND ub.blocked_id = fc.owner_id
          )
        UNION ALL
        SELECT rv.id, true AS remote,
               COALESCE(rv.published_at, rv.fetched_at)::timestamptz AS listed_at
        FROM remote_videos rv
        JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
        WHERE NOT sqlc.arg('local_only')::bool
          AND EXISTS (
              SELECT 1 FROM remote_channel_follows rcf
              WHERE rcf.user_id = sqlc.arg('follower_id')
                AND rcf.remote_actor_url = rv.remote_actor_url
                AND rcf.state = 'accepted'
          )
          AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
          AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
          AND NOT EXISTS (
              SELECT 1 FROM muted_instances mi
              WHERE mi.muter_id = sqlc.arg('follower_id') AND mi.domain = ra.domain
          )
          AND NOT EXISTS (
              SELECT 1 FROM remote_actor_block_reach rab
              WHERE (rab.blocker_id = sqlc.arg('follower_id') OR rab.blocker_id IS NULL)
                AND rab.actor_url = rv.remote_actor_url
          )
    ) e
    ORDER BY e.listed_at DESC, e.id DESC
    LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset')
)
SELECT h.id, h.remote, h.channel_id, h.title, h.description,
       h.privacy, h.state, h.created_at, h.updated_at, h.views,
       h.has_thumbnail, h.channel_handle, h.channel_display_name,
       h.author_display_name,
       h.duration_seconds, h.domain, h.watch_url, h.stream_url,
       h.is_sensitive, h.sensitive_flags, h.sensitive_reason, h.listed_at, h.short_code
FROM page p
CROSS JOIN LATERAL (
    SELECT v.id,
           false AS remote,
           v.channel_id,
           v.title, v.description, v.privacy, v.state,
           v.created_at, v.updated_at,
           COALESCE(vc.views, 0)::bigint AS views,
           EXISTS (
               SELECT 1 FROM video_files f
               WHERE f.video_id = v.id AND f.kind = 'thumbnail'
           ) AS has_thumbnail,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           au.display_name AS author_display_name,
           vm.duration_seconds,
           ''::text AS domain,
           ''::text AS watch_url,
           NULL::text AS stream_url,
           v.is_sensitive, v.sensitive_flags,
           v.sensitive_reason,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE NOT p.remote AND v.id = p.id
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at, rv.updated_at,
           0::bigint AS views,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username AS channel_display_name,
           ''::text AS author_display_name,
           rv.duration_seconds,
           ra.domain,
           rv.watch_url,
           rv.stream_url,
           rv.is_sensitive, rv.sensitive_flags,
           ''::text AS sensitive_reason,
           COALESCE(rv.published_at, rv.fetched_at)::timestamptz AS listed_at, ''::text AS short_code
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    WHERE p.remote AND rv.id = p.id
) h
ORDER BY p.listed_at DESC, p.id DESC;

-- name: CountSubscriptionVideos :one
-- How many rows ListSubscriptionVideos would return for the same follower,
-- ignoring pagination. The follow sets, mutes, blocks and instance
-- blocklist are all part of the predicate and are repeated verbatim.
SELECT count(*)::bigint
FROM (
    SELECT v.id,
           false AS remote,
           v.channel_id,
           v.title, v.description, v.privacy, v.state,
           v.created_at, v.updated_at,
           COALESCE(vc.views, 0)::bigint AS views,
           EXISTS (
               SELECT 1 FROM video_files f
               WHERE f.video_id = v.id AND f.kind = 'thumbnail'
           ) AS has_thumbnail,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           au.display_name AS author_display_name,
           vm.duration_seconds,
           ''::text AS domain,
           ''::text AS watch_url,
           NULL::text AS stream_url,
           v.is_sensitive, v.sensitive_flags,
           v.sensitive_reason
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE v.privacy IN ('public', 'internal') AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (SELECT 1 FROM users hu WHERE hu.id = c.owner_id AND NOT hu.is_active)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.arg('follower_id') AND m.muted_id = c.owner_id
      )
      -- §13: owners the follower has BLOCKED are hidden too.
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.arg('follower_id') AND ub.blocked_id = c.owner_id
      )
      AND v.channel_id IN (
          SELECT channel_id FROM channel_follows WHERE follower_id = sqlc.arg('follower_id')
      )
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at, rv.updated_at,
           0::bigint AS views,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username AS channel_display_name,
           ''::text AS author_display_name,
           rv.duration_seconds,
           ra.domain,
           rv.watch_url,
           rv.stream_url,
           rv.is_sensitive, rv.sensitive_flags,
           ''::text AS sensitive_reason
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    WHERE EXISTS (
          SELECT 1 FROM remote_channel_follows rcf
          WHERE rcf.user_id = sqlc.arg('follower_id')
            AND rcf.remote_actor_url = rv.remote_actor_url
            AND rcf.state = 'accepted'
      )
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = sqlc.arg('follower_id') AND mi.domain = ra.domain
      )
      -- The per-remote-ACCOUNT block (A29-F7, migration 0138). Before it, the
      -- only control a viewer had against one remote person was blocking their
      -- whole instance — one troll costing them every creator on that server.
      -- One-directional like every other viewer control: it hides them from the
      -- blocker, not the blocker from them.
      --
      -- Read through remote_actor_block_reach (0142), which is where "blocked
      -- for this reader" is defined ONCE: it expands a block of an ACCOUNT along
      -- attributedTo to every channel actor that account owns — the rehearsal's
      -- finding that a block of @name@domain hid nothing because the videos are
      -- attributed to the Group — and unions in the admin's instance-wide
      -- per-actor blocks as rows with a NULL blocker_id, which is why the
      -- predicate reads "mine OR everyone's". A NULL viewer (anonymous) keeps
      -- only the admin half, which is exactly the difference between the scopes.
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = sqlc.arg('follower_id') OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
) AS feed;

-- name: SearchPublicVideosScan :many
-- The corpus-scan form of SearchPublicVideos (videos_search.sql): the same rows in
-- the same order for every input — TestLocalSearchMatchesTheScanStatements
-- asserts it — reading every public video and filtering. It is the cheaper
-- of the two only when the query yields no trigram (no run of three letters
-- or digits), where the index-driven form has to walk the whole GIN index;
-- video.SearchPublic routes on exactly that, so this is a cost choice, never
-- a behaviour one. Keep the two in step.
--
-- Public, published title search with discovery-card data. A local video also
-- matches when one of its (lowercased) tags contains the query substring;
-- ranking stays title-similarity first, so tag-only matches sort later.
-- Ingested remote videos are UNIONed in by title match (remote-content §4),
-- flagged remote with origin domain + watch/stream URLs; blocked instances
-- hide them for everyone and a signed-in viewer's instance mutes hide them too.
--
-- Sorting follows ListAdminVideos: sqlc cannot parameterise ORDER BY, so each
-- accepted ordering is a CASE branch over the bound `sort` argument and a branch
-- that does not match evaluates to NULL for every row, which is a no-op.
-- 'relevance' is the default and reproduces the previous fixed
-- `search_rank DESC, created_at DESC, id DESC` exactly. As in the admin list,
-- Publication sorting uses a local import's source date when available. The
-- remote arm already projects COALESCE(published_at, fetched_at)
-- as its creation-time fallback.
--
-- The duration and publish-window filters are applied at the OUTER level, over
-- the union, so they narrow local and remote rows by the same predicate. A row
-- whose duration is unknown (NULL — no probe has run, or a remote actor that
-- never advertised one) fails a duration bound rather than passing it: the
-- filter answers "provably within the range", and an unknown length cannot be
-- proven to be. The tag-set filters are local-only, like the single ?tag: remote
-- rows carry no local taxonomy, so any active tag set excludes them outright.
SELECT feed.id, feed.remote, feed.channel_id, feed.title, feed.description,
       feed.privacy, feed.state, feed.created_at, feed.updated_at, feed.views,
       feed.has_thumbnail, feed.channel_handle, feed.channel_display_name,
       feed.author_display_name,
       feed.duration_seconds, feed.domain, feed.watch_url, feed.stream_url,
       feed.is_sensitive, feed.sensitive_flags, feed.sensitive_reason, feed.listed_at, feed.short_code
FROM (
    SELECT v.id,
           false AS remote,
           v.channel_id,
           v.title, v.description, v.privacy, v.state,
           v.created_at, v.updated_at,
           COALESCE(vc.views, 0)::bigint AS views,
           EXISTS (
               SELECT 1 FROM video_files f
               WHERE f.video_id = v.id AND f.kind = 'thumbnail'
           ) AS has_thumbnail,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           au.display_name AS author_display_name,
           vm.duration_seconds,
           ''::text AS domain,
           ''::text AS watch_url,
           NULL::text AS stream_url,
           v.is_sensitive, v.sensitive_flags,
           v.sensitive_reason,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code,
           similarity(v.title, sqlc.arg('query')) AS search_rank
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE v.privacy = 'public' AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
      )
      -- §13: owners the viewer has BLOCKED are hidden too (per-viewer, like mutes).
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
      )
      AND (v.title ILIKE '%' || sqlc.arg('query') || '%'
           OR EXISTS (
               SELECT 1 FROM video_tags t
               WHERE t.video_id = v.id AND t.tag ILIKE '%' || sqlc.arg('query') || '%'
           ))
      -- Optional facet filters (NULL = off), mirroring the feed: an exact
      -- free-form tag and the category/language/license taxonomy ids.
      AND (sqlc.narg('tag')::text IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t WHERE t.video_id = v.id AND t.tag = sqlc.narg('tag')
      ))
      AND (sqlc.narg('category')::text IS NULL OR v.category = sqlc.narg('category'))
      AND (sqlc.narg('language')::text IS NULL OR v.language = sqlc.narg('language'))
      AND (sqlc.narg('license')::text IS NULL OR v.license = sqlc.narg('license'))
      -- Tag SETS (NULL = off). one_of is a disjunction; all_of demands every
      -- listed tag, counted DISTINCT so a caller repeating a tag cannot make the
      -- comparison unsatisfiable. Both arrive lowercased, like ?tag.
      AND (sqlc.narg('tags_one_of')::text[] IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_one_of')::text[])
      ))
      AND (sqlc.narg('tags_all_of')::text[] IS NULL OR (
          SELECT count(DISTINCT t.tag) FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_all_of')::text[])
      ) = (
          -- The DISTINCT count of the REQUESTED tags, not cardinality(): a
          -- caller sending ?tags_all_of=go,go would otherwise be asking for two
          -- matches of one tag, which the left side (also DISTINCT) can never
          -- reach, and the filter would silently match nothing.
          SELECT count(DISTINCT want) FROM unnest(sqlc.narg('tags_all_of')::text[]) AS want
      ))
      -- Unlisted owners (§16) are excluded from discovery; direct URLs still serve.
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      -- Sensitive-content policy "hide" (instance-platform-info): flagged videos
      -- drop out of PUBLIC discovery only (owner/admin/direct reads unfiltered).
      -- A flagless row's answer is hide_sensitive itself (the function's first
      -- branch); asking the function per row was most of this statement's time.
      AND NOT (v.is_sensitive AND CASE WHEN cardinality(v.sensitive_flags) = 0
                                       THEN sqlc.arg('hide_sensitive')::bool
                                       ELSE vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid) END)
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at, rv.updated_at,
           0::bigint AS views,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username AS channel_display_name,
           ''::text AS author_display_name,
           rv.duration_seconds,
           ra.domain,
           rv.watch_url,
           rv.stream_url,
           rv.is_sensitive, rv.sensitive_flags,
           ''::text AS sensitive_reason,
           COALESCE(rv.published_at, rv.fetched_at)::timestamptz AS listed_at, ''::text AS short_code,
           similarity(rv.title, sqlc.arg('query')) AS search_rank
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    -- Remote videos carry no local taxonomy/tags, so any active facet filter
    -- excludes them (matching the main feed's behavior). The tag SETS are part
    -- of that rule for the same reason; duration and the publish window are not,
    -- because a remote row does carry both and is filtered on them below.
    WHERE sqlc.narg('tag')::text IS NULL
      AND sqlc.narg('category')::text IS NULL
      AND sqlc.narg('language')::text IS NULL
      AND sqlc.narg('license')::text IS NULL
      AND sqlc.narg('tags_one_of')::text[] IS NULL
      AND sqlc.narg('tags_all_of')::text[] IS NULL
      AND rv.title ILIKE '%' || sqlc.arg('query') || '%'
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      -- The origin's sensitive flag under the same policy as v.is_sensitive (T05).
      AND NOT (rv.is_sensitive AND vidra_sensitive_hidden(rv.is_sensitive, rv.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = sqlc.narg('viewer_id') AND mi.domain = ra.domain
      )
      -- The per-remote-ACCOUNT block (A29-F7, migration 0138). Before it, the
      -- only control a viewer had against one remote person was blocking their
      -- whole instance — one troll costing them every creator on that server.
      -- One-directional like every other viewer control: it hides them from the
      -- blocker, not the blocker from them.
      --
      -- Read through remote_actor_block_reach (0142), which is where "blocked
      -- for this reader" is defined ONCE: it expands a block of an ACCOUNT along
      -- attributedTo to every channel actor that account owns — the rehearsal's
      -- finding that a block of @name@domain hid nothing because the videos are
      -- attributed to the Group — and unions in the admin's instance-wide
      -- per-actor blocks as rows with a NULL blocker_id, which is why the
      -- predicate reads "mine OR everyone's". A NULL viewer (anonymous) keeps
      -- only the admin half, which is exactly the difference between the scopes.
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = sqlc.narg('viewer_id') OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
) AS feed
WHERE (sqlc.narg('duration_min')::int IS NULL OR feed.duration_seconds >= sqlc.narg('duration_min')::int)
  AND (sqlc.narg('duration_max')::int IS NULL OR feed.duration_seconds <= sqlc.narg('duration_max')::int)
  AND (sqlc.narg('published_after')::timestamptz IS NULL OR feed.listed_at >= sqlc.narg('published_after')::timestamptz)
  AND (sqlc.narg('published_before')::timestamptz IS NULL OR feed.listed_at <= sqlc.narg('published_before')::timestamptz)
ORDER BY
    CASE WHEN sqlc.arg('sort')::text = 'relevance' THEN feed.search_rank END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'published_at' THEN feed.listed_at END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-published_at' THEN feed.listed_at END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'views' THEN feed.views END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-views' THEN feed.views END DESC,
    feed.created_at DESC, feed.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountSearchPublicVideosScan :one
-- The corpus-scan form of CountSearchPublicVideos (videos_search.sql): the same rows in
-- the same order for every input — TestLocalSearchMatchesTheScanStatements
-- asserts it — reading every public video and filtering. It is the cheaper
-- of the two only when the query yields no trigram (no run of three letters
-- or digits), where the index-driven form has to walk the whole GIN index;
-- video.SearchPublic routes on exactly that, so this is a cost choice, never
-- a behaviour one. Keep the two in step.
--
-- How many rows SearchPublicVideos would return for the same query, filters
-- and viewer, ignoring pagination. The match predicates are repeated
-- verbatim; only the relevance ORDER BY is dropped, which cannot change a
-- count. It stops at stop_after rows (NULL counts them all); see video.Total.
SELECT count(*)::bigint FROM (
SELECT 1
FROM (
    SELECT v.id,
           false AS remote,
           v.channel_id,
           v.title, v.description, v.privacy, v.state,
           COALESCE(v.peertube_published_at, v.created_at) AS created_at, v.updated_at,
           COALESCE(vc.views, 0)::bigint AS views,
           EXISTS (
               SELECT 1 FROM video_files f
               WHERE f.video_id = v.id AND f.kind = 'thumbnail'
           ) AS has_thumbnail,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           au.display_name AS author_display_name,
           vm.duration_seconds,
           ''::text AS domain,
           ''::text AS watch_url,
           NULL::text AS stream_url,
           v.is_sensitive, v.sensitive_flags,
           v.sensitive_reason,
           similarity(v.title, sqlc.arg('query')) AS search_rank
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE v.privacy = 'public' AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
      )
      -- §13: owners the viewer has BLOCKED are hidden too (per-viewer, like mutes).
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
      )
      AND (v.title ILIKE '%' || sqlc.arg('query') || '%'
           OR EXISTS (
               SELECT 1 FROM video_tags t
               WHERE t.video_id = v.id AND t.tag ILIKE '%' || sqlc.arg('query') || '%'
           ))
      -- Optional facet filters (NULL = off), mirroring the feed: an exact
      -- free-form tag and the category/language/license taxonomy ids.
      AND (sqlc.narg('tag')::text IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t WHERE t.video_id = v.id AND t.tag = sqlc.narg('tag')
      ))
      AND (sqlc.narg('category')::text IS NULL OR v.category = sqlc.narg('category'))
      AND (sqlc.narg('language')::text IS NULL OR v.language = sqlc.narg('language'))
      AND (sqlc.narg('license')::text IS NULL OR v.license = sqlc.narg('license'))
      -- Tag SETS (NULL = off). one_of is a disjunction; all_of demands every
      -- listed tag, counted DISTINCT so a caller repeating a tag cannot make the
      -- comparison unsatisfiable. Both arrive lowercased, like ?tag.
      AND (sqlc.narg('tags_one_of')::text[] IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_one_of')::text[])
      ))
      AND (sqlc.narg('tags_all_of')::text[] IS NULL OR (
          SELECT count(DISTINCT t.tag) FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_all_of')::text[])
      ) = (
          -- The DISTINCT count of the REQUESTED tags, not cardinality(): a
          -- caller sending ?tags_all_of=go,go would otherwise be asking for two
          -- matches of one tag, which the left side (also DISTINCT) can never
          -- reach, and the filter would silently match nothing.
          SELECT count(DISTINCT want) FROM unnest(sqlc.narg('tags_all_of')::text[]) AS want
      ))
      -- Unlisted owners (§16) are excluded from discovery; direct URLs still serve.
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      -- Sensitive-content policy "hide" (instance-platform-info): flagged videos
      -- drop out of PUBLIC discovery only (owner/admin/direct reads unfiltered).
      -- A flagless row's answer is hide_sensitive itself (the function's first
      -- branch); asking the function per row was most of this statement's time.
      AND NOT (v.is_sensitive AND CASE WHEN cardinality(v.sensitive_flags) = 0
                                       THEN sqlc.arg('hide_sensitive')::bool
                                       ELSE vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid) END)
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at, rv.updated_at,
           0::bigint AS views,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username AS channel_display_name,
           ''::text AS author_display_name,
           rv.duration_seconds,
           ra.domain,
           rv.watch_url,
           rv.stream_url,
           rv.is_sensitive, rv.sensitive_flags,
           ''::text AS sensitive_reason,
           similarity(rv.title, sqlc.arg('query')) AS search_rank
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    -- Remote videos carry no local taxonomy/tags, so any active facet filter
    -- excludes them (matching the main feed's behavior). The tag SETS are part
    -- of that rule for the same reason; duration and the publish window are not,
    -- because a remote row does carry both and is filtered on them below.
    WHERE sqlc.narg('tag')::text IS NULL
      AND sqlc.narg('category')::text IS NULL
      AND sqlc.narg('language')::text IS NULL
      AND sqlc.narg('license')::text IS NULL
      AND sqlc.narg('tags_one_of')::text[] IS NULL
      AND sqlc.narg('tags_all_of')::text[] IS NULL
      AND rv.title ILIKE '%' || sqlc.arg('query') || '%'
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      -- The origin's sensitive flag under the same policy as v.is_sensitive (T05).
      AND NOT (rv.is_sensitive AND vidra_sensitive_hidden(rv.is_sensitive, rv.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = sqlc.narg('viewer_id') AND mi.domain = ra.domain
      )
      -- The per-remote-ACCOUNT block (A29-F7, migration 0138). Before it, the
      -- only control a viewer had against one remote person was blocking their
      -- whole instance — one troll costing them every creator on that server.
      -- One-directional like every other viewer control: it hides them from the
      -- blocker, not the blocker from them.
      --
      -- Read through remote_actor_block_reach (0142), which is where "blocked
      -- for this reader" is defined ONCE: it expands a block of an ACCOUNT along
      -- attributedTo to every channel actor that account owns — the rehearsal's
      -- finding that a block of @name@domain hid nothing because the videos are
      -- attributed to the Group — and unions in the admin's instance-wide
      -- per-actor blocks as rows with a NULL blocker_id, which is why the
      -- predicate reads "mine OR everyone's". A NULL viewer (anonymous) keeps
      -- only the admin half, which is exactly the difference between the scopes.
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = sqlc.narg('viewer_id') OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
) AS feed
WHERE (sqlc.narg('duration_min')::int IS NULL OR feed.duration_seconds >= sqlc.narg('duration_min')::int)
  AND (sqlc.narg('duration_max')::int IS NULL OR feed.duration_seconds <= sqlc.narg('duration_max')::int)
  AND (sqlc.narg('published_after')::timestamptz IS NULL OR feed.created_at >= sqlc.narg('published_after')::timestamptz)
  AND (sqlc.narg('published_before')::timestamptz IS NULL OR feed.created_at <= sqlc.narg('published_before')::timestamptz)
LIMIT sqlc.narg('stop_after')::bigint
) AS counted;

-- name: ListPublicVideosByIDs :many
-- Hydrate a set of ranked video ids to discovery cards under the FULL canonical
-- predicate (search-service W4): public+published, not blocked, owner not
-- unlisted, per-viewer mutes/blocks, and the server-side hide_sensitive policy.
-- vidra-search returns ranked ids only (visibility-safe: the index stores static
-- eligibility, never per-viewer state); core hydrates + filters here and the Go
-- layer re-applies the search order. Rows come back in arbitrary order.
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       COALESCE((SELECT array_agg(t.tag ORDER BY t.tag)
                 FROM video_tags t WHERE t.video_id = v.id), '{}')::text[] AS tags,
       v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE v.id = ANY (sqlc.arg('ids')::uuid[])
  AND v.privacy = 'public' AND v.state = 'published'
  AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
  AND NOT EXISTS (
      SELECT 1 FROM muted_accounts m
      WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
  )
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
  )
  AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
  AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid));

-- name: ListRelatedVideosFallback :many
-- Server-side "related videos" fallback (search-service W4) when vidra-search is
-- unavailable or empty: same-channel + same-category candidates, excluding the
-- source video, under the full canonical predicate (public+published, not
-- blocked, owner not unlisted, per-viewer mutes/blocks, hide_sensitive). Ordered
-- same-channel first, then by all-time views, then newest — the server-side
-- version of the frontend's current related heuristic.
-- Shape: same_channel is the leading sort key, so the answer is the top N of
-- the channel followed, only when the channel has fewer than N, by the top of
-- the category outside it. Those two sets are computed apart and the category
-- one gets LIMIT 0 when the channel fills the rail, instead of ranking every
-- public video of both. The final join goes through ANY(ARRAY(...)) so the
-- planner sees a handful of rows and probes card data per row.
-- cat_candidates is declared first only to keep the parameter order.
-- TestChannelAndRelatedListsMatchTheReferenceStatements holds the result to
-- the previous form.
WITH cat_candidates AS NOT MATERIALIZED (
    SELECT v.id, COALESCE(vc.views, 0)::bigint AS views, v.created_at
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    WHERE v.channel_id <> sqlc.arg('channel_id')
      AND v.privacy = 'public' AND v.state = 'published'
      AND v.id <> sqlc.arg('exclude_id')
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND NOT EXISTS (
          SELECT 1 FROM muted_accounts m
          WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
      )
      AND NOT EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
      )
      AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
      AND sqlc.narg('category')::text IS NOT NULL AND v.category = sqlc.narg('category')
), ch AS MATERIALIZED (
    SELECT v.id
    FROM videos v
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    WHERE v.channel_id = sqlc.arg('channel_id')
      AND v.privacy = 'public' AND v.state = 'published'
      AND v.id <> sqlc.arg('exclude_id')
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      AND EXISTS (
          SELECT 1 FROM channels c
          WHERE c.id = sqlc.arg('channel_id')
            AND NOT EXISTS (
                SELECT 1 FROM muted_accounts m
                WHERE m.muter_id = sqlc.narg('viewer_id') AND m.muted_id = c.owner_id
            )
            AND NOT EXISTS (
                SELECT 1 FROM user_blocks ub
                WHERE ub.blocker_id = sqlc.narg('viewer_id') AND ub.blocked_id = c.owner_id
            )
            AND NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.owner_id AND (u.unlisted OR NOT u.is_active))
      )
      AND NOT (v.is_sensitive AND vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
    ORDER BY COALESCE(vc.views, 0) DESC, v.created_at DESC, v.id DESC
    LIMIT sqlc.arg('result_limit')
), cat AS MATERIALIZED (
    SELECT cc.id
    FROM cat_candidates cc
    ORDER BY cc.views DESC, cc.created_at DESC, cc.id DESC
    LIMIT GREATEST(sqlc.arg('result_limit') - (SELECT count(*) FROM ch), 0)
)
SELECT v.id, v.channel_id, v.title, v.description, v.privacy, v.state,
       v.created_at, v.updated_at,
       COALESCE(vc.views, 0)::bigint AS views,
       EXISTS (
           SELECT 1 FROM video_files f
           WHERE f.video_id = v.id AND f.kind = 'thumbnail'
       ) AS has_thumbnail,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       au.display_name AS author_display_name,
       vm.duration_seconds, v.is_sensitive, v.sensitive_flags, v.sensitive_reason, COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at, v.short_code,
       (v.channel_id = sqlc.arg('channel_id'))::bool AS same_channel
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users au ON au.id = c.owner_id
LEFT JOIN video_view_counts vc ON vc.video_id = v.id
LEFT JOIN video_metadata vm ON vm.video_id = v.id
WHERE v.id = ANY (ARRAY(SELECT ch.id FROM ch UNION ALL SELECT cat.id FROM cat))
ORDER BY same_channel DESC, views DESC, v.created_at DESC, v.id DESC;

-- name: UpdateVideo :one
UPDATE videos
SET title       = COALESCE(sqlc.narg('title'), title),
    description = COALESCE(sqlc.narg('description'), description),
    privacy     = COALESCE(sqlc.narg('privacy'), privacy),
    category    = COALESCE(sqlc.narg('category'), category),
    language    = COALESCE(sqlc.narg('language'), language),
    license     = COALESCE(sqlc.narg('license'), license),
    publish_at  = COALESCE(sqlc.narg('publish_at'), publish_at),
    is_sensitive = COALESCE(sqlc.narg('is_sensitive'), is_sensitive),
    sensitive_reason = COALESCE(sqlc.narg('sensitive_reason'), sensitive_reason),
    sensitive_flags = COALESCE(sqlc.narg('sensitive_flags')::text[], sensitive_flags),
    comments_policy  = COALESCE(sqlc.narg('comments_policy'), comments_policy),
    download_enabled = COALESCE(sqlc.narg('download_enabled'), download_enabled),
    publish_after_transcode = COALESCE(sqlc.narg('publish_after_transcode'), publish_after_transcode),
    originally_published_at = COALESCE(sqlc.narg('originally_published_at'), originally_published_at),
    -- support (0159): NULL leaves it; '' clears it to NULL (the column's "unset").
    support     = CASE WHEN sqlc.narg('support')::text IS NULL THEN support ELSE NULLIF(sqlc.narg('support')::text, '') END,
    -- Move to another channel (T20). channel_id is the only ownership column a
    -- video has (owner is derived through channels), so this one assignment IS
    -- the move; authorization on both channels is the HTTP layer's job.
    channel_id  = COALESCE(sqlc.narg('channel_id'), channel_id),
    updated_at  = now()
WHERE videos.id = sqlc.arg('id')
  -- Check the authorized source on the row being written. A move queued
  -- behind a transfer or another move must not overwrite its new channel.
  AND (sqlc.narg('channel_id')::uuid IS NULL OR (
      videos.channel_id = sqlc.arg('from_channel_id')
      AND EXISTS (
          SELECT 1 FROM channels src JOIN channels dst ON dst.owner_id = src.owner_id
          WHERE src.id = videos.channel_id AND dst.id = sqlc.narg('channel_id')
      )
  ))
RETURNING id, channel_id, title, description, privacy, state, created_at, updated_at, category, language, license, publish_at, embed_privacy, embed_allowed_domains, is_sensitive, comments_policy, download_enabled, publish_after_transcode, pinned_comment_id, sensitive_reason, originally_published_at, short_code, peertube_uuid, transcode_generation, support, sensitive_flags, peertube_published_at;

-- name: SetVideoState :one
UPDATE videos
SET state      = sqlc.arg('state'),
    updated_at = now()
WHERE id = sqlc.arg('id')
RETURNING id, channel_id, title, description, privacy, state, created_at, updated_at, category, language, license, publish_at, embed_privacy, embed_allowed_domains, is_sensitive, comments_policy, download_enabled, publish_after_transcode, pinned_comment_id, sensitive_reason, originally_published_at, short_code, peertube_uuid, transcode_generation, support, sensitive_flags, peertube_published_at;

-- name: SetVideoPinnedComment :exec
-- Set (or clear, when NULL) a video's pinned comment (YouTube-style creator pin,
-- 0099). The single column holds at most one pin, so setting it atomically
-- replaces any prior pin. Local metadata only: it deliberately does NOT bump
-- updated_at (which the transcoding-hold sweeper reads as the hold-start time)
-- and never federates. Authorized in the HTTP layer (video owner/editor/staff).
UPDATE videos
SET pinned_comment_id = sqlc.narg('pinned_comment_id')
WHERE id = sqlc.arg('video_id');

-- name: PublishTranscodingVideo :execrows
-- The publish-after-transcode release CAS (0098): flips a HELD video to
-- published only while it is still in the 'transcoding' state, so concurrent
-- release triggers (completion hook, terminal-failure hook, stuck sweeper)
-- transition it exactly once — the caller fires the publish hooks only when the
-- returned row count says this call won the transition.
UPDATE videos
SET state      = 'published',
    updated_at = now()
WHERE id = $1 AND state = 'transcoding';

-- name: ListDueScheduledVideos :many
-- Videos whose scheduled publish time has arrived, joined with their stored
-- original (a scheduled video always has one — it went through processing).
-- The sweeper feeds each row through the same publish transition Process uses.
SELECT v.id, f.storage_key
FROM videos v
JOIN video_files f ON f.video_id = v.id AND f.kind = 'original'
WHERE v.state = 'scheduled' AND v.publish_at <= now()
  -- A suspended owner's schedule waits; it goes out once the suspension ends.
  AND NOT EXISTS (SELECT 1 FROM channels c
                  JOIN account_sanctions x ON x.user_id = c.owner_id
                  WHERE c.id = v.channel_id AND x.kind = 'suspension'
                    AND x.lifted_at IS NULL AND x.ends_at > now())
ORDER BY v.publish_at, v.id
LIMIT $1;

-- name: ListStuckTranscodingVideos :many
-- Videos stuck in the publish-after-transcode hold past the safety timeout (a
-- crashed worker or a lost job): the release sweeper publishes them anyway (the
-- retained original is playable — hiding a video forever is worse). updated_at is
-- the hold-start moment. Oldest hold first.
SELECT v.id
FROM videos v
WHERE v.state = 'transcoding' AND v.updated_at < sqlc.arg('cutoff')
ORDER BY v.updated_at, v.id
LIMIT sqlc.arg('result_limit');

-- name: UploadRequiresQuarantine :one
-- Whether a finished upload of this video must park in 'quarantined' instead of
-- publishing (product-decisions.md §11): true when the owning account is a
-- non-privileged user (role 'user') without the admin-granted bypass. Only
-- consulted when the QUARANTINE_NEW_UPLOADS instance setting is on.
SELECT (u.role = 'user' AND NOT u.bypass_quarantine)::bool AS requires_quarantine
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users u ON u.id = c.owner_id
WHERE v.id = $1;

-- name: ListQuarantinedVideos :many
-- The moderation quarantine queue: quarantined videos newest first, with the
-- owning channel + account so a moderator can judge and follow up.
SELECT v.id, v.title, v.privacy, v.state, v.created_at,
       c.handle AS channel_handle, c.display_name AS channel_display_name,
       u.username AS owner_username
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users u ON u.id = c.owner_id
WHERE v.state = 'quarantined'
ORDER BY v.created_at DESC, v.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountQuarantinedVideos :one
-- How many rows ListQuarantinedVideos would return, ignoring pagination. The
-- channels/users JOINs are part of the predicate and the state filter must stay
-- identical.
SELECT count(*)::bigint
FROM videos v
JOIN channels c ON c.id = v.channel_id
JOIN users u ON u.id = c.owner_id
WHERE v.state = 'quarantined';

-- name: DeleteVideo :exec
DELETE FROM videos WHERE id = $1;

-- name: ListAdminVideos :many
-- The moderation inventory includes both locally hosted videos and federated
-- metadata rows. Local file facts are derived from the authoritative media
-- tables; remote rows never pretend to own files.
--
-- Sorting: sqlc cannot parameterise ORDER BY, so each supported ordering gets a
-- CASE branch over the bound `sort` argument — a branch that does not match
-- evaluates to NULL for every row and is therefore a no-op. `id` is the final
-- tiebreaker on every branch so a page boundary can never duplicate or drop a
-- row. The default '-created_at' reproduces the previous fixed
-- `created_at DESC, id DESC` exactly. 'published_at' is accepted as an alias of
-- 'created_at': videos carry no separate published_at column, and the remote arm
-- already projects COALESCE(published_at, fetched_at) INTO created_at, so they
-- are the same column by construction.
--
-- Filtering: every predicate is optional (NULL/'all' = off). states/privacies
-- are arrays so the admin UI can check several boxes at once. The file-type
-- filters are tri-state on purpose — absent means "all", not "false", or
-- "videos with no HLS" would be unexpressible.
SELECT inventory.*
FROM (
    SELECT v.id, v.title, v.privacy, v.state,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           COALESCE(vc.views, 0)::bigint AS views,
           v.created_at,
           vm.duration_seconds,
           true AS is_local,
           ''::text AS origin_domain,
           ''::text AS watch_url,
           v.is_sensitive, v.sensitive_flags,
           EXISTS (SELECT 1 FROM import_jobs ij WHERE ij.video_id = v.id) AS external_link,
           EXISTS (SELECT 1 FROM video_files f WHERE f.video_id = v.id AND f.kind = 'thumbnail') AS has_thumbnail,
           EXISTS (SELECT 1 FROM video_files f WHERE f.video_id = v.id AND f.kind = 'original') AS has_original,
           (SELECT count(*)::int FROM video_renditions r WHERE r.video_id = v.id) AS hls_count,
           (SELECT count(*)::int FROM video_files f WHERE f.video_id = v.id AND f.kind IN ('rendition', 'webm')) AS web_video_count,
           (
               COALESCE((SELECT sum(f.size_bytes) FROM video_files f WHERE f.video_id = v.id), 0) +
               COALESCE((SELECT sum(r.size_bytes) FROM video_renditions r WHERE r.video_id = v.id), 0)
           )::bigint AS size_bytes,
           EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id) AS blocked,
           -- The moderator's rejection note (0130) — the staff read-back of the
           -- prose the reject dialog collects. '' when the video was never
           -- rejected; the remote arm below is always '' (a federated row
           -- cannot be quarantined here).
           COALESCE((SELECT rj.note FROM video_rejections rj WHERE rj.video_id = v.id), '')::text AS moderation_note,
           (SELECT count(*) FROM video_ratings vr
             WHERE vr.video_id = v.id AND vr.rating = 'like')::bigint AS like_count,
           (SELECT count(*) FROM comments cm
             WHERE cm.video_id = v.id AND cm.deleted_at IS NULL)::bigint AS comment_count
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id

    UNION ALL

    SELECT rv.id, rv.title, 'public'::text AS privacy, 'published'::text AS state,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username::text AS channel_display_name,
           0::bigint AS views,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at,
           rv.duration_seconds,
           false AS is_local,
           ra.domain AS origin_domain,
           rv.watch_url,
           rv.is_sensitive, rv.sensitive_flags,
           false AS external_link,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           false AS has_original,
           0::int AS hls_count,
           0::int AS web_video_count,
           0::bigint AS size_bytes,
           EXISTS (SELECT 1 FROM remote_video_blocks b WHERE b.remote_video_id = rv.id) AS blocked,
           ''::text AS moderation_note,
           0::bigint AS like_count,
           0::bigint AS comment_count
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
) inventory
WHERE (sqlc.narg('query')::text IS NULL OR inventory.title ILIKE '%' || sqlc.narg('query') || '%')
  AND (sqlc.narg('states')::text[] IS NULL OR inventory.state = ANY(sqlc.narg('states')::text[]))
  AND (sqlc.narg('privacies')::text[] IS NULL OR inventory.privacy = ANY(sqlc.narg('privacies')::text[]))
  AND (sqlc.arg('scope')::text = 'all'
       OR (sqlc.arg('scope')::text = 'local' AND inventory.is_local)
       OR (sqlc.arg('scope')::text = 'remote' AND NOT inventory.is_local))
  AND (sqlc.narg('channel')::text IS NULL OR inventory.channel_handle = sqlc.narg('channel')::text)
  AND (sqlc.narg('published_after')::timestamptz IS NULL OR inventory.created_at >= sqlc.narg('published_after')::timestamptz)
  AND (sqlc.narg('published_before')::timestamptz IS NULL OR inventory.created_at <= sqlc.narg('published_before')::timestamptz)
  AND (sqlc.narg('has_original')::boolean IS NULL OR inventory.has_original = sqlc.narg('has_original')::boolean)
  AND (sqlc.narg('has_hls')::boolean IS NULL OR (inventory.hls_count > 0) = sqlc.narg('has_hls')::boolean)
  AND (sqlc.narg('has_web_files')::boolean IS NULL OR (inventory.web_video_count > 0) = sqlc.narg('has_web_files')::boolean)
ORDER BY
    CASE WHEN sqlc.arg('sort')::text IN ('created_at', 'published_at') THEN inventory.created_at END ASC,
    CASE WHEN sqlc.arg('sort')::text IN ('-created_at', '-published_at') THEN inventory.created_at END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'views' THEN inventory.views END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-views' THEN inventory.views END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'duration' THEN inventory.duration_seconds END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-duration' THEN inventory.duration_seconds END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'title' THEN inventory.title END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-title' THEN inventory.title END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'state' THEN inventory.state END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-state' THEN inventory.state END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'likes' THEN inventory.like_count END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-likes' THEN inventory.like_count END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'comments' THEN inventory.comment_count END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-comments' THEN inventory.comment_count END DESC,
    CASE WHEN sqlc.arg('sort')::text = 'size_bytes' THEN inventory.size_bytes END ASC,
    CASE WHEN sqlc.arg('sort')::text = '-size_bytes' THEN inventory.size_bytes END DESC,
    inventory.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountAdminVideos :one
-- How many rows ListAdminVideos would return for the same filters, ignoring
-- pagination. The inner UNION and the whole WHERE are repeated verbatim: this
-- is the number the admin "All videos" header shows, and it reported
-- len(page) — permanently "100" — before this query existed. The ORDER BY is
-- dropped; ordering cannot change a count.
SELECT count(*)::bigint
FROM (
    SELECT v.id, v.title, v.privacy, v.state,
           c.handle AS channel_handle, c.display_name AS channel_display_name,
           COALESCE(vc.views, 0)::bigint AS views,
           v.created_at,
           vm.duration_seconds,
           true AS is_local,
           ''::text AS origin_domain,
           ''::text AS watch_url,
           v.is_sensitive, v.sensitive_flags,
           EXISTS (SELECT 1 FROM import_jobs ij WHERE ij.video_id = v.id) AS external_link,
           EXISTS (SELECT 1 FROM video_files f WHERE f.video_id = v.id AND f.kind = 'thumbnail') AS has_thumbnail,
           EXISTS (SELECT 1 FROM video_files f WHERE f.video_id = v.id AND f.kind = 'original') AS has_original,
           (SELECT count(*)::int FROM video_renditions r WHERE r.video_id = v.id) AS hls_count,
           (SELECT count(*)::int FROM video_files f WHERE f.video_id = v.id AND f.kind IN ('rendition', 'webm')) AS web_video_count,
           (
               COALESCE((SELECT sum(f.size_bytes) FROM video_files f WHERE f.video_id = v.id), 0) +
               COALESCE((SELECT sum(r.size_bytes) FROM video_renditions r WHERE r.video_id = v.id), 0)
           )::bigint AS size_bytes,
           EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id) AS blocked,
           (SELECT count(*) FROM video_ratings vr
             WHERE vr.video_id = v.id AND vr.rating = 'like')::bigint AS like_count,
           (SELECT count(*) FROM comments cm
             WHERE cm.video_id = v.id AND cm.deleted_at IS NULL)::bigint AS comment_count
    FROM videos v
    JOIN channels c ON c.id = v.channel_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id

    UNION ALL

    SELECT rv.id, rv.title, 'public'::text AS privacy, 'published'::text AS state,
           (ra.preferred_username || '@' || ra.domain)::text AS channel_handle,
           ra.preferred_username::text AS channel_display_name,
           0::bigint AS views,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at,
           rv.duration_seconds,
           false AS is_local,
           ra.domain AS origin_domain,
           rv.watch_url,
           rv.is_sensitive, rv.sensitive_flags,
           false AS external_link,
           (rv.thumbnail_key IS NOT NULL) AS has_thumbnail,
           false AS has_original,
           0::int AS hls_count,
           0::int AS web_video_count,
           0::bigint AS size_bytes,
           EXISTS (SELECT 1 FROM remote_video_blocks b WHERE b.remote_video_id = rv.id) AS blocked,
           0::bigint AS like_count,
           0::bigint AS comment_count
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
) inventory
WHERE (sqlc.narg('query')::text IS NULL OR inventory.title ILIKE '%' || sqlc.narg('query') || '%')
  AND (sqlc.narg('states')::text[] IS NULL OR inventory.state = ANY(sqlc.narg('states')::text[]))
  AND (sqlc.narg('privacies')::text[] IS NULL OR inventory.privacy = ANY(sqlc.narg('privacies')::text[]))
  AND (sqlc.arg('scope')::text = 'all'
       OR (sqlc.arg('scope')::text = 'local' AND inventory.is_local)
       OR (sqlc.arg('scope')::text = 'remote' AND NOT inventory.is_local))
  AND (sqlc.narg('channel')::text IS NULL OR inventory.channel_handle = sqlc.narg('channel')::text)
  AND (sqlc.narg('published_after')::timestamptz IS NULL OR inventory.created_at >= sqlc.narg('published_after')::timestamptz)
  AND (sqlc.narg('published_before')::timestamptz IS NULL OR inventory.created_at <= sqlc.narg('published_before')::timestamptz)
  AND (sqlc.narg('has_original')::boolean IS NULL OR inventory.has_original = sqlc.narg('has_original')::boolean)
  AND (sqlc.narg('has_hls')::boolean IS NULL OR (inventory.hls_count > 0) = sqlc.narg('has_hls')::boolean)
  AND (sqlc.narg('has_web_files')::boolean IS NULL OR (inventory.web_video_count > 0) = sqlc.narg('has_web_files')::boolean);

-- name: GetVideoIDByShortCode :one
-- Resolve the public short code to a video id. Returns the id ONLY: the caller
-- funnels it through the same visibility check and detail assembly the
-- by-uuid endpoint uses, so private/unlisted/locked semantics cannot drift
-- between the two ways of naming one video.
SELECT id FROM videos WHERE short_code = $1;

-- name: GetVideoIDByLegacyUUID :one
-- Resolve a UUID that appeared in an OLD public URL to the video it now names.
-- Two namespaces reach this query and both are UUIDs, so one lookup serves both:
--   /videos/watch/{uuid} minted by this instance before /videos/{uuid}  -> videos.id
--   /w/{shortUUID} and /videos/watch/{uuid} from an IMPORTED PeerTube   -> peertube_uuid
-- ORDER BY prefers our own namespace, so the answer stays deterministic in the
-- (astronomically unlikely) event one instance's video id equals another's
-- imported source UUID.
SELECT id FROM videos
WHERE id = $1 OR peertube_uuid = $1
ORDER BY (id = $1) DESC
LIMIT 1;

-- name: ListDownloadEnabledVideoIDs :many
-- Which of the given videos have their per-video download flag on. One batched
-- lookup for the podcast feed, so a render does not point-read every video
-- (ListPublicVideosByChannel rows do not carry download_enabled).
SELECT id FROM videos WHERE id = ANY(sqlc.arg('ids')::uuid[]) AND download_enabled;
