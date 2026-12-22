-- +goose Up

ALTER TABLE tasks ADD COLUMN source_tag text;
CREATE INDEX tasks_source_tag_idx
    ON tasks (atespace, source_tag, saved_at DESC, name)
    WHERE source_tag IS NOT NULL;
