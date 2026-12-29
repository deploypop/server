-- Historical releases keep their original type and remain restorable without a build.
ALTER TABLE releases
    DROP CONSTRAINT releases_runtime_check,
    ADD COLUMN workload text CHECK (workload IN ('static','web')),
    ADD COLUMN plugin_revision text CHECK (plugin_revision ~ '^[a-f0-9]{64}$'),
    ADD CONSTRAINT releases_plugin_check CHECK (
        runtime IS NULL OR runtime IN ('static','vite','node') OR
        (runtime ~ '^[a-z][a-z0-9-]{0,31}$' AND workload IS NOT NULL AND plugin_revision IS NOT NULL)
    );
UPDATE releases SET workload = CASE WHEN runtime IN ('static','vite') THEN 'static' ELSE 'web' END
 WHERE runtime IS NOT NULL;
