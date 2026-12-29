-- The absence of a control row means legacy mode. Revoking every node must
-- never implicitly enable the shared build key again.
CREATE TABLE fleet_nodes (
 name text PRIMARY KEY CHECK(name ~ '^[a-z][a-z0-9-]{0,47}$'),
 roles text[] NOT NULL CHECK(cardinality(roles)>0 AND roles <@ ARRAY['manage','build','run']),
 capacity int NOT NULL CHECK(capacity BETWEEN 1 AND 1000000),
 free_units int NOT NULL DEFAULT 0 CHECK(free_units BETWEEN 0 AND capacity),
 cluster_id text CHECK(cluster_id ~ '^[a-z0-9]{25}$'),
 swarm_id text UNIQUE CHECK(swarm_id ~ '^[a-z0-9]{25}$'),
 CHECK(('run'=ANY(roles))=(cluster_id IS NOT NULL) AND (cluster_id IS NULL)=(swarm_id IS NULL)),
 state text NOT NULL CHECK(state IN ('invited','active','draining','revoked','left')),
 ticket bytea UNIQUE, expires timestamptz, identity_hash bytea UNIQUE,
 seen timestamptz, beat bigint NOT NULL DEFAULT 0 CHECK(beat>=0),
 CHECK((state='invited')=(ticket IS NOT NULL)),
 CHECK((state IN ('active','draining'))=(identity_hash IS NOT NULL))
);
CREATE TABLE fleet_control (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 leader text REFERENCES fleet_nodes, session_hash bytea, term bigint NOT NULL DEFAULT 0,
 valid_until timestamptz NOT NULL DEFAULT '-infinity'
);
CREATE TABLE fleet_placements (
 service_id uuid PRIMARY KEY REFERENCES services,
 node text NOT NULL REFERENCES fleet_nodes, units int NOT NULL CHECK(units>0),
 generation bigint NOT NULL DEFAULT 1,
 destination text REFERENCES fleet_nodes, snapshot bytea,
 CHECK(destination IS DISTINCT FROM node)
);
CREATE INDEX fleet_load ON fleet_placements(node);
ALTER TABLE jobs ADD COLUMN fleet_worker text REFERENCES fleet_nodes;
CREATE INDEX fleet_build_slots ON jobs(fleet_worker,lease_until) WHERE kind='build' AND state='leased';

-- Only an already authenticated management process may perform placement.
-- Hold the control lock until the lease and placement commit together.
CREATE FUNCTION fleet_pick(c text, cost integer) RETURNS text LANGUAGE sql STABLE AS $$
 SELECT n.name FROM fleet_nodes n
 CROSS JOIN LATERAL (SELECT coalesce(sum(p.units),0) AS used FROM fleet_placements p
    WHERE p.node=n.name OR p.destination=n.name) l
 WHERE n.cluster_id=c AND n.state='active' AND n.seen>statement_timestamp()-interval '20 seconds'
   AND n.free_units>=cost AND l.used+cost<=n.capacity
 ORDER BY (l.used+cost)::numeric/n.capacity, n.free_units DESC, n.name LIMIT 1
$$;

-- SET LOCAL is installed only by FencedDB and disappears on pool release.
CREATE FUNCTION fleet_owned(sid uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT NOT EXISTS(SELECT FROM fleet_control) OR EXISTS(
 SELECT FROM fleet_placements p WHERE p.service_id=sid AND p.destination IS NULL
 AND p.node=current_setting('deploypop.node',true))
$$;

-- A transfer survives a controller crash. Freeze the reviewed service until
-- its zero-replica binding and the sealed copy have both been reconciled.
CREATE FUNCTION fleet_freeze() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS(SELECT FROM fleet_placements WHERE service_id=NEW.id AND destination IS NOT NULL) THEN
   RAISE EXCEPTION 'service transfer in progress' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER fleet_freeze BEFORE UPDATE ON services FOR EACH ROW EXECUTE FUNCTION fleet_freeze();
