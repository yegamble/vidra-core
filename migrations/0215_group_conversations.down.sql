ALTER TABLE conversation_participants DROP COLUMN IF EXISTS joined_at;
ALTER TABLE conversations
    DROP CONSTRAINT IF EXISTS conversations_group_shape_check,
    DROP COLUMN IF EXISTS created_by,
    DROP COLUMN IF EXISTS title,
    DROP COLUMN IF EXISTS kind;
