-- 0211: trigram indexes for the LOCAL video search (SearchPublicVideos /
-- CountSearchPublicVideos: the path GET /api/v1/videos/search takes whenever
-- vidra-search is absent, unhealthy or cannot rank the request, and the
-- per-viewer total it serves on every path). pg_trgm is enabled in 0001.
--
-- The search matches `title ILIKE %q%` OR a tag `ILIKE %q%`, and UNIONs in
-- remote_videos by `title ILIKE %q%`. 0007 indexed videos.title, and it was
-- never used: as 0118 found for channels/users, an index on one side of an OR
-- buys nothing, because the other side can only be answered by reading every
-- row. Measured on 200k videos / 282k tags, each search read all 182k public
-- videos twice (rows, then count): ~0.43 s + ~0.27 s whatever the term.
--
--   * video_tags_tag_trgm_idx — the tag half of the match. With it (and the
--     statements rewritten to drive from the two indexes instead of the OR) a
--     search costs in proportion to what it matches: ~1 ms for a rare term.
--   * remote_videos_title_trgm_idx — the remote arm, which had no index at
--     all and was a sequential scan of every ingested remote video.
--
-- fastupdate = off: with the default, inserts land in the index's pending
-- list and every search scans that list linearly until autovacuum folds it in
-- (up to gin_pending_list_limit, 4 MB). Measured on this index: 103 pending
-- pages made a no-match lookup 1.8-2.0 ms; cleaned, 0.02-0.03 ms. Tags and
-- remote titles are written a handful of rows at a time, so paying the index
-- insert at write time is cheap and keeps the read latency flat.
--
-- Plain CREATE INDEX like every index migration here: it takes a SHARE lock,
-- so writes to video_tags / remote_videos wait for the build (0.5 s for 282k
-- tags on the reference corpus).
CREATE INDEX video_tags_tag_trgm_idx
    ON video_tags USING gin (tag gin_trgm_ops) WITH (fastupdate = off);

CREATE INDEX remote_videos_title_trgm_idx
    ON remote_videos USING gin (title gin_trgm_ops) WITH (fastupdate = off);
