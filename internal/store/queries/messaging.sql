-- name: CreateConversation :one
-- Create a 1:1 conversation for the given dm_key. On conflict (it already
-- exists) returns no row, so the caller falls back to GetConversationByDMKey.
INSERT INTO conversations (dm_key)
VALUES ($1)
ON CONFLICT (dm_key) DO NOTHING
RETURNING id, created_at, updated_at;

-- name: CreateGroupConversation :one
-- A group has no pair key, so nothing matches it to an existing one: the same
-- people can have as many as they make.
INSERT INTO conversations (kind, title, created_by)
VALUES ('group', sqlc.narg('title'), sqlc.arg('created_by')::uuid)
RETURNING id, created_at, updated_at;

-- name: GetConversationByDMKey :one
SELECT id, created_at, updated_at FROM conversations WHERE dm_key = $1;

-- name: AddConversationParticipant :exec
-- Add a participant (idempotent). A non-existent user raises a foreign-key
-- violation, which the service maps to "recipient not found".
INSERT INTO conversation_participants (conversation_id, user_id)
VALUES ($1, $2)
ON CONFLICT (conversation_id, user_id) DO NOTHING;

-- name: AddGroupMemberCaughtUp :exec
-- Add someone to a group that already has a history. They can read all of it,
-- but none of it was sent to them, so they start with both read watermarks at
-- the present: nothing from before they joined counts as unread. Idempotent,
-- like AddConversationParticipant.
INSERT INTO conversation_participants (conversation_id, user_id, last_read_at, last_read_message_id)
VALUES (
    sqlc.arg('conversation_id'), sqlc.arg('user_id'), now(),
    (SELECT m.id FROM messages m
     WHERE m.conversation_id = sqlc.arg('conversation_id')
     ORDER BY m.created_at DESC, m.id DESC
     LIMIT 1)
)
ON CONFLICT (conversation_id, user_id) DO NOTHING;

-- name: IsConversationParticipant :one
SELECT EXISTS (
    SELECT 1 FROM conversation_participants
    WHERE conversation_id = $1 AND user_id = $2
);

-- name: GetOtherParticipant :one
-- The other member of a 1:1 conversation (whoever isn't the given user). Used to
-- address a "you have a new message" notification to the recipient.
SELECT user_id FROM conversation_participants
WHERE conversation_id = $1 AND user_id <> $2
LIMIT 1;

-- name: ListOtherParticipants :many
-- Every member of a conversation except the given user, longest-standing
-- first, each with the conversation's kind: one row for a pair, one per other
-- member for a group. A send uses it to decide who is told about the message
-- and whether a block refuses it.
SELECT cp.user_id, c.kind, cp.muted
FROM conversation_participants cp
JOIN conversations c ON c.id = cp.conversation_id
WHERE cp.conversation_id = $1 AND cp.user_id <> $2
ORDER BY cp.joined_at, cp.user_id;

-- name: CreateMessage :one
INSERT INTO messages (conversation_id, sender_id, body)
VALUES ($1, $2, $3)
RETURNING id, conversation_id, sender_id, body, created_at;

-- name: TouchConversation :exec
-- Bump updated_at so the conversation sorts to the top of the sender's list.
UPDATE conversations SET updated_at = now() WHERE id = $1;

-- name: ListMessages :many
-- Messages in a conversation, newest first, with the sender's username, the
-- tombstone flag, whether the sender has an avatar set (so clients skip a
-- guaranteed-404 avatar probe), and the joined link preview (only once the async
-- fetch has resolved to 'ready'; pending/failed previews stay hidden). The caller
-- has already verified the requester is a participant and attaches attachments
-- separately.
SELECT m.id, m.conversation_id, m.sender_id, m.body, m.created_at,
       (m.deleted_at IS NOT NULL)::bool AS deleted,
       u.username AS sender_username, u.display_name AS sender_display_name,
       EXISTS (SELECT 1 FROM user_images ui
               WHERE ui.user_id = m.sender_id AND ui.kind = 'avatar')::bool AS sender_has_avatar,
       lp.url AS preview_url, lp.title AS preview_title,
       lp.description AS preview_description, lp.image_url AS preview_image
FROM messages m
JOIN users u ON u.id = m.sender_id
LEFT JOIN link_previews lp
       ON lp.url_hash = m.link_preview_url_hash AND lp.state = 'ready'
WHERE m.conversation_id = sqlc.arg('conversation_id')
  -- In a group, the reader does not see messages from someone they have
  -- blocked. A pair is left whole: the block already stops new messages there.
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      JOIN conversations gc ON gc.id = m.conversation_id AND gc.kind = 'group'
      WHERE ub.blocker_id = sqlc.arg('viewer_id') AND ub.blocked_id = m.sender_id)
ORDER BY m.created_at DESC, m.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: ListMessagesBefore :many
-- Keyset (cursor) page of a conversation's messages: only those strictly OLDER
-- than the cursor (before_created_at, before_id), newest first. Same projection
-- as ListMessages. The row-value comparison (created_at, id) < (cursor) rides the
-- messages_conversation_created_idx (conversation_id, created_at DESC, id DESC)
-- ordering, so paging is stable even as new messages arrive (offset pages shift;
-- keyset pages do not). The caller resolves + validates the cursor belongs to
-- this conversation before calling.
SELECT m.id, m.conversation_id, m.sender_id, m.body, m.created_at,
       (m.deleted_at IS NOT NULL)::bool AS deleted,
       u.username AS sender_username, u.display_name AS sender_display_name,
       EXISTS (SELECT 1 FROM user_images ui
               WHERE ui.user_id = m.sender_id AND ui.kind = 'avatar')::bool AS sender_has_avatar,
       lp.url AS preview_url, lp.title AS preview_title,
       lp.description AS preview_description, lp.image_url AS preview_image
FROM messages m
JOIN users u ON u.id = m.sender_id
LEFT JOIN link_previews lp
       ON lp.url_hash = m.link_preview_url_hash AND lp.state = 'ready'
WHERE m.conversation_id = sqlc.arg('conversation_id')
  AND (m.created_at, m.id) < (sqlc.arg('before_created_at')::timestamptz, sqlc.arg('before_id')::uuid)
  -- As ListMessages: in a group, nothing from someone the reader has blocked.
  AND NOT EXISTS (
      SELECT 1 FROM user_blocks ub
      JOIN conversations gc ON gc.id = m.conversation_id AND gc.kind = 'group'
      WHERE ub.blocker_id = sqlc.arg('viewer_id') AND ub.blocked_id = m.sender_id)
ORDER BY m.created_at DESC, m.id DESC
LIMIT sqlc.arg('result_limit');

-- name: ListConversations :many
-- The caller's conversations, most-recently-active first, with the other
-- participant's identity and the last message preview. Encrypted conversations
-- appear too (flagged); their preview is empty — envelopes are opaque.
SELECT c.id, c.updated_at, c.encrypted,
       c.kind, COALESCE(c.title, '')::text AS title, me.muted,
       COALESCE(other.user_id, '00000000-0000-0000-0000-000000000000')::uuid AS other_user_id,
       COALESCE(ou.username, '')::text AS other_username,
       COALESCE(ou.display_name, '')::text AS other_display_name,
       -- Whether that participant has an avatar set, so clients skip a
       -- guaranteed-404 avatar probe for avatar-less users.
       EXISTS (SELECT 1 FROM user_images ui
               WHERE ui.user_id = other.user_id AND ui.kind = 'avatar')::bool AS other_has_avatar,
       -- COALESCE keeps these non-null for a conversation with no messages yet
       -- (an empty body reliably signals "no messages"; message bodies are never
       -- empty). This also matches sqlc's non-null inference for the LATERAL join.
       COALESCE(lm.body, '') AS last_message_body,
       COALESCE(lm.created_at, c.updated_at) AS last_message_at,
       -- Unread = other people's messages newer than the caller's read watermark
       -- (all of them when the caller has never read). The caller's own messages
       -- never count as unread.
       ((SELECT count(*) FROM messages um
         WHERE um.conversation_id = c.id
           AND um.sender_id <> me.user_id
           -- In a group, messages from someone the caller has blocked are
           -- hidden from the thread, so they are not unread either.
           AND NOT (c.kind = 'group' AND EXISTS (
               SELECT 1 FROM user_blocks ub
               WHERE ub.blocker_id = me.user_id AND ub.blocked_id = um.sender_id))
           AND (me.last_read_message_id IS NULL
                OR um.created_at > (SELECT created_at FROM messages WHERE id = me.last_read_message_id)))
        -- An encrypted conversation holds one envelope per recipient DEVICE. A
        -- send stores them in one transaction, so the envelopes of one message
        -- share a created_at: counting distinct values counts messages, however
        -- many devices the caller has. Expired messages are not unread.
        + (SELECT count(DISTINCT em.created_at) FROM e2ee_messages em
           JOIN e2ee_devices rd ON rd.id = em.recipient_device_id AND rd.user_id = me.user_id
           JOIN e2ee_devices sd ON sd.id = em.sender_device_id AND sd.user_id <> me.user_id
           WHERE em.conversation_id = c.id
             AND (em.expires_at IS NULL OR em.expires_at > now())
             AND (me.last_read_at IS NULL OR em.created_at > me.last_read_at)))::bigint AS unread_count
FROM conversations c
JOIN conversation_participants me ON me.conversation_id = c.id AND me.user_id = sqlc.arg('user_id')
-- The other participant of a pair; for a group, its longest-standing other
-- member, so the other_* fields always name a real member where one exists.
LEFT JOIN LATERAL (
    SELECT op.user_id FROM conversation_participants op
    WHERE op.conversation_id = c.id AND op.user_id <> me.user_id
    ORDER BY op.joined_at, op.user_id
    LIMIT 1
) other ON TRUE
LEFT JOIN users ou ON ou.id = other.user_id
LEFT JOIN LATERAL (
    SELECT body, created_at FROM messages m
    WHERE m.conversation_id = c.id
      -- The preview is the newest message the caller can see in the thread.
      AND NOT (c.kind = 'group' AND EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = me.user_id AND ub.blocked_id = m.sender_id))
    ORDER BY m.created_at DESC LIMIT 1
) lm ON TRUE
-- Which conversations are in the inbox.
--
-- A PAIR is listed once somebody has written in it. Starting a conversation
-- creates the row and both participants at once, so without this the other
-- person's inbox gained an entry for a message nobody sent. created_at and
-- updated_at are set by the same INSERT and only a send (TouchConversation)
-- moves updated_at, so "they differ" means "has been written in" — and stays
-- true after every message has expired and been swept, or the sending device
-- was removed, which an EXISTS alone would get wrong. The EXISTS arms cover a
-- send whose best-effort touch failed.
--
-- A GROUP is listed only when the caller asks for groups: a client that
-- predates them reads other_* as "the" other participant. Its creator sees it
-- from the start (they made it on purpose and must be able to find it again);
-- everyone else sees it once somebody has written in it, like a pair.
--
-- Keep ListConversations and CountConversations in step.
WHERE ((c.kind = 'direct' AND other.user_id IS NOT NULL)
       OR (c.kind = 'group' AND sqlc.arg('include_groups')::bool))
  AND (c.updated_at <> c.created_at
       OR EXISTS (SELECT 1 FROM messages wm WHERE wm.conversation_id = c.id)
       OR EXISTS (SELECT 1 FROM e2ee_messages we WHERE we.conversation_id = c.id)
       OR (c.kind = 'group' AND c.created_by = me.user_id))
ORDER BY c.updated_at DESC, c.id DESC
LIMIT sqlc.arg('result_limit') OFFSET sqlc.arg('result_offset');

-- name: CountConversations :one
-- How many rows ListConversations would return, ignoring pagination.
SELECT count(*)::bigint
FROM conversations c
JOIN conversation_participants me ON me.conversation_id = c.id AND me.user_id = sqlc.arg('user_id')
LEFT JOIN LATERAL (
    SELECT op.user_id FROM conversation_participants op
    WHERE op.conversation_id = c.id AND op.user_id <> me.user_id
    LIMIT 1
) other ON TRUE
-- The same rule as ListConversations; see it for the reasons.
WHERE ((c.kind = 'direct' AND other.user_id IS NOT NULL)
       OR (c.kind = 'group' AND sqlc.arg('include_groups')::bool))
  AND (c.updated_at <> c.created_at
       OR EXISTS (SELECT 1 FROM messages wm WHERE wm.conversation_id = c.id)
       OR EXISTS (SELECT 1 FROM e2ee_messages we WHERE we.conversation_id = c.id)
       OR (c.kind = 'group' AND c.created_by = me.user_id));

-- name: GetConversationSummary :one
-- One conversation in the ListConversations projection, for a caller who is a
-- participant; no rows otherwise (unknown id and non-participant are the same
-- answer, so existence is not leaked). A thread opened by id alone — from a
-- notification, a bookmark or a reload — resolves its other participant here
-- instead of depending on which inbox pages the client happens to have loaded.
-- Deliberately NOT subject to any "has a message" rule: a conversation that
-- was opened but never written to must still be nameable by the person
-- drafting in it. A group is returned without being asked for: whoever holds
-- its id was sent there by this server.
-- Until somebody writes in it, a conversation's times read as now(): the real
-- created_at would tell the other participant when it was opened and left
-- unwritten. (created_at = updated_at is "never written in"; see ListConversations.)
SELECT c.id,
       (CASE WHEN c.updated_at = c.created_at THEN now() ELSE c.updated_at END)::timestamptz AS updated_at,
       c.encrypted,
       c.kind, COALESCE(c.title, '')::text AS title, me.muted,
       COALESCE(other.user_id, '00000000-0000-0000-0000-000000000000')::uuid AS other_user_id,
       COALESCE(ou.username, '')::text AS other_username,
       COALESCE(ou.display_name, '')::text AS other_display_name,
       -- Whether that participant has an avatar set, so clients skip a
       -- guaranteed-404 avatar probe for avatar-less users.
       EXISTS (SELECT 1 FROM user_images ui
               WHERE ui.user_id = other.user_id AND ui.kind = 'avatar')::bool AS other_has_avatar,
       COALESCE(lm.body, '') AS last_message_body,
       COALESCE(lm.created_at,
                CASE WHEN c.updated_at = c.created_at THEN now() ELSE c.updated_at END)::timestamptz AS last_message_at,
       ((SELECT count(*) FROM messages um
         WHERE um.conversation_id = c.id
           AND um.sender_id <> me.user_id
           -- In a group, messages from someone the caller has blocked are
           -- hidden from the thread, so they are not unread either.
           AND NOT (c.kind = 'group' AND EXISTS (
               SELECT 1 FROM user_blocks ub
               WHERE ub.blocker_id = me.user_id AND ub.blocked_id = um.sender_id))
           AND (me.last_read_message_id IS NULL
                OR um.created_at > (SELECT created_at FROM messages WHERE id = me.last_read_message_id)))
        -- An encrypted conversation holds one envelope per recipient DEVICE. A
        -- send stores them in one transaction, so the envelopes of one message
        -- share a created_at: counting distinct values counts messages, however
        -- many devices the caller has. Expired messages are not unread.
        + (SELECT count(DISTINCT em.created_at) FROM e2ee_messages em
           JOIN e2ee_devices rd ON rd.id = em.recipient_device_id AND rd.user_id = me.user_id
           JOIN e2ee_devices sd ON sd.id = em.sender_device_id AND sd.user_id <> me.user_id
           WHERE em.conversation_id = c.id
             AND (em.expires_at IS NULL OR em.expires_at > now())
             AND (me.last_read_at IS NULL OR em.created_at > me.last_read_at)))::bigint AS unread_count
FROM conversations c
JOIN conversation_participants me ON me.conversation_id = c.id AND me.user_id = sqlc.arg('user_id')
-- The other participant of a pair; for a group, its longest-standing other
-- member, so the other_* fields always name a real member where one exists.
LEFT JOIN LATERAL (
    SELECT op.user_id FROM conversation_participants op
    WHERE op.conversation_id = c.id AND op.user_id <> me.user_id
    ORDER BY op.joined_at, op.user_id
    LIMIT 1
) other ON TRUE
LEFT JOIN users ou ON ou.id = other.user_id
LEFT JOIN LATERAL (
    SELECT body, created_at FROM messages m
    WHERE m.conversation_id = c.id
      -- The preview is the newest message the caller can see in the thread.
      AND NOT (c.kind = 'group' AND EXISTS (
          SELECT 1 FROM user_blocks ub
          WHERE ub.blocker_id = me.user_id AND ub.blocked_id = m.sender_id))
    ORDER BY m.created_at DESC LIMIT 1
) lm ON TRUE
WHERE c.id = sqlc.arg('conversation_id')
  AND (c.kind = 'group' OR other.user_id IS NOT NULL)
LIMIT 1;

-- name: ListConversationMembers :many
-- The members of the given conversations, longest-standing first within each.
-- The inbox attaches them to its group rows in one query for the whole page.
-- created_by rides along so the caller can tell who owns the group: its
-- creator while they are a member, otherwise the longest-standing member.
SELECT cp.conversation_id, cp.user_id, u.username, u.display_name,
       EXISTS (SELECT 1 FROM user_images ui
               WHERE ui.user_id = cp.user_id AND ui.kind = 'avatar')::bool AS has_avatar,
       c.kind, c.created_by
FROM conversation_participants cp
JOIN conversations c ON c.id = cp.conversation_id
JOIN users u ON u.id = cp.user_id
WHERE cp.conversation_id = ANY(sqlc.arg('conversation_ids')::uuid[])
ORDER BY cp.conversation_id, cp.joined_at, cp.user_id;

-- name: LeaveConversation :execrows
-- A member takes themselves out, and the departure is recorded, in one
-- statement: there is no moment where they are gone but could be added back.
-- Returns 0 when they were not a member.
WITH gone AS (
    DELETE FROM conversation_participants cp
    WHERE cp.conversation_id = sqlc.arg('conversation_id') AND cp.user_id = sqlc.arg('user_id')
    RETURNING cp.conversation_id, cp.user_id
)
INSERT INTO conversation_departures (conversation_id, user_id)
SELECT gone.conversation_id, gone.user_id FROM gone
ON CONFLICT (conversation_id, user_id) DO UPDATE SET left_at = now();

-- name: LockGroupConversation :one
-- Takes the group's row lock for the rest of the transaction, so two adds to
-- one group run one after the other and each counts the members the other
-- left behind. No rows when the conversation is not a group.
SELECT id FROM conversations WHERE id = $1 AND kind = 'group' FOR UPDATE;

-- name: HasLeftConversation :one
-- Whether this person left the group on their own, and so cannot be added back.
SELECT EXISTS (
    SELECT 1 FROM conversation_departures
    WHERE conversation_id = $1 AND user_id = $2
);

-- name: CountConversationParticipants :one
SELECT count(*) FROM conversation_participants WHERE conversation_id = $1;

-- name: SetConversationMuted :execrows
-- A member mutes or unmutes a group for themselves. Returns 0 when they are
-- not in it or it is not a group.
UPDATE conversation_participants cp
SET muted = sqlc.arg('muted')
FROM conversations c
WHERE c.id = cp.conversation_id AND c.kind = 'group'
  AND cp.conversation_id = sqlc.arg('conversation_id') AND cp.user_id = sqlc.arg('user_id');

-- name: DeleteGroupMembershipsByUser :exec
-- Account deletion takes the account out of every group it was in. The users
-- row is anonymised, not removed, so no cascade does this. Without it the
-- deleted account keeps one of the group's places and, where it made the
-- group, stays its owner, so nobody can remove anyone again. One-to-one
-- conversations are left alone: they are the other person's too.
DELETE FROM conversation_participants cp
USING conversations c
WHERE c.id = cp.conversation_id AND c.kind = 'group' AND cp.user_id = $1;

-- name: RemoveConversationParticipant :execrows
-- The group's owner takes a member out. No departure is recorded: someone who
-- was removed can be added again. Returns 0 when they were not a member.
DELETE FROM conversation_participants
WHERE conversation_id = sqlc.arg('conversation_id') AND user_id = sqlc.arg('user_id');

-- ============================================================================
-- DM completeness (product-decisions.md §14): read receipts, attachments,
-- link previews, per-message delete/report support.
-- ============================================================================

-- name: GetMessage :one
-- A single message's core fields, used by the delete/report/read paths to
-- resolve its conversation and current state. deleted_at is non-null once
-- tombstoned.
SELECT id, conversation_id, sender_id, body, created_at, deleted_at
FROM messages WHERE id = $1;

-- name: GetLatestMessageID :one
-- The newest message in a conversation (for "mark all read"). No rows when the
-- conversation has no messages yet.
SELECT id FROM messages
WHERE conversation_id = $1
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: SetLastReadMessage :exec
-- Advance the caller's read watermark to message_id (idempotent, advance-only:
-- an older or equal watermark is never moved backwards). The message must be in
-- the conversation (enforced by the caller).
UPDATE conversation_participants cp
SET last_read_message_id = sqlc.arg('message_id')
WHERE cp.conversation_id = sqlc.arg('conversation_id')
  AND cp.user_id = sqlc.arg('user_id')
  AND (
      cp.last_read_message_id IS NULL
      OR (SELECT nm.created_at FROM messages nm WHERE nm.id = sqlc.arg('message_id'))
         >= (SELECT om.created_at FROM messages om WHERE om.id = cp.last_read_message_id)
  );

-- name: SetLastReadAt :exec
-- The caller has read the conversation as of now. This is the watermark an
-- encrypted conversation is counted against (it has no message ids to point
-- at); it is harmless on a plaintext one.
UPDATE conversation_participants
SET last_read_at = now()
WHERE conversation_id = sqlc.arg('conversation_id') AND user_id = sqlc.arg('user_id');

-- name: GetPeerReadWatermark :one
-- The OTHER participant's read watermark (the message id they have read up to),
-- for the thread's "seen" indicator. Nullable; the caller hides it when the peer
-- disabled read receipts.
SELECT last_read_message_id
FROM conversation_participants
WHERE conversation_id = sqlc.arg('conversation_id') AND user_id <> sqlc.arg('user_id')
LIMIT 1;

-- name: TombstoneMessage :execrows
-- Sender-only soft delete: overwrite the body with the tombstone and mark
-- deleted_at, dropping any link preview. Returns rows affected (1 = tombstoned
-- now, 0 = not the sender / already deleted / unknown).
UPDATE messages
SET body = '[deleted]', deleted_at = now(), link_preview_url_hash = NULL
WHERE id = sqlc.arg('id') AND sender_id = sqlc.arg('sender_id') AND deleted_at IS NULL;

-- name: CreateMessageAttachment :one
-- Store an UNLINKED attachment (message_id NULL) owned by the uploader. The id
-- is generated by the caller so it can build the storage key first. width/height
-- are the probed intrinsic pixel dimensions for kind=image (NULL otherwise, or on
-- a probe failure — the upload still succeeds).
INSERT INTO message_attachments
    (id, conversation_id, uploader_id, kind, content_type, filename, size_bytes, storage_key, width, height)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id, conversation_id, uploader_id, message_id, kind, content_type, filename, size_bytes, storage_key, created_at, width, height;

-- name: GetMessageAttachment :one
-- One attachment by id (participant gating is enforced by the caller against the
-- returned conversation_id).
SELECT id, conversation_id, uploader_id, message_id, kind, content_type, filename, size_bytes, storage_key, created_at, width, height
FROM message_attachments WHERE id = $1;

-- name: ListOwnedUnlinkedAttachments :many
-- The caller's still-unlinked attachments in a conversation, by id — the
-- send-time validation that every referenced attachment is own-uploaded, in the
-- same conversation, and not already attached to a message.
SELECT id, storage_key
FROM message_attachments
WHERE id = ANY(sqlc.arg('ids')::uuid[])
  AND uploader_id = sqlc.arg('uploader_id')
  AND conversation_id = sqlc.arg('conversation_id')
  AND message_id IS NULL;

-- name: LinkAttachmentsToMessage :exec
-- Attach the validated (own-uploaded, same-conversation, unlinked) attachments
-- to the newly created message.
UPDATE message_attachments
SET message_id = sqlc.arg('message_id')
WHERE id = ANY(sqlc.arg('ids')::uuid[])
  AND uploader_id = sqlc.arg('uploader_id')
  AND conversation_id = sqlc.arg('conversation_id')
  AND message_id IS NULL;

-- name: ListAttachmentsForMessages :many
-- Attachments for the messages on a page (message_id = ANY). Grouped by the
-- caller into each message view. width/height are the probed intrinsic pixel
-- dimensions for kind=image (NULL otherwise).
SELECT id, message_id, kind, content_type, filename, size_bytes, width, height
FROM message_attachments
WHERE message_id = ANY(sqlc.arg('message_ids')::uuid[])
ORDER BY created_at ASC, id ASC;

-- name: ListAttachmentKeysByMessage :many
-- Storage keys + ids of a message's attachments, for tombstone cleanup.
SELECT id, storage_key FROM message_attachments WHERE message_id = $1;

-- name: DeleteAttachmentsByMessage :exec
DELETE FROM message_attachments WHERE message_id = $1;

-- name: UpsertPendingLinkPreview :exec
-- Insert a shared, pending link-preview cache row for a URL (idempotent — a
-- concurrent send for the same URL reuses the existing row).
INSERT INTO link_previews (url_hash, url) VALUES ($1, $2)
ON CONFLICT (url_hash) DO NOTHING;

-- name: SetMessageLinkPreview :exec
UPDATE messages SET link_preview_url_hash = sqlc.arg('url_hash') WHERE id = sqlc.arg('id');

-- name: GetLinkPreview :one
SELECT url_hash, url, state, title, description, image_url, fetched_at, created_at
FROM link_previews WHERE url_hash = $1;

-- name: ResolveLinkPreview :exec
-- Record the outcome of a preview fetch on the shared cache row: 'ready' with
-- the parsed OpenGraph fields, or 'failed'. Never touches messages.
UPDATE link_previews
SET state = sqlc.arg('state'),
    title = sqlc.arg('title'),
    description = sqlc.arg('description'),
    image_url = sqlc.arg('image_url'),
    fetched_at = now()
WHERE url_hash = sqlc.arg('url_hash');
