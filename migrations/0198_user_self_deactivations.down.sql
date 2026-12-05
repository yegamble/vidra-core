-- 0198 down: drop the self-deactivation marker. is_active is untouched: an
-- account deactivated by its owner stays inactive and becomes admin-only, the
-- fail-closed answer.
DROP TABLE IF EXISTS user_self_deactivations;
