-- Demo data for one shard, run on every node with its own parameters:
--   shard        0, 1 or 2; tenant IDs on a shard all equal it modulo 3, so
--                the rows sit where the Distributed table's sharding key
--                (tenant_id) would send them
--   tenant       the tenant ID every row gets; -1 spreads rows over 200 tenants
--   row_count    rows to insert
--
-- Two years of events, spread evenly over the days. Every value comes from a
-- hash of the row number, so each run loads the same data.

INSERT INTO demo.events_local
SELECT
    if({tenant:Int64} >= 0, toUInt32({tenant:Int64}), toUInt32((number % 200) * 3 + {shard:UInt8})) AS tenant_id,
    today() - toIntervalDay(cityHash64(number, 1) % 730) AS event_date,
    toDateTime(event_date) + toIntervalSecond(cityHash64(number, 2) % 86400) AS event_time,
    cityHash64(number, 3) % 500000 AS user_id,
    cityHash64(number, 4) AS session_id,
    ['page_view', 'page_view', 'page_view', 'click', 'click', 'signup', 'purchase'][cityHash64(number, 5) % 7 + 1] AS event_type,
    concat('/products/', toString(cityHash64(number, 6) % 5000)) AS url,
    if(event_type = 'purchase', (cityHash64(number, 7) % 20000) / 100, 0) AS revenue
FROM numbers({row_count:UInt64});
