-- 0213: the most-viewed order, precomputed the way 0212 precomputes trending.
--
-- "popular" is views DESC, created_at DESC, id DESC. The views live in
-- video_view_counts and the tiebreak in videos, so no single index holds the
-- order, and ranking it live reads every listed video on every request:
-- measured 0.13 s on 200k videos and 0.84 s on 2M, for one page.
--
-- Same contract as trending_videos: the first video.FeedSnapshotSize ids,
-- rewritten every few minutes by the same leader-gated worker, EMPTY while the
-- instance has no more videos than that, order only (visibility is checked on
-- every read), and derived, so losing it costs one refresh interval.
CREATE TABLE popular_videos (
    position integer PRIMARY KEY,
    video_id uuid NOT NULL REFERENCES videos (id) ON DELETE CASCADE
);

-- For the cascade. Not unique, for the reason given in 0212.
CREATE INDEX popular_videos_video_id_idx ON popular_videos (video_id);
