-- Cerberus schema, class B: telemetry. The host_samples columns main's migrations 009 and 010 added
-- (#127, #128), in the same order, so the host tables keep the old build's shape. A new file rather than
-- an edit of 00002, which is already applied on substrate-port. Every column is nullable: NULL is a row
-- from before the column, never an invented value. The sqlite/ twin of this file must stay equivalent;
-- the store tests run on both.

-- +goose Up
ALTER TABLE host_samples ADD COLUMN cpu_percent DOUBLE PRECISION;
ALTER TABLE host_samples ADD COLUMN mounts TEXT;
ALTER TABLE host_samples ADD COLUMN mem_available_unknown BIGINT;
ALTER TABLE host_samples ADD COLUMN probe_version BIGINT;
