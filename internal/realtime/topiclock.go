package realtime

import "fmt"

// topicLockSelect locks the given text[] of topic keys in hash order; %s is the array expression.
const topicLockSelect = `pg_advisory_xact_lock(h) FROM (SELECT DISTINCT hashtextextended(k, 0) AS h FROM unnest(%s) AS k) s ORDER BY h`

// LockTopicsSQL is a statement locking the keys in $1.
var LockTopicsSQL = "SELECT " + fmt.Sprintf(topicLockSelect, "$1::text[]")

// LockTopicPlpgsql is a plpgsql statement locking both privacy keys of v_topic.
var LockTopicPlpgsql = "PERFORM " + fmt.Sprintf(topicLockSelect, "ARRAY['false:' || v_topic, 'true:' || v_topic]") + ";"
