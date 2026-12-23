-- 0212: the trending order, precomputed for instances too large to rank live.
--
-- Trending is views / (age in hours + 2)^1.5. It depends on now(), so no index
-- can hold it, and ranking it live reads and scores every listed video on every
-- request: measured 0.25 s on 200k videos and 1.7 s on 2M, for one page.
--
-- This table holds the first video.TrendingSnapshotSize ids in that order. A
-- leader-gated worker rewrites it every few minutes (RefreshTrendingSnapshot),
-- and the trending feed reads its page from here. It stays EMPTY while the
-- instance has no more videos than that, and the feed then ranks live as before.
--
-- Only the order is stored. Who may see a video (blocks, privacy, mutes, the
-- sensitive policy) is checked on every read, so a takedown never waits for a
-- refresh. It is derived data: losing it costs one refresh interval.
CREATE TABLE trending_videos (
    position integer PRIMARY KEY,
    video_id uuid NOT NULL REFERENCES videos (id) ON DELETE CASCADE
);

-- For the cascade. Not unique: a refresh moves ids between positions row by
-- row, so the same id can sit at two positions within the statement.
CREATE INDEX trending_videos_video_id_idx ON trending_videos (video_id);
