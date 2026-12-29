-- Allocate revisions before reading the routing view, serializing producers.
-- Revisions include withdrawals, even if no verified destinations remain.
CREATE TABLE route_revision (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 revision bigint NOT NULL DEFAULT 0 CHECK(revision>=0)
);
INSERT INTO route_revision DEFAULT VALUES;
