CREATE TABLE login_invitations (
    email_key text PRIMARY KEY,
    granted_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    accepted_at timestamptz,
    revoked_at timestamptz
);

-- Reserve before transport. A timeout may still represent a billable message.
CREATE TABLE login_mail_usage (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    reserved bigint NOT NULL DEFAULT 0 CHECK (reserved >= 0)
);
INSERT INTO login_mail_usage DEFAULT VALUES;
