-- 0200: ledger for verified IPFS playback from the instance's own reference node.
--
-- Written only by the enroller (a separate process); read by the origin, which
-- approves each object read, and by the API, which tells a browser which root
-- to play. Nothing reads or writes these tables yet, so this changes no
-- behaviour; a binary from before 0200 never sees them (rollback is a tag flip).
--
-- ipfs_reference_pins: one row per (video, HLS generation). video_id has NO
-- foreign key on purpose: a deleted video's row must survive so the withdrawal
-- sweep can still find and remove its blocks.
--
-- The add parameters are RECORDED, not pinned by a CHECK to today's values:
-- the frozen values live in one place (internal/ipfsreference), and a root
-- added under other parameters must stay storable and be found with
-- `(chunker, cid_version, raw_leaves, wrap_with_directory) IS DISTINCT FROM`
-- the current ones. The only CHECKs are internal consistency.
--
-- States: enrolling -> pinned -> withdrawing -> withdrawn; enrolling -> failed
-- only before a root is recorded; enrolling (with root) -> withdrawing.
-- 'withdrawing' means the withdrawal has started and its blocks are not yet all
-- removed (a failed removal stays here and is retried); the origin refuses its
-- objects from that moment. The legal transitions live in SetReferencePinState.
CREATE TABLE ipfs_reference_pins (
    id                    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    video_id              uuid NOT NULL,
    master_key            text NOT NULL CHECK (master_key <> ''),
    state                 text NOT NULL DEFAULT 'enrolling'
        CHECK (state IN ('enrolling', 'pinned', 'withdrawing', 'withdrawn', 'failed')),
    root_cid              text,
    chunker               text NOT NULL,
    chunk_size            integer NOT NULL CHECK (chunk_size > 0),
    cid_version           smallint NOT NULL CHECK (cid_version IN (0, 1)),
    raw_leaves            boolean NOT NULL,
    wrap_with_directory   boolean NOT NULL,
    bytes                 bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    objects               integer NOT NULL DEFAULT 0 CHECK (objects >= 0),
    last_error_code       text NOT NULL DEFAULT '',
    enrolled_at           timestamptz,
    withdrawal_started_at timestamptz,
    withdrawn_at          timestamptz,
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (video_id, master_key),
    CONSTRAINT ipfs_reference_pins_chunker_matches_size
        CHECK (chunker = 'size-' || chunk_size::text),
    CONSTRAINT ipfs_reference_pins_pinned_has_root
        CHECK (state <> 'pinned' OR (root_cid IS NOT NULL AND enrolled_at IS NOT NULL)),
    CONSTRAINT ipfs_reference_pins_withdrawing_started
        CHECK (state <> 'withdrawing' OR (root_cid IS NOT NULL AND withdrawal_started_at IS NOT NULL
                                          AND withdrawn_at IS NULL)),
    CONSTRAINT ipfs_reference_pins_withdrawn_finished
        CHECK (state <> 'withdrawn' OR (root_cid IS NOT NULL AND withdrawal_started_at IS NOT NULL
                                        AND withdrawn_at IS NOT NULL)),
    -- A failed row never names a root, so re-arming it cannot orphan pinned
    -- blocks: an enrolment that got as far as a root is withdrawn instead.
    CONSTRAINT ipfs_reference_pins_failed_rootless
        CHECK (state <> 'failed' OR (root_cid IS NULL AND withdrawal_started_at IS NULL))
);
CREATE INDEX ipfs_reference_pins_state_idx ON ipfs_reference_pins (state, updated_at);

-- One row per storage object the node references by URL. oid is the origin's
-- object id (its derivation is frozen in internal/ipfsreference); the origin
-- serves an oid only through ReferenceObjectApproval.
CREATE TABLE ipfs_reference_objects (
    oid        text PRIMARY KEY CHECK (oid <> ''),
    pin_id     bigint NOT NULL REFERENCES ipfs_reference_pins (id) ON DELETE CASCADE,
    rel_path   text NOT NULL CHECK (rel_path <> ''),
    object_key text NOT NULL CHECK (object_key <> ''),
    size       bigint NOT NULL CHECK (size >= 0),
    sha256     text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    UNIQUE (pin_id, rel_path)
);

-- Per-UTC-day byte counters, persistent so a restart does not reset the daily
-- ceiling. 'enrolment' and 'swarm' share the daily cap; 'gateway' (viewer)
-- reads are counted but only throughput-limited.
CREATE TABLE ipfs_reference_budget_days (
    day        date NOT NULL,
    consumer   text NOT NULL CHECK (consumer IN ('enrolment', 'swarm', 'gateway')),
    bytes      bigint NOT NULL DEFAULT 0 CHECK (bytes >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (day, consumer)
);
