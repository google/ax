-- +goose Up

-- The lowest migration version an ax-server must embed to use this database.
-- ax-server refuses to start below it. A migration raises it when it removes
-- or changes something that older releases use, to the latest migration of the
-- oldest release that still works. See docs/schema-migrations.md.
CREATE TABLE schema_compat (
    only_row           boolean PRIMARY KEY DEFAULT true CHECK (only_row),
    min_binary_version bigint  NOT NULL
);
INSERT INTO schema_compat (min_binary_version) VALUES (1);
