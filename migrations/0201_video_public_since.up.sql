-- 0201: the hold-back clock for verified IPFS playback.
--
-- A video is offered to the enroller only after it has been public and
-- published for K days with no open report (owner ruling 2026-12-05, "Hold-back,
-- no opt-out"). The clock was ruled "Since public, existing count now": it
-- starts when the video becomes public AND published, going private (or leaving
-- 'published') and back restarts it, and videos already public when this
-- migration runs are treated as having waited.
--
-- A side table, not a videos column: every videos query that lists the
-- table's columns would otherwise stop matching the shared model. A row exists
-- exactly while the video is public and published, and is written only by the
-- trigger below, which fires for every writer, including a pre-0201 binary
-- after an app-only rollback.
CREATE TABLE video_public_since (
    video_id     uuid PRIMARY KEY REFERENCES videos (id) ON DELETE CASCADE,
    public_since timestamptz NOT NULL
);

-- Already public at deploy: "treated as having waited". The epoch is a sentinel
-- older than any hold-back the setting can express (max 365 days); it is not the
-- day the video was published.
INSERT INTO video_public_since (video_id, public_since)
SELECT id, 'epoch'::timestamptz FROM videos WHERE privacy = 'public' AND state = 'published';

COMMENT ON TABLE video_public_since IS
    'When each currently public+published video last became so (trigger-owned). 1970-01-01 marks a video already public when migration 0201 ran.';

CREATE FUNCTION video_public_since_track() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.privacy = 'public' AND NEW.state = 'published' THEN
        IF TG_OP = 'UPDATE' AND OLD.privacy = 'public' AND OLD.state = 'published' THEN
            -- Still public: keep the clock. A missing row (written between the
            -- backfill and this trigger's creation) starts now.
            INSERT INTO video_public_since (video_id, public_since) VALUES (NEW.id, now())
            ON CONFLICT (video_id) DO NOTHING;
        ELSE
            INSERT INTO video_public_since (video_id, public_since) VALUES (NEW.id, now())
            ON CONFLICT (video_id) DO UPDATE SET public_since = EXCLUDED.public_since;
        END IF;
    ELSE
        DELETE FROM video_public_since WHERE video_id = NEW.id; -- migrate-lint:allow trigger body, deletes no data at migration time
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER video_public_since_track
    AFTER INSERT OR UPDATE OF privacy, state ON videos
    FOR EACH ROW EXECUTE FUNCTION video_public_since_track();
