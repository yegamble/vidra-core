-- One immutable account key and an encrypted snapshot from enrollment.
CREATE TABLE e2ee_recovery (
    user_id uuid PRIMARY KEY REFERENCES users ON DELETE CASCADE,
    public_key text NOT NULL, wrapped_key text NOT NULL, archive text NOT NULL
);
CREATE TABLE e2ee_recovery_items (
    user_id uuid NOT NULL REFERENCES e2ee_recovery ON DELETE CASCADE,
    id uuid NOT NULL, conversation_id uuid NOT NULL REFERENCES conversations ON DELETE CASCADE,
    sender_id uuid NOT NULL REFERENCES users ON DELETE CASCADE,
    created_at timestamptz NOT NULL, ciphertext text NOT NULL,
    PRIMARY KEY (user_id, id)
);
CREATE INDEX e2ee_recovery_page ON e2ee_recovery_items (user_id, created_at, id);
