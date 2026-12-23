-- Demo schema, run on every node. One events table per shard, behind a
-- Distributed table sharded by tenant.

CREATE DATABASE IF NOT EXISTS demo;

CREATE TABLE IF NOT EXISTS demo.events_local
(
    tenant_id  UInt32,
    event_date Date,
    event_time DateTime,
    user_id    UInt64,
    session_id UInt64,
    event_type LowCardinality(String),
    url        String,
    revenue    Float64
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(event_date)
ORDER BY (tenant_id, event_date, event_time);

CREATE TABLE IF NOT EXISTS demo.events AS demo.events_local
ENGINE = Distributed('demo', 'demo', 'events_local', tenant_id);
