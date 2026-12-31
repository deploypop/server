-- No plaintext or keys in releases. Only the verified row supplies defaults.
ALTER TABLE releases
  ADD COLUMN runtime_configured boolean NOT NULL DEFAULT false,
  ADD COLUMN runtime_names text[] NOT NULL DEFAULT '{}',
  ADD COLUMN runtime_cipher bytea,
  ADD COLUMN runtime_secret_id text,
  ADD COLUMN runtime_egress boolean NOT NULL DEFAULT false,
  ADD CONSTRAINT runtime_config_scope CHECK (
    (NOT runtime_configured AND NOT runtime_egress AND runtime_cipher IS NULL AND runtime_secret_id IS NULL AND cardinality(runtime_names)=0)
    OR (runtime IN ('node','go') AND cardinality(runtime_names)<=64)
  );
