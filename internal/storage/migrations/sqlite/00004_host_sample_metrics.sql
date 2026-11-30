-- Cerberus schema, class B: telemetry. The host_samples columns main's migrations 009 and 010 added
-- (#127, #128), in the same order and types, so the host tables keep the old build's shape. A new file
-- rather than an edit of 00002, which is already applied on substrate-port. Every column is nullable:
-- NULL is a row from before the column (a legacy sample, a plugin that predates the probe marker), never
-- an invented value. The postgres/ twin of this file must stay equivalent; the store tests run on both.

-- +goose Up
ALTER TABLE host_samples ADD COLUMN cpu_percent REAL;
ALTER TABLE host_samples ADD COLUMN mounts TEXT;
ALTER TABLE host_samples ADD COLUMN mem_available_unknown INTEGER;
ALTER TABLE host_samples ADD COLUMN probe_version INTEGER;
