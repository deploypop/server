-- A private operator can hand a verified, quiescent service to the volume
-- supervisor. Keep the verified identity for signing and lock out the old
-- scheduler until the operator explicitly hands the data back.
CREATE TABLE protected_volumes (
    service_id uuid PRIMARY KEY REFERENCES service_storage,
    operation_id uuid UNIQUE NOT NULL REFERENCES deployments(operation_id),
    fs_uuid uuid UNIQUE NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE FUNCTION protect_volume() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' THEN
   RAISE EXCEPTION 'immutable volume protection' USING ERRCODE='55000';
 END IF;
 PERFORM 1 FROM services WHERE id=NEW.service_id FOR UPDATE;
 IF NOT EXISTS (
   SELECT FROM services s JOIN service_storage v ON v.service_id=s.id
   JOIN releases r ON r.id=s.verified_release_id AND r.storage_id=v.id
   JOIN deployments d ON d.release_id=r.id AND d.service_id=s.id
   WHERE s.id=NEW.service_id AND s.desired_state='running' AND v.initialized_at IS NOT NULL
     AND d.operation_id=NEW.operation_id AND d.state='verified' AND d.retired_at IS NULL
     AND d.backend_ip IS NOT NULL AND r.status='verified' AND d.desired_digest=r.image_digest
     AND d.swarm_service_id=s.swarm_service_id AND d.cluster_id=v.cluster_id
     AND coalesce(d.evidence->>'asset_versions','')=''
 ) OR EXISTS (SELECT FROM jobs WHERE service_id=NEW.service_id AND state IN ('queued','leased'))
   OR EXISTS (SELECT FROM fleet_placements WHERE service_id=NEW.service_id AND destination IS NOT NULL)
 THEN RAISE EXCEPTION 'volume not ready for handoff' USING ERRCODE='55000';
 END IF;
 UPDATE services SET observed_state='unknown',observed_at=NULL WHERE id=NEW.service_id;
 RETURN NEW;
END $$;

CREATE TRIGGER protect_volume BEFORE INSERT OR UPDATE ON protected_volumes
 FOR EACH ROW EXECUTE FUNCTION protect_volume();

CREATE FUNCTION freeze_protected_volume() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE sid uuid;
BEGIN
 IF TG_TABLE_NAME='services' THEN sid:=OLD.id;
 ELSE
   sid:=NEW.service_id;
   PERFORM 1 FROM services WHERE id=sid FOR UPDATE;
 END IF;
 IF EXISTS(SELECT FROM protected_volumes WHERE service_id=sid) THEN
    RAISE EXCEPTION 'volume managed by storage supervisor' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER protected_service BEFORE UPDATE ON services FOR EACH ROW EXECUTE FUNCTION freeze_protected_volume();
CREATE TRIGGER protected_jobs BEFORE INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION freeze_protected_volume();
CREATE TRIGGER protected_placement BEFORE UPDATE ON fleet_placements FOR EACH ROW EXECUTE FUNCTION freeze_protected_volume();
CREATE TRIGGER protected_storage BEFORE UPDATE ON service_storage FOR EACH ROW EXECUTE FUNCTION freeze_protected_volume();

-- An operator adds inventory, registry and port locally. No secrets, raw
-- paths or address lists supplied by a tenant participate in handoff.
CREATE VIEW protected_release AS
SELECT s.id AS service_id, jsonb_build_object(
 'service',s.id,'volume',v.id,'fs',p.fs_uuid,'sqlite',v.sqlite_file,
 'attachment',coalesce(i.attachment_dir,''),'attachment_id',i.id,'require_seed',true,
 'route',jsonb_build_object('App',s.app_id,'Release',d.release_id,
    'Operation',p.operation_id,'IP',host(d.backend_ip),'Digest',d.desired_digest)
) AS manifest
FROM protected_volumes p JOIN services s ON s.id=p.service_id
JOIN service_storage v ON v.service_id=s.id
JOIN deployments d ON d.operation_id=p.operation_id AND d.service_id=s.id
LEFT JOIN service_imports i ON i.service_id=s.id AND i.ready_at IS NOT NULL
WHERE d.release_id=s.verified_release_id AND d.retired_at IS NULL
 AND d.state='verified' AND s.desired_state='running';
