-- 0211 down: drop the local-search trigram indexes.
DROP INDEX IF EXISTS remote_videos_title_trgm_idx;
DROP INDEX IF EXISTS video_tags_tag_trgm_idx;
