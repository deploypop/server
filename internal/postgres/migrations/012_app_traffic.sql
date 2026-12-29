-- App-level counters survive releases and hostname changes. No individual events.
CREATE TABLE app_traffic (
    app_id uuid NOT NULL REFERENCES apps,
    day date NOT NULL,
    views bigint NOT NULL CHECK (views > 0),
    mobile bigint NOT NULL CHECK (mobile >= 0),
    desktop bigint NOT NULL CHECK (desktop >= 0),
    slots bit(65536),
    CHECK (mobile + desktop <= views),
    PRIMARY KEY (app_id, day)
);
CREATE INDEX app_traffic_expiry ON app_traffic(day) WHERE slots IS NOT NULL;
