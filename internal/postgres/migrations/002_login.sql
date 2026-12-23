ALTER TABLE login_challenges
    ADD COLUMN delivery text NOT NULL DEFAULT 'pending'
        CHECK (delivery IN ('pending','sent','failed'));
ALTER TABLE cli_sessions ADD COLUMN last_used_at timestamptz;
UPDATE cli_sessions SET last_used_at = created_at;
ALTER TABLE cli_sessions ALTER COLUMN last_used_at SET NOT NULL,
    ALTER COLUMN last_used_at SET DEFAULT now();
CREATE INDEX cli_sessions_expiry ON cli_sessions (expires_at);
