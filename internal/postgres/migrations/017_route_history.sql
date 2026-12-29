-- A signed change has a random identity independent of the poll counter.
-- A restored database cannot recreate missing lineage by serving more polls.
CREATE TABLE route_history (
    revision bigint PRIMARY KEY CHECK (revision > 0),
    checkpoint uuid NOT NULL UNIQUE DEFAULT gen_random_uuid(),
    content bytea NOT NULL CHECK (octet_length(content) = 32)
);
