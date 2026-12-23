-- 0210: a channel's published videos in publication order, so the channel page
-- (and the same-channel half of the related rail) can stop after one page
-- instead of reading and sorting the whole channel. INCLUDE carries what the
-- visibility predicates read, so the page scan and the visible count can be
-- answered from the index. videos_channel_id_idx stays: other statements use it.
CREATE INDEX videos_channel_listing_idx
    ON videos (channel_id, COALESCE(peertube_published_at, created_at) DESC, id DESC)
    INCLUDE (privacy, is_sensitive, sensitive_flags, created_at, peertube_published_at)
    WHERE state = 'published';
