-- Lists leave out banned and closed owners as well as unlisted ones, so the
-- anti-join they share needs an index with the wider predicate. The old
-- users_unlisted_idx (0209) stays for a rolled-back binary.
CREATE INDEX users_list_hidden_idx ON users (id) WHERE unlisted OR NOT is_active;
