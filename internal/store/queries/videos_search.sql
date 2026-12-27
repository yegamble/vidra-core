-- name: SearchPublicVideos :many
-- Public, published title search with discovery-card data. A local video also
-- matches when one of its (lowercased) tags contains the query substring;
-- ranking stays title-similarity first, so tag-only matches sort later.
-- Ingested remote videos are UNIONed in by title match (remote-content §4),
-- flagged remote with origin domain + watch/stream URLs; blocked instances
-- hide them for everyone and a signed-in viewer's instance mutes hide them too.
--
-- Shape (migration 0211): candidates -> visible -> matched -> ranked -> page,
-- then card data for the page only. The match is driven from the trigram
-- indexes (videos_title_trgm_idx, video_tags_tag_trgm_idx,
-- remote_videos_title_trgm_idx), so the cost follows the number of MATCHES,
-- not the size of the corpus. That only holds when the pattern yields a
-- trigram: for a query with no run of three letters/digits the GIN scan
-- degenerates to the whole index and SearchPublicVideosScan (the previous
-- statement, kept verbatim) is the cheaper one. Both return the same rows in
-- the same order for every input — TestLocalSearchMatchesTheScanStatements asserts it — so which one a
-- request takes is purely a cost decision made in video.SearchPublic.
--
-- The duration and publish-window filters narrow local and remote rows by the
-- same predicate; the tag-set filters are local-only, like the single ?tag.
WITH visible AS (
    -- Local candidates come out of the trigram indexes BEFORE any visibility
    -- work. Two disjoint arms instead of `title ILIKE .. OR EXISTS (tag ILIKE
    -- ..)`: an OR over a correlated subplan can use neither index, which is
    -- why the previous form read every public video on every search. Arm 1 is
    -- every title match; arm 2 is the tag-only matches. NOT (title match)
    -- keeps the arms disjoint, so UNION ALL cannot return a video twice
    -- (title is NOT NULL and the query is a non-NULL bind, so it is never NULL).
    SELECT v.id, v.title, v.created_at,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at
    FROM (
        SELECT tv.id, tv.channel_id, tv.title, tv.privacy, tv.state, tv.created_at,
               tv.peertube_published_at, tv.category, tv.language, tv.license,
               tv.is_sensitive, tv.sensitive_flags
        FROM videos tv
        WHERE tv.title ILIKE '%' || sqlc.arg('query')::text || '%'
        UNION ALL
        SELECT gv.id, gv.channel_id, gv.title, gv.privacy, gv.state, gv.created_at,
               gv.peertube_published_at, gv.category, gv.language, gv.license,
               gv.is_sensitive, gv.sensitive_flags
        FROM videos gv
        WHERE NOT (gv.title ILIKE '%' || sqlc.arg('query')::text || '%')
          AND gv.id IN (
              SELECT tt.video_id FROM video_tags tt
              WHERE tt.tag ILIKE '%' || sqlc.arg('query')::text || '%'
          )
    ) AS v
    WHERE v.privacy = 'public' AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      -- Owner-level visibility as ONE set, built once per statement: the
      -- channels whose owner this viewer muted or blocked (§13), or whose
      -- owner is unlisted (§16). NOT IN over an uncorrelated subquery runs as
      -- a hashed SubPlan, so a candidate costs one hash lookup instead of a
      -- channels probe, a users probe and two anti-join probes, and the plan
      -- no longer hangs on a join order chosen from a row estimate the planner
      -- cannot have for a bound pattern. Same rows as the per-row NOT EXISTS
      -- trio it replaces: videos.channel_id -> channels.id and
      -- channels.owner_id -> users.id are NOT NULL foreign keys, so every
      -- video has exactly one owner row, and hc.id is never NULL, so NOT IN's
      -- NULL trap cannot fire. A NULL viewer contributes no mute/block rows.
      AND v.channel_id NOT IN (
          SELECT hc.id FROM channels hc
          WHERE hc.owner_id IN (
              SELECT m.muted_id FROM muted_accounts m WHERE m.muter_id = sqlc.narg('viewer_id')
              UNION ALL
              SELECT ub.blocked_id FROM user_blocks ub WHERE ub.blocker_id = sqlc.narg('viewer_id')
              UNION ALL
              SELECT u.id FROM users u WHERE (u.unlisted OR NOT u.is_active)
          )
      )
      -- Optional facet filters (NULL = off), mirroring the feed.
      AND (sqlc.narg('tag')::text IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t WHERE t.video_id = v.id AND t.tag = sqlc.narg('tag')
      ))
      AND (sqlc.narg('category')::text IS NULL OR v.category = sqlc.narg('category'))
      AND (sqlc.narg('language')::text IS NULL OR v.language = sqlc.narg('language'))
      AND (sqlc.narg('license')::text IS NULL OR v.license = sqlc.narg('license'))
      -- Tag SETS (NULL = off); all_of compares DISTINCT counts on both sides so
      -- a repeated requested tag cannot make it unsatisfiable.
      AND (sqlc.narg('tags_one_of')::text[] IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_one_of')::text[])
      ))
      AND (sqlc.narg('tags_all_of')::text[] IS NULL OR (
          SELECT count(DISTINCT t.tag) FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_all_of')::text[])
      ) = (
          SELECT count(DISTINCT want) FROM unnest(sqlc.narg('tags_all_of')::text[]) AS want
      ))
      -- Sensitive-content policy "hide"; a flagless row's answer is
      -- hide_sensitive itself, so the function is only asked about flagged rows.
      AND NOT (v.is_sensitive AND CASE WHEN cardinality(v.sensitive_flags) = 0
                                       THEN sqlc.arg('hide_sensitive')::bool
                                       ELSE vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid) END)
), matched AS (
    -- Duration and publish window, the same predicate for both arms. A row
    -- whose duration is unknown fails a bound rather than passing it. The
    -- local duration lives in video_metadata and is read only when a bound is
    -- set: the IS NULL test comes first, so an unfiltered search never probes it.
    SELECT lv.id, false AS remote, lv.title, lv.created_at, lv.listed_at
    FROM visible lv
    WHERE (sqlc.narg('duration_min')::int IS NULL
           OR (SELECT vm.duration_seconds FROM video_metadata vm WHERE vm.video_id = lv.id) >= sqlc.narg('duration_min')::int)
      AND (sqlc.narg('duration_max')::int IS NULL
           OR (SELECT vm.duration_seconds FROM video_metadata vm WHERE vm.video_id = lv.id) <= sqlc.narg('duration_max')::int)
      AND (sqlc.narg('published_after')::timestamptz IS NULL OR lv.listed_at >= sqlc.narg('published_after')::timestamptz)
      AND (sqlc.narg('published_before')::timestamptz IS NULL OR lv.listed_at <= sqlc.narg('published_before')::timestamptz)
    UNION ALL
    SELECT rv.id, true AS remote, rv.title,
           COALESCE(rv.published_at, rv.fetched_at) AS created_at,
           COALESCE(rv.published_at, rv.fetched_at)::timestamptz AS listed_at
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    -- Remote videos carry no local taxonomy/tags, so any active facet filter
    -- excludes them; duration and the publish window do apply to them.
    WHERE sqlc.narg('tag')::text IS NULL
      AND sqlc.narg('category')::text IS NULL
      AND sqlc.narg('language')::text IS NULL
      AND sqlc.narg('license')::text IS NULL
      AND sqlc.narg('tags_one_of')::text[] IS NULL
      AND sqlc.narg('tags_all_of')::text[] IS NULL
      AND rv.title ILIKE '%' || sqlc.arg('query')::text || '%'
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      AND NOT (rv.is_sensitive AND vidra_sensitive_hidden(rv.is_sensitive, rv.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = sqlc.narg('viewer_id') AND mi.domain = ra.domain
      )
      -- Per-remote-ACCOUNT blocks, read through remote_actor_block_reach (0142):
      -- "mine OR everyone's" (a NULL blocker_id is the admin's instance-wide block).
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = sqlc.narg('viewer_id') OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
      AND (sqlc.narg('duration_min')::int IS NULL OR rv.duration_seconds >= sqlc.narg('duration_min')::int)
      AND (sqlc.narg('duration_max')::int IS NULL OR rv.duration_seconds <= sqlc.narg('duration_max')::int)
      AND (sqlc.narg('published_after')::timestamptz IS NULL OR COALESCE(rv.published_at, rv.fetched_at)::timestamptz >= sqlc.narg('published_after')::timestamptz)
      AND (sqlc.narg('published_before')::timestamptz IS NULL OR COALESCE(rv.published_at, rv.fetched_at)::timestamptz <= sqlc.narg('published_before')::timestamptz)
), ranked AS (
    -- One sort key per accepted ordering, as in ListAdminVideos: sqlc cannot
    -- parameterise ORDER BY, so each key is a CASE over the bound sort and the
    -- ones that do not match are NULL for every row, which orders nothing.
    -- 'relevance' reproduces the original search_rank DESC, created_at DESC,
    -- id DESC exactly. A CASE arm that is not taken never runs, so only the
    -- relevance ordering pays for similarity() and only the views orderings
    -- probe video_view_counts for every match; the card's own view count is
    -- read once per RETURNED row below.
    SELECT m.id, m.remote, m.created_at, m.listed_at,
           CASE WHEN sqlc.arg('sort')::text = 'relevance' THEN similarity(m.title, sqlc.arg('query')::text) END AS k_relevance,
           CASE WHEN sqlc.arg('sort')::text = 'published_at' THEN m.listed_at END AS k_published_asc,
           CASE WHEN sqlc.arg('sort')::text = '-published_at' THEN m.listed_at END AS k_published_desc,
           CASE WHEN sqlc.arg('sort')::text = 'views' THEN CASE WHEN m.remote THEN 0 ELSE COALESCE((SELECT vc.views FROM video_view_counts vc WHERE vc.video_id = m.id), 0) END::bigint END AS k_views_asc,
           CASE WHEN sqlc.arg('sort')::text = '-views' THEN CASE WHEN m.remote THEN 0 ELSE COALESCE((SELECT vc.views FROM video_view_counts vc WHERE vc.video_id = m.id), 0) END::bigint END AS k_views_desc
    FROM matched m
), page AS (
    SELECT r.id, r.remote, r.created_at, r.listed_at,
           r.k_relevance, r.k_published_asc, r.k_published_desc, r.k_views_asc, r.k_views_desc
    FROM ranked r
    ORDER BY
        r.k_relevance DESC,
        r.k_published_asc ASC,
        r.k_published_desc DESC,
        r.k_views_asc ASC,
        r.k_views_desc DESC,
        r.created_at DESC, r.id DESC
    LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset')
)
-- Card data for the page's rows only (at most result_limit of them): the
-- thumbnail probe, the view count, the duration and the wide text columns used
-- to be computed for every match and then thrown away by LIMIT.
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
           p.listed_at, v.short_code,
           p.k_relevance, p.k_published_asc, p.k_published_desc, p.k_views_asc, p.k_views_desc
    FROM page p
    JOIN videos v ON v.id = p.id
    JOIN channels c ON c.id = v.channel_id
    JOIN users au ON au.id = c.owner_id
    LEFT JOIN video_view_counts vc ON vc.video_id = v.id
    LEFT JOIN video_metadata vm ON vm.video_id = v.id
    WHERE NOT p.remote
    UNION ALL
    SELECT rv.id,
           true AS remote,
           '00000000-0000-0000-0000-000000000000'::uuid AS channel_id,
           rv.title, rv.description, ''::text AS privacy, ''::text AS state,
           p.created_at, rv.updated_at,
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
           p.listed_at, ''::text AS short_code,
           p.k_relevance, p.k_published_asc, p.k_published_desc, p.k_views_asc, p.k_views_desc
    FROM page p
    JOIN remote_videos rv ON rv.id = p.id
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    WHERE p.remote
) AS feed
ORDER BY
    feed.k_relevance DESC,
    feed.k_published_asc ASC,
    feed.k_published_desc DESC,
    feed.k_views_asc ASC,
    feed.k_views_desc DESC,
    feed.created_at DESC, feed.id DESC;

-- name: CountSearchPublicVideos :one
-- How many rows SearchPublicVideos would return for the same query, filters
-- and viewer, ignoring pagination. The visible/matched CTEs are the ones in
-- SearchPublicVideos, verbatim; only the ordering and the card data are
-- dropped, which cannot change a count.
WITH visible AS (
    -- Local candidates come out of the trigram indexes BEFORE any visibility
    -- work. Two disjoint arms instead of `title ILIKE .. OR EXISTS (tag ILIKE
    -- ..)`: an OR over a correlated subplan can use neither index, which is
    -- why the previous form read every public video on every search. Arm 1 is
    -- every title match; arm 2 is the tag-only matches. NOT (title match)
    -- keeps the arms disjoint, so UNION ALL cannot return a video twice
    -- (title is NOT NULL and the query is a non-NULL bind, so it is never NULL).
    SELECT v.id, v.title, v.created_at,
           COALESCE(v.peertube_published_at, v.created_at)::timestamptz AS listed_at
    FROM (
        SELECT tv.id, tv.channel_id, tv.title, tv.privacy, tv.state, tv.created_at,
               tv.peertube_published_at, tv.category, tv.language, tv.license,
               tv.is_sensitive, tv.sensitive_flags
        FROM videos tv
        WHERE tv.title ILIKE '%' || sqlc.arg('query')::text || '%'
        UNION ALL
        SELECT gv.id, gv.channel_id, gv.title, gv.privacy, gv.state, gv.created_at,
               gv.peertube_published_at, gv.category, gv.language, gv.license,
               gv.is_sensitive, gv.sensitive_flags
        FROM videos gv
        WHERE NOT (gv.title ILIKE '%' || sqlc.arg('query')::text || '%')
          AND gv.id IN (
              SELECT tt.video_id FROM video_tags tt
              WHERE tt.tag ILIKE '%' || sqlc.arg('query')::text || '%'
          )
    ) AS v
    WHERE v.privacy = 'public' AND v.state = 'published'
      AND NOT EXISTS (SELECT 1 FROM video_blocks b WHERE b.video_id = v.id)
      -- Owner-level visibility as ONE set, built once per statement: the
      -- channels whose owner this viewer muted or blocked (§13), or whose
      -- owner is unlisted (§16). NOT IN over an uncorrelated subquery runs as
      -- a hashed SubPlan, so a candidate costs one hash lookup instead of a
      -- channels probe, a users probe and two anti-join probes, and the plan
      -- no longer hangs on a join order chosen from a row estimate the planner
      -- cannot have for a bound pattern. Same rows as the per-row NOT EXISTS
      -- trio it replaces: videos.channel_id -> channels.id and
      -- channels.owner_id -> users.id are NOT NULL foreign keys, so every
      -- video has exactly one owner row, and hc.id is never NULL, so NOT IN's
      -- NULL trap cannot fire. A NULL viewer contributes no mute/block rows.
      AND v.channel_id NOT IN (
          SELECT hc.id FROM channels hc
          WHERE hc.owner_id IN (
              SELECT m.muted_id FROM muted_accounts m WHERE m.muter_id = sqlc.narg('viewer_id')
              UNION ALL
              SELECT ub.blocked_id FROM user_blocks ub WHERE ub.blocker_id = sqlc.narg('viewer_id')
              UNION ALL
              SELECT u.id FROM users u WHERE (u.unlisted OR NOT u.is_active)
          )
      )
      -- Optional facet filters (NULL = off), mirroring the feed.
      AND (sqlc.narg('tag')::text IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t WHERE t.video_id = v.id AND t.tag = sqlc.narg('tag')
      ))
      AND (sqlc.narg('category')::text IS NULL OR v.category = sqlc.narg('category'))
      AND (sqlc.narg('language')::text IS NULL OR v.language = sqlc.narg('language'))
      AND (sqlc.narg('license')::text IS NULL OR v.license = sqlc.narg('license'))
      -- Tag SETS (NULL = off); all_of compares DISTINCT counts on both sides so
      -- a repeated requested tag cannot make it unsatisfiable.
      AND (sqlc.narg('tags_one_of')::text[] IS NULL OR EXISTS (
          SELECT 1 FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_one_of')::text[])
      ))
      AND (sqlc.narg('tags_all_of')::text[] IS NULL OR (
          SELECT count(DISTINCT t.tag) FROM video_tags t
          WHERE t.video_id = v.id AND t.tag = ANY (sqlc.narg('tags_all_of')::text[])
      ) = (
          SELECT count(DISTINCT want) FROM unnest(sqlc.narg('tags_all_of')::text[]) AS want
      ))
      -- Sensitive-content policy "hide"; a flagless row's answer is
      -- hide_sensitive itself, so the function is only asked about flagged rows.
      AND NOT (v.is_sensitive AND CASE WHEN cardinality(v.sensitive_flags) = 0
                                       THEN sqlc.arg('hide_sensitive')::bool
                                       ELSE vidra_sensitive_hidden(v.is_sensitive, v.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid) END)
), matched AS (
    -- Duration and publish window, the same predicate for both arms. A row
    -- whose duration is unknown fails a bound rather than passing it. The
    -- local duration lives in video_metadata and is read only when a bound is
    -- set: the IS NULL test comes first, so an unfiltered search never probes it.
    SELECT 1 AS one
    FROM visible lv
    WHERE (sqlc.narg('duration_min')::int IS NULL
           OR (SELECT vm.duration_seconds FROM video_metadata vm WHERE vm.video_id = lv.id) >= sqlc.narg('duration_min')::int)
      AND (sqlc.narg('duration_max')::int IS NULL
           OR (SELECT vm.duration_seconds FROM video_metadata vm WHERE vm.video_id = lv.id) <= sqlc.narg('duration_max')::int)
      AND (sqlc.narg('published_after')::timestamptz IS NULL OR lv.listed_at >= sqlc.narg('published_after')::timestamptz)
      AND (sqlc.narg('published_before')::timestamptz IS NULL OR lv.listed_at <= sqlc.narg('published_before')::timestamptz)
    UNION ALL
    SELECT 1 AS one
    FROM remote_videos rv
    JOIN remote_actors ra ON ra.actor_url = rv.remote_actor_url
    -- Remote videos carry no local taxonomy/tags, so any active facet filter
    -- excludes them; duration and the publish window do apply to them.
    WHERE sqlc.narg('tag')::text IS NULL
      AND sqlc.narg('category')::text IS NULL
      AND sqlc.narg('language')::text IS NULL
      AND sqlc.narg('license')::text IS NULL
      AND sqlc.narg('tags_one_of')::text[] IS NULL
      AND sqlc.narg('tags_all_of')::text[] IS NULL
      AND rv.title ILIKE '%' || sqlc.arg('query')::text || '%'
      AND NOT EXISTS (SELECT 1 FROM blocked_instances bi WHERE bi.domain = ra.domain)
      AND NOT EXISTS (SELECT 1 FROM remote_video_blocks rb WHERE rb.remote_video_id = rv.id)
      AND NOT (rv.is_sensitive AND vidra_sensitive_hidden(rv.is_sensitive, rv.sensitive_flags, sqlc.arg('hide_sensitive')::bool, sqlc.narg('viewer_id')::uuid))
      AND NOT EXISTS (
          SELECT 1 FROM muted_instances mi
          WHERE mi.muter_id = sqlc.narg('viewer_id') AND mi.domain = ra.domain
      )
      -- Per-remote-ACCOUNT blocks, read through remote_actor_block_reach (0142):
      -- "mine OR everyone's" (a NULL blocker_id is the admin's instance-wide block).
      AND NOT EXISTS (
          SELECT 1 FROM remote_actor_block_reach rab
          WHERE (rab.blocker_id = sqlc.narg('viewer_id') OR rab.blocker_id IS NULL)
            AND rab.actor_url = rv.remote_actor_url
      )
      AND (sqlc.narg('duration_min')::int IS NULL OR rv.duration_seconds >= sqlc.narg('duration_min')::int)
      AND (sqlc.narg('duration_max')::int IS NULL OR rv.duration_seconds <= sqlc.narg('duration_max')::int)
      AND (sqlc.narg('published_after')::timestamptz IS NULL OR COALESCE(rv.published_at, rv.fetched_at)::timestamptz >= sqlc.narg('published_after')::timestamptz)
      AND (sqlc.narg('published_before')::timestamptz IS NULL OR COALESCE(rv.published_at, rv.fetched_at)::timestamptz <= sqlc.narg('published_before')::timestamptz)
), counted AS (
    -- It stops at stop_after rows (NULL counts them all); see video.Total.
    -- A CTE rather than a subquery so sqlc numbers this parameter last, which
    -- keeps the Params struct convertible to CountSearchPublicVideosScan's.
    SELECT 1 FROM matched LIMIT sqlc.narg('stop_after')::bigint
)
SELECT count(*)::bigint FROM counted;
