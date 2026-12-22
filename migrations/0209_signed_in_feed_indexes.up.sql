-- 0209: indexes for the signed-in feed fast path (viewer-aware statements).
--   * videos_internal_publication_order_idx — 0193's ordering for the
--     privacy='internal' rows a signed-in viewer also sees; the recent feed
--     merges it with videos_publication_order_idx and stops at LIMIT.
--   * videos_sensitive_listed_idx — the listed sensitive rows, so the viewer
--     count can subtract the hidden ones without scanning every listed video.
--   * users_unlisted_idx — the (few) unlisted owners; every feed statement
--     anti-joins them and was paying a full scan of users to find them.
CREATE INDEX videos_internal_publication_order_idx
    ON videos (COALESCE(peertube_published_at, created_at) DESC, id DESC)
    WHERE privacy = 'internal' AND state = 'published';
CREATE INDEX videos_sensitive_listed_idx
    ON videos (id) INCLUDE (sensitive_flags)
    WHERE is_sensitive AND state = 'published' AND privacy IN ('public', 'internal');
CREATE INDEX users_unlisted_idx ON users (id) WHERE unlisted;
